package geminiweb

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"web2api/internal/config"
	"web2api/internal/engine"
	"web2api/internal/model"
	"web2api/internal/store"
)

// geminiAccount Gemini 网页版池内账号。
type geminiAccount struct {
	id      string
	label   string
	client  *Client
	enabled bool
	cancel  context.CancelFunc
}

// Engine Gemini 网页版账号池（gemini.google.com 原生逆向，支持运行时增删启停）。
type Engine struct {
	name    string
	proxy   string
	refresh time.Duration
	timeout time.Duration
	store   *store.Store

	mu       sync.RWMutex
	accounts []*geminiAccount // 保序
	ids      map[string]int   // id → accounts 下标
	next     atomic.Uint64
	order    engine.AccountOrder

	errMu   sync.Mutex
	lastErr error
}

// SetAccountOrder 实现 engine.AccountOrderer：管理台保存的账号顺序优先于轮询。
func (e *Engine) SetAccountOrder(ids []string) { e.order.Set(ids) }

// NewGeminiWeb 构建 Gemini 网页版引擎（账号通过 AddAccount 动态注入）。
func New(cfg config.EngineAConfig) (*Engine, error) {
	// 允许测试、嵌入式调用和手写配置省略这些值；避免零值 duration
	// 让后台初始化立即超时或自动续期循环失效。
	if cfg.RefreshSeconds <= 0 {
		cfg.RefreshSeconds = 600
	}
	if cfg.TimeoutSeconds <= 0 {
		cfg.TimeoutSeconds = 300
	}
	return &Engine{
		name:    "geminiweb",
		proxy:   cfg.Proxy,
		refresh: time.Duration(cfg.RefreshSeconds) * time.Second,
		timeout: time.Duration(cfg.TimeoutSeconds) * time.Second,
		ids:     map[string]int{},
	}, nil
}

func (e *Engine) SetStore(st *store.Store) { e.store = st }

type accountCookies struct {
	store        *store.Store
	id           int64
	psid, psidts string
}

func (a accountCookies) LoadCookies() ([]byte, error) {
	return a.store.LoadCookieSession(a.id, a.psid, a.psidts)
}
func (a accountCookies) SaveCookies(data []byte) error {
	return a.store.SaveCookieSession(a.id, a.psid, a.psidts, data)
}
func (a accountCookies) DeleteCookies() error {
	return a.store.DeleteCookieSession(a.id, a.psid, a.psidts)
}

// AddAccount 添加账号并异步初始化（Cookie 校验在后台完成）。
// id 为外部（数据库）主键；label 仅用于展示。
func (e *Engine) AddAccount(id, label, psid, psidts string) error {
	if strings.TrimSpace(psid) == "" {
		return errors.New("__Secure-1PSID 不能为空")
	}
	e.mu.Lock()
	if _, exists := e.ids[id]; exists {
		e.mu.Unlock()
		return fmt.Errorf("账号 %s 已在池中", id)
	}
	client := NewClient(label, psid, psidts, e.proxy, e.timeout)
	if e.store != nil {
		accountID, err := strconv.ParseInt(id, 10, 64)
		if err != nil {
			e.mu.Unlock()
			return fmt.Errorf("SQLite account ID: %w", err)
		}
		client.SetCookieStore(accountCookies{e.store, accountID, psid, psidts})
	}
	accountCtx, accountCancel := context.WithCancel(context.Background())
	e.accounts = append(e.accounts, &geminiAccount{id: id, label: label, client: client, enabled: true, cancel: accountCancel})
	e.ids[id] = len(e.accounts) - 1
	e.mu.Unlock()

	go func() {
		ctx, cancel := context.WithTimeout(accountCtx, e.timeout)
		err := client.Init(ctx)
		cancel()
		if err != nil {
			e.setErr(fmt.Errorf("账号 %s(%s) 初始化失败: %w", label, id, err))
		} else {
			e.setErr(nil)
		}
		// 即使首次初始化失败也要启动续期循环：循环会在下一轮重试 Init，
		// 而不是让一次网络抖动/临时 429 把账号一直卡在 initializing。
		if accountCtx.Err() == nil {
			client.StartAutoRefresh(accountCtx, e.refresh)
		}
	}()
	return nil
}

// RemoveAccount 移除账号。
func (e *Engine) RemoveAccount(id string) error {
	e.mu.Lock()
	idx, ok := e.ids[id]
	if !ok {
		e.mu.Unlock()
		return fmt.Errorf("账号 %s 不在池中", id)
	}
	acc := e.accounts[idx]
	e.accounts = append(e.accounts[:idx], e.accounts[idx+1:]...)
	delete(e.ids, id)
	for k, v := range e.ids {
		if v > idx {
			e.ids[k] = v - 1
		}
	}
	e.mu.Unlock()
	acc.cancel()
	acc.client.StopAutoRefresh()
	return nil
}

func (e *Engine) Close() {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, account := range e.accounts {
		account.cancel()
		account.client.StopAutoRefresh()
	}
}

