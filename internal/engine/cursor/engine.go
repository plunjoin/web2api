// engine.go Cursor 订阅引擎。
//
// 账号凭据是粘贴的 access token 或用户 API key（API key 在首次使用时兑换成
// token，只留在内存里，约两个月有效、没有刷新）。模型目录按 token 缓存，
// 对话走 agent API 的 Connect 双向流，账号池的轮询、粘性与冷却与其他订阅引擎一致。
package cursor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"web2api/internal/engine"
	"web2api/internal/engine/codex"
	"web2api/internal/model"
	"web2api/internal/store"
)

const (
	engineName = "cursor"

	// tokenRefreshSkew 提前多久重新兑换 API key。
	tokenRefreshSkew = 5 * time.Minute
	// cooldownLimit 额度用尽的冷却时长。
	cooldownLimit = 5 * time.Minute
	// cooldownUpstream 网络或上游临时故障的冷却时长。
	cooldownUpstream = time.Minute
)

// Credentials 一个 Cursor 账号的凭据。Token 与 APIKey 至少填一个。
type Credentials struct {
	Token  string `json:"token,omitempty"`
	APIKey string `json:"api_key,omitempty"`
	TeamID string `json:"team_id,omitempty"`
	Proxy  string `json:"proxy,omitempty"`
}

// proxy 返回账号级代理（优先）或引擎全局代理。
func (c Credentials) proxy(engineProxy string) string {
	if strings.TrimSpace(c.Proxy) != "" {
		return c.Proxy
	}
	return engineProxy
}

// cursorAccount 池里的一个账号。
type cursorAccount struct {
	id, label      string
	mu             sync.Mutex
	creds          Credentials
	enabled        bool
	ready          bool
	lastErr        string
	email          string
	tier           string
	cooldownUntil  time.Time
	cooldownReason string
	http           *http.Client

	// 兑换出的 access token，只在内存里。
	token      string
	tokenUntil time.Time
}

// Engine 实现 engine.Engine 与 engine.ToolEngine。
type Engine struct {
	name    string
	proxy   string
	version string
	st      *store.Store

	mu       sync.RWMutex
	accounts []*cursorAccount
	ids      map[string]int
	next     atomic.Uint64
	order    engine.AccountOrder

	errMu   sync.Mutex
	lastErr error

	catalog   *catalog
	endpoints *endpoints
	maxOnly   sync.Map // 服务端声明只能走 Max Mode 的模型 id

	tz string
}

// New 构建 Cursor 引擎。version 是上报的客户端版本（如 cli-2026.09.23-86fc751）。
func New(name, proxy, version string, st *store.Store) *Engine {
	if strings.TrimSpace(version) == "" {
		version = defaultVersion
	}
	return &Engine{
		name:      name,
		proxy:     proxy,
		version:   version,
		st:        st,
		ids:       map[string]int{},
		catalog:   newCatalog(),
		endpoints: newEndpoints(),
		tz:        time.Now().Location().String(),
	}
}

const defaultVersion = "cli-2026.09.23-86fc751"

// AddAccount 加入一个账号。凭据缺少 token 与 API key 时拒绝。
func (e *Engine) AddAccount(id, label string, creds Credentials) error {
	if strings.TrimSpace(creds.Token) == "" && strings.TrimSpace(creds.APIKey) == "" {
		return errors.New("token 与 api_key 至少填一个")
	}
	client, err := codex.NewStreamHTTPClient(creds.proxy(e.proxy), 0)
	if err != nil {
		return err
	}
	acc := &cursorAccount{
		id: id, label: label, creds: creds,
		enabled: true, ready: true, http: client,
	}
	if creds.Token != "" {
		acc.token = creds.Token
		acc.tokenUntil = tokenExpiry(creds.Token)
	}
	e.mu.Lock()
	if _, exists := e.ids[id]; exists {
		e.mu.Unlock()
		return fmt.Errorf("账号 %s 已在池中", id)
	}
	e.accounts = append(e.accounts, acc)
	e.ids[id] = len(e.accounts) - 1
	e.mu.Unlock()
	go e.fillIdentity(acc)
	return nil
}

// fillIdentity 异步补账号的邮箱与套餐名，失败不影响使用。
func (e *Engine) fillIdentity(acc *cursorAccount) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := e.clientOf(ctx, acc)
	if err != nil {
		return
	}
	id := c.whoIs(ctx)
	acc.mu.Lock()
	if id.email != "" {
		acc.email = id.email
	}
	if id.plan != "" {
		acc.tier = id.plan
	}
	acc.mu.Unlock()
}

