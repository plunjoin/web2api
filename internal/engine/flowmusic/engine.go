// Package flowmusic 是 Google Flow Music（www.flowmusic.app，Lyria 3.5 / Lyria 3 Pro）
// 原生音乐生成引擎。
//
// 协议（网页端抓包 + 前端代码核对）：
//
//	鉴权      Supabase（sb.flowmusic.app）JWT，access_token 1 小时有效，refresh_token 轮换
//	模型      GET  /__api/models
//	会话      POST /__api/conversation/create            → {conversation_id}
//	生成      POST /__api/producer/tool-call（audio__create_song）→ {job_id}
//	进度      GET  /__api/messages/{job_id}/stream?last_id=0（SSE）
//	状态      GET  /__api/audio-create-song-status/{operation_id}
//	成品      POST /__api/clips {"clip_ids":[...]}
//
// 每次生成上游都会出 A/B 两个版本（clip_id / clip_id_b），本引擎两首都返回。
package flowmusic

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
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

// credentialWriter 是回写轮换后凭据所需的存储能力（*store.Store 实现）。
type credentialWriter interface {
	UpdateAccountRawCredentials(id int64, credentials string) error
}

type account struct {
	id, label string

	mu             sync.Mutex
	creds          Credentials
	enabled        bool
	accessToken    string
	expiresAt      time.Time
	ready          bool
	lastErr        string
	cooldownUntil  time.Time
	cooldownReason string
	quota          string

	// refreshMu 保证同一账号同一时刻只有一个刷新在飞（单飞）：refresh_token 轮换后
	// 旧值作废，并发刷新会让后到的那次拿旧值去换，触发 Supabase 的重放检测。
	refreshMu sync.Mutex
	// removed 账号被移除/替换后置位，防止在飞的刷新把旧会话写回库。
	removed atomic.Bool
}

func (a *account) proxy(engineProxy string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if strings.TrimSpace(a.creds.Proxy) != "" {
		return a.creds.Proxy
	}
	return engineProxy
}

// Engine Flow Music 引擎。
type Engine struct {
	name    string
	proxy   string
	baseURL string
	authURL string
	anonKey string
	timeout time.Duration
	refresh time.Duration
	st      credentialWriter

	refreshMu     sync.Mutex
	refreshCancel context.CancelFunc

	// pollInterval 状态轮询间隔（测试可调小）。
	pollInterval time.Duration
	// imageWait 音频和时长就绪后再等多久封面；默认 90s。超时仍返回音频并告警。
	imageWait time.Duration
	// publicAssetBase 封面公开存储前缀（测试可改写），默认 GCS producer-app-public/assets/。
	publicAssetBase string

	mu       sync.RWMutex
	accounts []*account
	ids      map[string]int
	next     atomic.Uint64
	order    engine.AccountOrder

	clientMu sync.Mutex
	clients  map[string]*http.Client

	catalogMu sync.RWMutex
	catalog   []catalogModel
	catalogAt time.Time

	errMu   sync.Mutex
	lastErr error
}

// New 构建引擎（账号通过 AddAccount 动态注入）。
func New(cfg config.FlowMusicConfig, st *store.Store) *Engine {
	e := &Engine{
		name:            "flowmusic",
		proxy:           strings.TrimSpace(cfg.Proxy),
		baseURL:         strings.TrimRight(firstNonEmpty(cfg.BaseURL, DefaultBaseURL), "/"),
		authURL:         strings.TrimRight(firstNonEmpty(cfg.AuthURL, DefaultAuthURL), "/"),
		anonKey:         strings.TrimSpace(cfg.AnonKey),
		timeout:         5 * time.Minute,
		pollInterval:    3 * time.Second,
		imageWait:       defaultImageWait,
		publicAssetBase: publicAssetBaseDefault,
		refresh:         cfg.RefreshInterval(),
		ids:             map[string]int{},
		clients:         map[string]*http.Client{},
	}
	if cfg.TimeoutSeconds > 0 {
		e.timeout = time.Duration(cfg.TimeoutSeconds) * time.Second
	}
	if cfg.ImageWaitSeconds > 0 {
		e.imageWait = time.Duration(cfg.ImageWaitSeconds) * time.Second
	}
	if st != nil {
		e.st = st
	}
	return e
}

// SetAccountOrder 实现 engine.AccountOrderer。
func (e *Engine) SetAccountOrder(ids []string) { e.order.Set(ids) }