// SetEnabled 启停账号。
func (e *Engine) SetEnabled(id string, enabled bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	idx, ok := e.ids[id]
	if !ok {
		return fmt.Errorf("账号 %s 不在池中", id)
	}
	e.accounts[idx].enabled = enabled
	return nil
}

// ReplaceCredentials 更新凭据（重建客户端）。
func (e *Engine) ReplaceCredentials(id, psid, psidts string) error {
	e.mu.RLock()
	label := id
	if idx, ok := e.ids[id]; ok {
		label = e.accounts[idx].label
	}
	e.mu.RUnlock()
	if err := e.RemoveAccount(id); err != nil {
		return err
	}
	return e.AddAccount(id, label, psid, psidts)
}

// AccountStates 全部账号状态。
func (e *Engine) AccountStates() []engine.AccountState {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]engine.AccountState, 0, len(e.accounts))
	for _, acc := range e.accounts {
		state := engine.AccountState{
			ID:      acc.id,
			Label:   acc.label,
			Enabled: acc.enabled,
			Models:  len(acc.client.Models()),
		}
		if !acc.enabled {
			state.Status = "disabled"
		} else if !acc.client.Ready() {
			state.Status = "initializing"
			state.Detail = "等待 Cookie 初始化"
		} else {
			switch acc.client.AccountStatus() {
			case StatusAvailable:
				state.Status = "ok"
				state.Ready = true
			case StatusUnauthenticated:
				state.Status = "error"
				state.Detail = "登录态失效，请重新提取 Cookie"
			case StatusTempUnavailable:
				state.Status = "error"
				state.Detail = "账号临时不可用"
			default:
				state.Status = "error"
				state.Detail = fmt.Sprintf("状态码 %d", acc.client.AccountStatus())
			}
		}
		out = append(out, state)
	}
	return out
}

// EnabledLabels 兼容旧接口：启用的账号名列表。
func (e *Engine) EnabledLabels() []string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]string, 0, len(e.accounts))
	for _, acc := range e.accounts {
		if acc.enabled {
			out = append(out, acc.label)
		}
	}
	return out
}

func (e *Engine) setErr(err error) {
	e.errMu.Lock()
	e.lastErr = err
	e.errMu.Unlock()
}

func (e *Engine) getErr() error {
	e.errMu.Lock()
	defer e.errMu.Unlock()
	return e.lastErr
}

// Name 引擎标识。
func (e *Engine) Name() string { return e.name }

// Describe 引擎说明。
func (e *Engine) Describe() string {
	return "gemini.google.com 网页版（原生 Go 逆向，Cookie 会话）"
}

// Ready 至少一个账号可用。
func (e *Engine) Ready() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	for _, acc := range e.accounts {
		if acc.enabled && acc.client.Ready() && acc.client.AccountStatus() == StatusAvailable {
			return true
		}
	}
	return false
}

// RefreshCatalog 重新向 Gemini 网页拉取每个启用账号的模型目录，返回聚合结果。
// 全部账号都拉失败才算失败；部分失败时用已有目录顶上。
func (e *Engine) RefreshCatalog(ctx context.Context) ([]model.ModelInfo, error) {
	e.mu.RLock()
	accounts := append([]*geminiAccount(nil), e.accounts...)
	e.mu.RUnlock()
	if len(accounts) == 0 {
		return nil, errors.New("geminiweb 没有账号，无法获取模型")
	}
	var failed []string
	fetched := 0
	for _, acc := range accounts {
		if !acc.enabled || !acc.client.Ready() {
			continue
		}
		models, status, err := acc.client.RefreshModels(ctx)
		if err != nil || len(models) == 0 {
			if err != nil {
				failed = append(failed, acc.label+": "+err.Error())
			}
			continue
		}
		fetched++
		acc.client.SetModels(models, status)
	}
	if fetched == 0 && len(failed) > 0 {
		return nil, fmt.Errorf("geminiweb 模型目录刷新失败: %s", strings.Join(failed, "; "))
	}
	return e.ListModels(), nil
}

// ListModels 聚合全部账号的模型（去重）。
func (e *Engine) ListModels() []model.ModelInfo {
	e.mu.RLock()
	accounts := append([]*geminiAccount(nil), e.accounts...)
	e.mu.RUnlock()

	seen := map[string]bool{}
	var out []model.ModelInfo
	for _, acc := range accounts {
		if !acc.enabled {
			continue
		}
		for _, m := range acc.client.Models() {
			if seen[m.ID] {
				continue
			}
			seen[m.ID] = true
			out = append(out, model.ModelInfo{
				ID:          m.Name,
				Object:      "model",
				DisplayName: m.DisplayName,
				Available:   m.Available,
				Engine:      "geminiweb",
				Kind:        model.ClassifyKind(m.Name, m.DisplayName, nil),
			})
		}
	}
	return out
}