// RemoveAccount 从池里移除账号。
func (e *Engine) RemoveAccount(id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	idx, ok := e.ids[id]
	if !ok {
		return fmt.Errorf("账号 %s 不在池中", id)
	}
	e.accounts = append(e.accounts[:idx], e.accounts[idx+1:]...)
	delete(e.ids, id)
	for i := idx; i < len(e.accounts); i++ {
		e.ids[e.accounts[i].id] = i
	}
	return nil
}

// SetEnabled 启停账号。
func (e *Engine) SetEnabled(id string, enabled bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	idx, ok := e.ids[id]
	if !ok {
		return fmt.Errorf("账号 %s 不在池中", id)
	}
	e.accounts[idx].mu.Lock()
	e.accounts[idx].enabled = enabled
	e.accounts[idx].mu.Unlock()
	return nil
}

// ReplaceCredentials 更新凭据（重建账号）。
func (e *Engine) ReplaceCredentials(id string, creds Credentials) error {
	label, err := e.labelOf(id)
	if err != nil {
		return err
	}
	if err := e.RemoveAccount(id); err != nil {
		return err
	}
	return e.AddAccount(id, label, creds)
}

func (e *Engine) labelOf(id string) (string, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	idx, ok := e.ids[id]
	if !ok {
		return "", fmt.Errorf("账号 %s 不在池中", id)
	}
	return e.accounts[idx].label, nil
}

// AccountStates 全部账号状态（管理台）。
func (e *Engine) AccountStates() []engine.AccountState {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]engine.AccountState, 0, len(e.accounts))
	for _, acc := range e.accounts {
		acc.mu.Lock()
		state := engine.AccountState{
			ID: acc.id, Label: acc.label, Enabled: acc.enabled,
			Detail: acc.lastErr, Tier: acc.tier,
		}
		if state.Tier == "" {
			state.Tier = acc.email
		}
		switch {
		case !acc.enabled:
			state.Status = "disabled"
		case time.Now().Before(acc.cooldownUntil):
			state.Status = "error"
			state.Detail = "冷却中: " + acc.cooldownReason
		case !acc.ready:
			state.Status = "error"
			if acc.lastErr == "" {
				state.Detail = "登录已过期或凭据不可用"
			}
		default:
			state.Status = "ok"
			state.Ready = true
		}
		acc.mu.Unlock()
		out = append(out, state)
	}
	return out
}

// ---- Engine 接口 ----

func (e *Engine) Name() string { return e.name }

func (e *Engine) Describe() string { return "Cursor（订阅，agent API 直连）" }

// Ready 至少一个账号可用。
func (e *Engine) Ready() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	for _, acc := range e.accounts {
		acc.mu.Lock()
		ok := acc.enabled && acc.ready && time.Now().After(acc.cooldownUntil)
		acc.mu.Unlock()
		if ok {
			return true
		}
	}
	return false
}

// ListModels 返回各账号缓存目录的并集。还没有账号拉过目录时为空。
func (e *Engine) ListModels() []model.ModelInfo {
	seen := map[string]bool{}
	var out []model.ModelInfo
	e.mu.RLock()
	accs := append([]*cursorAccount{}, e.accounts...)
	e.mu.RUnlock()
	for _, acc := range accs {
		tok := acc.currentToken()
		if tok == "" {
			continue
		}
		for _, en := range e.catalog.cached(tok) {
			if seen[en.id] {
				continue
			}
			seen[en.id] = true
			out = append(out, model.ModelInfo{
				ID: en.id, Object: "model", DisplayName: en.name,
				Available: true, Engine: e.name, Kind: "chat",
			})
		}
	}
	return out
}

// RefreshCatalog 强制重新拉取全部账号的目录。
func (e *Engine) RefreshCatalog(ctx context.Context) ([]model.ModelInfo, error) {
	if !e.Ready() {
		return nil, engine.UnavailableError(e)
	}
	e.mu.RLock()
	accs := append([]*cursorAccount{}, e.accounts...)
	e.mu.RUnlock()
	var lastErr error
	for _, acc := range accs {
		c, err := e.clientOf(ctx, acc)
		if err != nil {
			lastErr = err
			continue
		}
		_, err = e.catalog.refresh(func() ([]entry, error) {
			return e.fetchList(ctx, c)
		}, c.token)
		if err != nil {
			lastErr = err
		}
	}
	out := e.ListModels()
	if len(out) == 0 && lastErr != nil {
		return nil, lastErr
	}
	return out, nil
}