func (e *Engine) httpClient(proxyURL string) (*http.Client, error) {
	e.clientMu.Lock()
	defer e.clientMu.Unlock()
	if c, ok := e.clients[proxyURL]; ok {
		return c, nil
	}
	c, err := newHTTPClient(proxyURL, 0)
	if err != nil {
		return nil, err
	}
	e.clients[proxyURL] = c
	return c, nil
}

// ---- 号池 ----

// AddAccount 规范化凭据并入池。access_token 仍有效时直接可用，否则异步刷新一次。
func (e *Engine) AddAccount(id, label string, creds Credentials) error {
	norm, err := Normalize(creds)
	if err != nil {
		return err
	}
	e.mu.Lock()
	if _, exists := e.ids[id]; exists {
		e.mu.Unlock()
		return fmt.Errorf("账号 %s 已在池中", id)
	}
	acc := &account{id: id, label: label, creds: norm, enabled: true}
	if norm.AccessToken != "" && norm.ExpiresAt > 0 {
		acc.accessToken = norm.AccessToken
		acc.expiresAt = time.Unix(norm.ExpiresAt, 0)
	}
	acc.ready = acc.tokenFresh(time.Now())
	e.accounts = append(e.accounts, acc)
	e.ids[id] = len(e.accounts) - 1
	e.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		if !acc.ready {
			if err := e.ensureToken(ctx, acc, ""); err != nil {
				return
			}
		}
		e.refreshCredits(ctx, acc)
	}()
	return nil
}

func (a *account) tokenFresh(now time.Time) bool {
	return a.accessToken != "" && (a.expiresAt.IsZero() || a.expiresAt.Sub(now) > 3*time.Minute)
}