// candidates 返回本次请求可尝试的账号：配置了路由顺序时严格按顺序，
// 否则保持原来的轮询起点。
func (e *Engine) candidates(ctx context.Context) []*geminiAccount {
	e.mu.RLock()
	defer e.mu.RUnlock()
	n := len(e.accounts)
	if n == 0 {
		return nil
	}
	start := 0
	if !e.order.Active() {
		start = int(e.next.Add(1))
	}
	list := make([]*geminiAccount, 0, n)
	for i := 0; i < n; i++ {
		acc := e.accounts[(start+i)%n]
		if acc.enabled && acc.client.Ready() && acc.client.AccountStatus() == StatusAvailable {
			list = append(list, acc)
		}
	}
	e.order.Sort(list, func(acc *geminiAccount) string { return acc.id })
	// 会话粘性：上次接单的账号排到最前，失败时仍可换下一个。
	return engine.PreferAccount(ctx, list, func(acc *geminiAccount) string { return acc.id })
}

// pick 轮询选择可用账号；返回 nil 表示无可用。
func (e *Engine) pick() *geminiAccount {
	e.mu.RLock()
	defer e.mu.RUnlock()
	n := len(e.accounts)
	if n == 0 {
		return nil
	}
	start := int(e.next.Add(1))
	for i := 0; i < n; i++ {
		acc := e.accounts[(start+i)%n]
		if acc.enabled && acc.client.Ready() && acc.client.AccountStatus() == StatusAvailable {
			return acc
		}
	}
	return nil
}

// usableCount 可用账号数。
func (e *Engine) usableCount() int {
	e.mu.RLock()
	defer e.mu.RUnlock()
	count := 0
	for _, acc := range e.accounts {
		if acc.enabled && acc.client.Ready() && acc.client.AccountStatus() == StatusAvailable {
			count++
		}
	}
	return count
}

// messagesToPrompt 将 OpenAI messages 转为 Gemini 网页版单轮 prompt。
func messagesToPrompt(messages []model.ChatMessage) string {
	var system []string
	var convo []string
	for _, m := range messages {
		content := m.Text()
		switch m.Role {
		case "system":
			system = append(system, content)
		case "assistant":
			convo = append(convo, "Assistant: "+content)
		default:
			convo = append(convo, "User: "+content)
		}
	}
	prompt := strings.Join(convo, "\n\n")
	if len(system) > 0 {
		prompt = "[System Instructions]\n" + strings.Join(system, "\n") + "\n\n[Conversation]\n" + prompt
	}
	return prompt
}

// Chat 非流式对话（可用账号间故障切换）。
func (e *Engine) Chat(ctx context.Context, req model.ChatRequest) (*model.ChatResult, error) {
	prompt := messagesToPrompt(req.Messages)
	accounts := e.candidates(ctx)
	if len(accounts) == 0 {
		return nil, errors.New("Gemini 网页版无可用账号（未添加账号、初始化中或配额耗尽）")
	}
	var lastErr error
	for _, acc := range accounts {
		text, err := acc.client.Generate(ctx, prompt, req.Model)
		if err == nil {
			engine.NoteServedAccount(ctx, acc.id)
			return &model.ChatResult{Text: text, Engine: "geminiweb", Model: req.Model}, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

// ChatStream 流式对话（可用账号间故障切换）。
func (e *Engine) ChatStream(ctx context.Context, req model.ChatRequest, onDelta model.ChatStreamFunc) (*model.ChatResult, error) {
	prompt := messagesToPrompt(req.Messages)
	accounts := e.candidates(ctx)
	if len(accounts) == 0 {
		return nil, errors.New("Gemini 网页版无可用账号（未添加账号、初始化中或配额耗尽）")
	}
	var lastErr error
	for _, acc := range accounts {
		text, err := acc.client.GenerateStream(ctx, prompt, req.Model, onDelta)
		if err == nil {
			engine.NoteServedAccount(ctx, acc.id)
			return &model.ChatResult{Text: text, Engine: "geminiweb", Model: req.Model}, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

// Passthrough Gemini 网页版不支持多模态透传。
func (e *Engine) Passthrough() bool { return false }

// ServePassthrough 不适用。
func (e *Engine) ServePassthrough(ctx context.Context, method, path string, body io.Reader, contentType string, w engine.PassthroughWriter) error {
	return errors.New("Gemini 网页版不支持多模态透传")
}

// Status 引擎状态（旧接口保留）。
func (e *Engine) Status() map[string]any {
	states := e.AccountStates()
	accounts := make([]map[string]any, 0, len(states))
	for _, st := range states {
		accounts = append(accounts, map[string]any{
			"id":     st.ID,
			"label":  st.Label,
			"ready":  st.Ready,
			"status": st.Status,
			"detail": st.Detail,
			"models": st.Models,
		})
	}
	var errMsg string
	if err := e.getErr(); err != nil {
		errMsg = err.Error()
	}
	return map[string]any{
		"engine":   "geminiweb",
		"ready":    e.Ready(),
		"accounts": accounts,
		"error":    errMsg,
	}
}

func statusText(code int) string {
	switch code {
	case StatusAvailable:
		return "available"
	case StatusUnauthenticated:
		return "unauthenticated"
	case StatusTempUnavailable:
		return "temporarily_unavailable"
	default:
		return fmt.Sprintf("status_%d", code)
	}
}