func (e *Engine) Passthrough() bool { return false }

func (e *Engine) ServePassthrough(context.Context, string, string, io.Reader, string, engine.PassthroughWriter) error {
	return errors.New("cursor 引擎不支持透传")
}

// Status 引擎运行状态。
func (e *Engine) Status() map[string]any {
	accounts := e.AccountStates()
	ready := 0
	for _, st := range accounts {
		if st.Ready {
			ready++
		}
	}
	out := map[string]any{
		"name": e.name, "describe": e.Describe(),
		"ready": ready > 0, "ready_count": ready, "total": len(accounts),
		"accounts": accounts,
	}
	e.errMu.Lock()
	if e.lastErr != nil {
		out["error"] = e.lastErr.Error()
	}
	e.errMu.Unlock()
	return out
}

// Close 关闭引擎。
func (e *Engine) Close() {}

// SetAccountOrder 设置账号顺序（管理台拖拽）。
func (e *Engine) SetAccountOrder(ids []string) { e.order.Set(ids) }

// ---- 选号与对话 ----

// candidates 返回本次请求可尝试的账号，会话粘性优先。
func (e *Engine) candidates(ctx context.Context) []*cursorAccount {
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
	now := time.Now()
	list := make([]*cursorAccount, 0, n)
	for i := 0; i < n; i++ {
		acc := e.accounts[(start+i)%n]
		acc.mu.Lock()
		ok := acc.enabled && acc.ready && now.After(acc.cooldownUntil)
		acc.mu.Unlock()
		if ok {
			list = append(list, acc)
		}
	}
	e.order.Sort(list, func(acc *cursorAccount) string { return acc.id })
	return engine.PreferAccount(ctx, list, func(acc *cursorAccount) string { return acc.id })
}

func (e *Engine) markCooldown(acc *cursorAccount, reason string, d time.Duration) {
	acc.mu.Lock()
	acc.cooldownUntil = time.Now().Add(d)
	acc.cooldownReason = reason
	acc.mu.Unlock()
}

func (e *Engine) markNotReady(acc *cursorAccount, reason string) {
	acc.mu.Lock()
	acc.ready = false
	acc.lastErr = reason
	acc.mu.Unlock()
}

// clientOf 取出账号当前可用的 API 客户端，必要时先兑换 API key。
func (e *Engine) clientOf(ctx context.Context, acc *cursorAccount) (*apiClient, error) {
	tok, err := e.tokenOf(ctx, acc)
	if err != nil {
		return nil, err
	}
	acc.mu.Lock()
	defer acc.mu.Unlock()
	return &apiClient{
		token: tok, version: e.version, teamID: acc.creds.TeamID,
		http: acc.http, proxy: acc.creds.proxy(e.proxy), tz: e.tz,
	}, nil
}

// tokenOf 返回账号的 access token。API key 账号在过期前五分钟重新兑换。
// 兑换期间不持有账号锁，避免阻塞状态查询。
func (e *Engine) tokenOf(ctx context.Context, acc *cursorAccount) (string, error) {
	acc.mu.Lock()
	if acc.token != "" && (acc.tokenUntil.IsZero() || time.Until(acc.tokenUntil) > tokenRefreshSkew) {
		tok := acc.token
		acc.mu.Unlock()
		return tok, nil
	}
	key := acc.creds.APIKey
	httpc := acc.http
	acc.mu.Unlock()
	if strings.TrimSpace(key) == "" {
		return "", &statusError{code: 401, message: "access token 已过期，且没有 API key 可重新兑换", scope: scopeAccount}
	}
	tok, until, err := keyToken(ctx, httpc, key)
	if err != nil {
		return "", err
	}
	acc.mu.Lock()
	acc.token, acc.tokenUntil = tok, until
	acc.mu.Unlock()
	return tok, nil
}

// currentToken 返回账号已有的 token（不触发兑换），没有时为空。
func (acc *cursorAccount) currentToken() string {
	acc.mu.Lock()
	defer acc.mu.Unlock()
	return acc.token
}