// RemoveAccount 移除账号。
func (e *Engine) RemoveAccount(id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	idx, ok := e.ids[id]
	if !ok {
		return fmt.Errorf("账号 %s 不在池中", id)
	}
	e.accounts[idx].removed.Store(true)
	e.accounts = append(e.accounts[:idx], e.accounts[idx+1:]...)
	delete(e.ids, id)
	for k, v := range e.ids {
		if v > idx {
			e.ids[k] = v - 1
		}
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
	acc := e.accounts[idx]
	acc.mu.Lock()
	acc.enabled = enabled
	acc.mu.Unlock()
	return nil
}

// ReplaceCredentials 更新凭据（重建账号）。
func (e *Engine) ReplaceCredentials(id string, creds Credentials) error {
	e.mu.RLock()
	idx, ok := e.ids[id]
	var label string
	if ok {
		label = e.accounts[idx].label
	}
	e.mu.RUnlock()
	if !ok {
		return fmt.Errorf("账号 %s 不在池中", id)
	}
	if _, err := Normalize(creds); err != nil {
		return err
	}
	if err := e.RemoveAccount(id); err != nil {
		return err
	}
	return e.AddAccount(id, label, creds)
}

// AccountStates 账号状态（管理台）。
func (e *Engine) AccountStates() []engine.AccountState {
	e.mu.RLock()
	defer e.mu.RUnlock()
	now := time.Now()
	out := make([]engine.AccountState, 0, len(e.accounts))
	for _, acc := range e.accounts {
		acc.mu.Lock()
		st := engine.AccountState{
			ID:      acc.id,
			Label:   acc.label,
			Enabled: acc.enabled,
			Detail:  acc.lastErr,
			Quota:   acc.quota,
			Models:  len(builtinModels),
		}
		switch {
		case !acc.enabled:
			st.Status = "disabled"
		case now.Before(acc.cooldownUntil):
			st.Status = "error"
			st.Detail = "冷却中: " + acc.cooldownReason
		case !acc.ready:
			st.Status = "initializing"
			if acc.lastErr == "" {
				st.Detail = "等待 token 刷新"
			} else {
				st.Status = "error"
			}
		default:
			st.Status = "ok"
			st.Ready = true
		}
		acc.mu.Unlock()
		out = append(out, st)
	}
	return out
}

func (e *Engine) usable(acc *account, now time.Time) bool {
	acc.mu.Lock()
	defer acc.mu.Unlock()
	return acc.enabled && acc.ready && now.After(acc.cooldownUntil)
}

// candidates 本次请求可尝试的账号（路由顺序 + 会话粘性）。
func (e *Engine) candidates(ctx context.Context) []*account {
	e.mu.RLock()
	n := len(e.accounts)
	all := make([]*account, n)
	copy(all, e.accounts)
	e.mu.RUnlock()
	if n == 0 {
		return nil
	}
	start := 0
	if !e.order.Active() {
		start = int(e.next.Add(1))
	}
	now := time.Now()
	list := make([]*account, 0, n)
	for i := 0; i < n; i++ {
		acc := all[(start+i)%n]
		if e.usable(acc, now) {
			list = append(list, acc)
		}
	}
	e.order.Sort(list, func(a *account) string { return a.id })
	return engine.PreferAccount(ctx, list, func(a *account) string { return a.id })
}

func (e *Engine) markCooldown(acc *account, reason string, d time.Duration) {
	acc.mu.Lock()
	acc.cooldownUntil = time.Now().Add(d)
	acc.cooldownReason = reason
	acc.mu.Unlock()
}

// ---- token 生命周期 ----

// ensureToken 刷新 access_token（单飞）。stale 非空表示「这个 token 刚被上游 401」：
// 拿到锁后若当前 token 已经不是 stale（别的请求刚刷新过），直接复用，不再重复刷新。
func (e *Engine) ensureToken(ctx context.Context, acc *account, stale string) error {
	acc.refreshMu.Lock()
	defer acc.refreshMu.Unlock()

	acc.mu.Lock()
	if stale == "" && acc.tokenFresh(time.Now()) {
		acc.mu.Unlock()
		return nil
	}
	if stale != "" && acc.accessToken != "" && acc.accessToken != stale && acc.tokenFresh(time.Now()) {
		acc.mu.Unlock()
		return nil
	}
	refreshToken := acc.creds.RefreshToken
	apikey := firstNonEmpty(acc.creds.APIKey, e.anonKey)
	acc.mu.Unlock()

	client, err := e.httpClient(acc.proxy(e.proxy))
	if err != nil {
		return err
	}
	tok, err := refreshSession(ctx, client, e.authURL, e.baseURL, apikey, refreshToken)
	acc.mu.Lock()
	if err != nil {
		acc.ready = false
		acc.lastErr = "token 刷新失败: " + err.Error()
		acc.mu.Unlock()
		e.setErr(fmt.Errorf("flowmusic 账号 %s token 刷新失败: %w", acc.label, err))
		return err
	}
	acc.accessToken = tok.AccessToken
	acc.expiresAt = tok.ExpiresAt
	acc.creds.AccessToken = tok.AccessToken
	acc.creds.ExpiresAt = tok.ExpiresAt.Unix()
	if tok.RefreshToken != "" {
		acc.creds.RefreshToken = tok.RefreshToken
	}
	acc.ready = true
	acc.lastErr = ""
	snapshot := acc.creds.Stored()
	acc.mu.Unlock()
	// 轮换后的 refresh_token 必须在释放单飞锁之前落库：否则进程此刻退出，
	// 库里留下的是已作废的旧值，下次启动就再也刷不动了。
	e.persist(acc, snapshot)
	e.setErr(nil)
	return nil
}

// persist 原子回写凭据（单条 UPDATE），不改账号状态。账号已被替换时跳过。
func (e *Engine) persist(acc *account, creds Credentials) {
	if e.st == nil || acc.removed.Load() {
		return
	}
	dbID, err := strconv.ParseInt(acc.id, 10, 64)
	if err != nil {
		return
	}
	if err := e.st.UpdateAccountRawCredentials(dbID, engine.MarshalCompact(creds)); err != nil {
		acc.mu.Lock()
		acc.lastErr = "凭据回写失败: " + err.Error()
		acc.mu.Unlock()
	}
}

func (e *Engine) token(ctx context.Context, acc *account) (string, error) {
	if err := e.ensureToken(ctx, acc, ""); err != nil {
		return "", err
	}
	acc.mu.Lock()
	defer acc.mu.Unlock()
	if acc.accessToken == "" {
		return "", errors.New("账号没有可用 access_token")
	}
	return acc.accessToken, nil
}

// do 发一次 /__api 请求：401 时强制刷新 token 并重试一次。返回的响应已确认 2xx。
func (e *Engine) do(ctx context.Context, acc *account, method, path string, body any, accept string) (*http.Response, error) {
	client, err := e.httpClient(acc.proxy(e.proxy))
	if err != nil {
		return nil, err
	}
	for attempt := 0; attempt < 2; attempt++ {
		tok, err := e.token(ctx, acc)
		if err != nil {
			return nil, err
		}
		resp, err := apiRequest(ctx, client, e.baseURL, tok, method, path, body, accept)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp, nil
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		ferr := classifyHTTP(resp, raw)
		if ferr.Kind == kindAuth && attempt == 0 {
			if rerr := e.ensureToken(ctx, acc, tok); rerr != nil {
				return nil, fmt.Errorf("access_token 已失效且刷新失败: %w", rerr)
			}
			continue
		}
		ferr.Message = method + " " + path + ": " + ferr.Message
		return nil, ferr
	}
	return nil, &Error{Kind: kindAuth, Message: "刷新后仍返回 401"}
}

// refreshCredits 读 /__api/billing/credits 展示剩余积分（尽力而为）。
func (e *Engine) refreshCredits(ctx context.Context, acc *account) {
	var out struct {
		Data struct {
			CreditsRemaining *float64 `json:"credits_remaining"`
			TokensRemaining  *float64 `json:"tokens_remaining"`
		} `json:"data"`
	}
	if err := e.getJSON(ctx, acc, http.MethodGet, "/__api/billing/credits", nil, &out); err != nil {
		return
	}
	parts := []string{}
	if out.Data.CreditsRemaining != nil {
		parts = append(parts, "积分 "+strconv.FormatFloat(*out.Data.CreditsRemaining, 'f', -1, 64))
	}
	if out.Data.TokensRemaining != nil {
		parts = append(parts, "tokens "+strconv.FormatFloat(*out.Data.TokensRemaining, 'f', -1, 64))
	}
	if len(parts) == 0 {
		return
	}
	acc.mu.Lock()
	acc.quota = strings.Join(parts, " · ")
	acc.mu.Unlock()
}

// ---- engine.Engine 接口 ----

func (e *Engine) Name() string { return e.name }

func (e *Engine) Describe() string {
	return "Google Flow Music（flowmusic.app，Lyria 3.5 / Lyria 3 Pro 音乐生成）"
}

// Ready 至少一个账号可用。
func (e *Engine) Ready() bool {
	e.mu.RLock()
	all := make([]*account, len(e.accounts))
	copy(all, e.accounts)
	e.mu.RUnlock()
	now := time.Now()
	for _, acc := range all {
		if e.usable(acc, now) {
			return true
		}
	}
	return false
}

func (e *Engine) hasEnabledAccount() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	for _, acc := range e.accounts {
		acc.mu.Lock()
		ok := acc.enabled
		acc.mu.Unlock()
		if ok {
			return true
		}
	}
	return false
}

// Chat 音乐模型也支持 /v1/chat/completions：取最后一条 user 文本作为风格描述，
// 其余参数用默认值（纯音乐、1:00），把两首的音频链接以 Markdown 媒体返回。
func (e *Engine) Chat(ctx context.Context, req model.ChatRequest) (*model.ChatResult, error) {
	prompt := ""
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if strings.EqualFold(req.Messages[i].Role, "user") {
			prompt = strings.TrimSpace(req.Messages[i].Text())
			break
		}
	}
	if prompt == "" {
		return nil, engine.InvalidRequest("缺少音乐风格描述（最后一条 user 消息）")
	}
	mreq := MusicRequest{
		Model:           req.Model,
		Prompt:          prompt,
		Instrumental:    true,
		DurationSeconds: engine.DefaultDurationSeconds,
		Ghostwriter:     "standard",
	}
	res, err := e.Generate(ctx, mreq)
	if err != nil {
		return &model.ChatResult{Engine: e.name, Model: req.Model}, err
	}
	return &model.ChatResult{Text: engine.MusicMarkdownWithWarnings(res.Clips, res.Warnings), Engine: e.name, Model: req.Model, ActualModel: res.ActualModel}, nil
}

// ChatStream 生成完成后一次性下发整段文本。
func (e *Engine) ChatStream(ctx context.Context, req model.ChatRequest, onDelta model.ChatStreamFunc) (*model.ChatResult, error) {
	res, err := e.Chat(ctx, req)
	if err != nil {
		return res, err
	}
	if onDelta != nil {
		if err := onDelta(res.Text); err != nil {
			return nil, err
		}
	}
	return res, nil
}

func (e *Engine) setErr(err error) {
	e.errMu.Lock()
	e.lastErr = err
	e.errMu.Unlock()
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
		"name":        e.name,
		"describe":    e.Describe(),
		"ready":       ready > 0,
		"ready_count": ready,
		"total":       len(accounts),
		"accounts":    accounts,
	}
	e.errMu.Lock()
	if e.lastErr != nil {
		out["error"] = e.lastErr.Error()
	}
	e.errMu.Unlock()
	return out
}

// Passthrough 不做通用透传；/v1/music/generations 走 ServeMusicGeneration。
func (e *Engine) Passthrough() bool { return false }

func (e *Engine) ServePassthrough(ctx context.Context, method, path string, body io.Reader, contentType string, w engine.PassthroughWriter) error {
	return errors.New("flowmusic 引擎不支持通用透传")
}

// Close 无后台协程。
func (e *Engine) Close() {
	e.StopAutoRefresh()
}