// Chat 非流式对话。
func (e *Engine) Chat(ctx context.Context, req model.ChatRequest) (*model.ChatResult, error) {
	return e.chatLoop(ctx, req, nil)
}

// ChatStream 流式对话。
func (e *Engine) ChatStream(ctx context.Context, req model.ChatRequest, onDelta model.ChatStreamFunc) (*model.ChatResult, error) {
	return e.chatLoop(ctx, req, model.TextSink(onDelta))
}

// ChatStreamSink 流式对话（支持工具调用增量与思考增量）。
func (e *Engine) ChatStreamSink(ctx context.Context, req model.ChatRequest, sink model.StreamSink) (*model.ChatResult, error) {
	return e.chatLoop(ctx, req, sink)
}

// chatLoop 轮询账号直到成功或池耗尽。
func (e *Engine) chatLoop(ctx context.Context, req model.ChatRequest, sink model.StreamSink) (*model.ChatResult, error) {
	if !e.Ready() {
		return nil, engine.UnavailableError(e)
	}
	if sink == nil {
		sink = model.TextSink(nil)
	}
	var lastErr error
	for _, acc := range e.candidates(ctx) {
		res, err := e.chatOnce(ctx, acc, req, sink)
		if err == nil {
			res.Engine = e.name
			engine.NoteServedAccount(ctx, acc.id)
			return res, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		se, ok := isStatus(err)
		if !ok {
			e.markCooldown(acc, "上游请求失败", cooldownUpstream)
			continue
		}
		switch se.scope {
		case scopeRequest:
			// 请求本身的问题，换账号也一样。
			return nil, err
		case scopeModel:
			// 模型级拒绝（地区、数据策略、免费档）不动账号。
			return nil, err
		case scopeAccount:
			if se.code == 401 {
				e.markNotReady(acc, se.message)
			} else {
				e.markCooldown(acc, se.message, cooldownLimit)
			}
		default:
			e.markCooldown(acc, se.message, cooldownUpstream)
		}
	}
	if lastErr != nil {
		return nil, fmt.Errorf("cursor: %w", lastErr)
	}
	return nil, errors.New("cursor 没有可用账号")
}

// chatOnce 用单个账号完成一次请求，含地区与 Max Mode 的各一次重试。
func (e *Engine) chatOnce(ctx context.Context, acc *cursorAccount, req model.ChatRequest, sink model.StreamSink) (*model.ChatResult, error) {
	c, err := e.clientOf(ctx, acc)
	if err != nil {
		return nil, err
	}
	raw := e.catalog.listFor(func() ([]entry, error) {
		return e.fetchList(ctx, c)
	}, c.token)
	effort, fast := requestOptions(req)
	mr := request(raw, req.Model, effort, fast)
	if mr.err != nil {
		return nil, mr.err
	}
	if _, forced := e.maxOnly.Load(mr.id); forced {
		mr.maxMode = true
	}
	tools := toolsOf(req)
	conv := buildConversation(req, tools)
	convID := conversationID(req, engine.ConversationID(ctx))

	base, forceH1 := e.endpoints.config(ctx, c, false)
	rr, err := e.answer(ctx, c, base, forceH1, conv, tools, mr, convID, sink)
	if err != nil && isRegional(err) {
		e.endpoints.h1Cleared()
		fresh, freshH1 := e.endpoints.config(ctx, c, true)
		if fresh != base || freshH1 != forceH1 || (rr.h1 && !freshH1) {
			// 地区重试刷新过的端点要留给后面的 Max Mode 重试，不能用重试前的值。
			base, forceH1 = fresh, freshH1
			rr, err = e.answer(ctx, c, base, forceH1, conv, tools, mr, convID, sink)
		}
	}
	if err != nil && !mr.maxMode && maxModePattern.MatchString(err.Error()) {
		mr.maxMode = true
		e.maxOnly.Store(mr.id, true)
		rr, err = e.answer(ctx, c, base, forceH1, conv, tools, mr, convID, sink)
	}
	return rr.result, err
}

// answerResult 是一次回答及其传输信息。
type answerResult struct {
	result *model.ChatResult
	h1     bool
}

// answer 发起一次 Run 并把事件流转成对话结果。
func (e *Engine) answer(ctx context.Context, c *apiClient, base string, forceH1 bool, conv conversation, tools []toolSpec, mr modelRequest, convID string, sink model.StreamSink) (answerResult, error) {
	built := buildRun(conv, tools, mr, convID)
	run, err := runOnce(ctx, c, e.endpoints, base, forceH1, built, tools, conv.estimate)
	if err != nil {
		return answerResult{}, err
	}
	defer run.close()
	res := &model.ChatResult{Model: mr.id, ActualModel: mr.id, FinishReason: "stop"}
	var text, reasoning strings.Builder
	var calls []model.ToolCall
	var reasoningSink model.ReasoningSink
	if rs, ok := sink.(model.ReasoningSink); ok {
		reasoningSink = rs
	}
	for ev := range run.events {
		switch {
		case ev.err != nil:
			return answerResult{h1: run.h1}, ev.err
		case ev.text != "":
			text.WriteString(ev.text)
			if err := sink.Text(ev.text); err != nil {
				return answerResult{}, err
			}
		case ev.reasoning != "":
			reasoning.WriteString(ev.reasoning)
			if reasoningSink != nil {
				if err := reasoningSink.Reasoning(ev.reasoning); err != nil {
					return answerResult{}, err
				}
			}
		case ev.call != nil:
			call := model.ToolCall{
				ID: ev.call.id, Type: "function",
				Function: model.ToolFunction{Name: ev.call.name, Arguments: ev.call.arguments},
			}
			calls = append(calls, call)
			if err := sink.ToolCall(model.ToolCallDelta{
				Index: ev.call.index, ID: ev.call.id, Type: "function",
				Function: model.ToolFunctionDelta{Name: ev.call.name, Arguments: ev.call.arguments},
			}); err != nil {
				return answerResult{}, err
			}
		case ev.stop != "":
			res.FinishReason = ev.stop
			res.Usage = toUsage(ev.usage)
		}
	}
	res.Text = text.String()
	res.Reasoning = reasoning.String()
	res.ToolCalls = calls
	if res.Text == "" && len(calls) == 0 && res.Reasoning == "" {
		return answerResult{h1: run.h1}, &statusError{code: 502, scope: scopeUpstream, message: "空回复"}
	}
	return answerResult{result: res, h1: run.h1}, nil
}

// toUsage 把 Cursor 的计数映射成 OpenAI 的 usage。
func toUsage(u tokenCount) *model.TokenUsage {
	return &model.TokenUsage{
		PromptTokens:     int64(u.prompt()),
		CompletionTokens: int64(u.output),
		TotalTokens:      int64(u.prompt() + u.output),
		ReasoningTokens:  int64(u.reasoning),
		CachedTokens:     int64(u.cacheRead),
		Estimated:        u.estimated,
	}
}

// requestOptions 从原始请求体里取 reasoning_effort 与 service_tier。
// fast 返回 nil 表示「按模型 id 自己的 fast 属性」。
func requestOptions(req model.ChatRequest) (effort string, fast *bool) {
	if len(req.Extra) == 0 {
		return "", nil
	}
	var body struct {
		ReasoningEffort string `json:"reasoning_effort"`
		ServiceTier     string `json:"service_tier"`
	}
	if json.Unmarshal(req.Extra, &body) != nil {
		return "", nil
	}
	effort = body.ReasoningEffort
	switch body.ServiceTier {
	case "":
		return effort, nil
	case "priority", "fast":
		on := true
		return effort, &on
	default:
		off := false
		return effort, &off
	}
}

// fetchList 拉取目录。辅助 RPC 失败且新目录丢掉了已缓存的 id 时返回错误，
// 让缓存保留旧目录和原来的时间戳，而不是用残缺目录覆盖。
func (e *Engine) fetchList(ctx context.Context, c *apiClient) ([]entry, error) {
	got, err := c.fetchModels(ctx)
	if err != nil {
		return nil, err
	}
	if got.partial && dropsIDs(e.catalog.cached(c.token), got.raw) {
		return nil, errors.New("目录刷新不完整，沿用已有目录")
	}
	return got.raw, nil
}

// dropsIDs 判断新目录是否少了旧目录里的某条 id。
func dropsIDs(had, next []entry) bool {
	if len(had) == 0 {
		return false
	}
	ids := make(map[string]bool, len(next))
	for _, en := range next {
		ids[en.id] = true
	}
	for _, en := range had {
		if !ids[en.id] {
			return true
		}
	}
	return false
}

func isRegional(err error) bool {
	se, ok := isStatus(err)
	return ok && se.code == 403 && regionPattern.MatchString(se.message)
}
