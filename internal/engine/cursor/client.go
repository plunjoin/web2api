// client.go Cursor agent API 的传输层。
//
// 一次对话是一个 Connect 双向流（agent.v1.AgentService/Run）：优先走 HTTP/2，
// 服务端配置或网络明确不支持时退回 HTTP/1.1（RunSSE 下行 + BidiAppend 上行）。
// 流里服务端会索要历史 blob、询问 MCP 工具列表与环境信息，这些当场回答；
// 模型调用调用方的工具时交回调用方，Cursor 自己的 shell/文件/编辑工具一律拒绝。
package cursor

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/net/proxy"

	"web2api/internal/engine"
)

const (
	apiBase            = "https://api2.cursor.sh"
	agentFallback      = "https://agentn.global.api5.cursor.sh"
	connectUserAgent   = "connect-es/1.6.1"
	allowedToolsHeader = "mcp_tool_call,get_mcp_tools_tool_call"

	h2HeadWait = 15 * time.Second // HTTP/2 Run 等响应头的时间
	h2BlockFor = 10 * time.Minute // HTTP/2 被判定不可用后改走 HTTP/1.1 的时长

	h1AppendWait = 60 * time.Second // 单个 BidiAppend 的基础超时
	h1AtOnce     = 16               // 同时在途的 BidiAppend 数

	heartbeatEvery = 5 * time.Second  // 客户端心跳间隔
	idleTimeout    = 60 * time.Second // 一条消息都没有的超时
	quietTimeout   = 4 * time.Minute  // 只剩心跳的超时
	countWait      = 60 * time.Second // 工具调用到齐但计数迟迟不来的等待
	usageWait      = 1 * time.Second  // 调用到齐后等用量的时间

	unaryTimeout = 15 * time.Second
)

// regionPattern 匹配「Cursor 只在部分地区服务」的拒绝。
var regionPattern = regexp.MustCompile(`(?i)region`)

// maxModePattern 匹配「该模型必须开 Max Mode」的拒绝。
var maxModePattern = regexp.MustCompile(`(?i)max[ _]mode[ _]required|requires max mode`)

// h2BlockPattern 匹配说明 HTTP/2 本身走不通的错误文本。
var h2BlockPattern = regexp.MustCompile(`(?i)h2 is not supported|alpn|nghttp2|protocol error`)

// netCodes 是连接本身的失败，说明不了 HTTP/2 支不支持。
var netCodes = []string{"ECONNREFUSED", "ENOTFOUND", "EAI_AGAIN", "ENETUNREACH", "EHOSTUNREACH", "ECONNRESET", "ETIMEDOUT", "ECONNABORTED", "EPIPE"}

// statusError 是带下游 HTTP 状态码与作用域的 Cursor 错误。
// 作用域决定账号池怎么处置：账号级冷却、模型级不动账号、请求级不重试。
type statusError struct {
	code    int
	message string
	scope   errorScope
	cause   error // 非 nil 时错误链可 errors.Is 到它（请求级错误挂 engine.ErrInvalidRequest）
}

// errorScope 错误的作用范围。
type errorScope int

const (
	scopeRequest  errorScope = iota // 请求本身的问题，换账号也一样
	scopeAccount                    // 这个账号的问题（凭据、额度）
	scopeModel                      // 这个模型在这个账号上的问题（地区、数据策略、免费档）
	scopeUpstream                   // 网络或上游临时故障
)

func (e *statusError) Error() string {
	if e.cause != nil {
		return fmt.Sprintf("%s: %s", e.cause.Error(), e.message)
	}
	return e.message
}

func (e *statusError) Unwrap() error { return e.cause }

func (e *statusError) HTTPStatus() int { return e.code }

// invalidRequest 构造请求级 400：换账号也一样，错误链可 errors.Is 到
// engine.ErrInvalidRequest，网关据此不重试。
func invalidRequest(msg string) error {
	return &statusError{code: 400, message: msg, scope: scopeRequest, cause: engine.ErrInvalidRequest}
}

// isStatus 取出错误链上的 Cursor 状态错误。
func isStatus(err error) (*statusError, bool) {
	var se *statusError
	if errors.As(err, &se) {
		return se, true
	}
	return nil, false
}

// ---- 错误映射 ----

// failure 解析 Connect 结束帧或 HTTP 错误体的 JSON，映射成状态错误。
func failure(status int, text string) *statusError {
	var body struct {
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Details []struct {
				Debug struct {
					Details struct {
						Title  string `json:"title"`
						Detail string `json:"detail"`
					} `json:"details"`
				} `json:"debug"`
			} `json:"details"`
		} `json:"error"`
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal([]byte(text), &body) != nil {
		return statusOf(status, "", strings.TrimSpace(text))
	}
	code, msg := body.Code, body.Message
	if body.Error != nil {
		code, msg = body.Error.Code, body.Error.Message
		for _, d := range body.Error.Details {
			t := strings.Trim(d.Debug.Details.Title+": "+d.Debug.Details.Detail, ": ")
			if t != "" {
				msg = t
			}
		}
	}
	if msg == "" || msg == "Error" {
		msg = code
	}
	if code == "" && status >= 200 && status < 300 {
		return nil // 流正常结束
	}
	return statusOf(status, code, msg)
}

// statusOf 按 Connect 错误码与文案决定状态码与作用域。
func statusOf(status int, code, msg string) *statusError {
	if strings.TrimSpace(msg) == "" {
		msg = http.StatusText(status)
	}
	low := strings.ToLower(msg)
	out := func(code int, scope errorScope, message string) *statusError {
		e := &statusError{code: code, message: message, scope: scope}
		// 请求级 400 一律挂上 ErrInvalidRequest，路由层按错误链判定不可重试。
		if code == 400 && scope == scopeRequest {
			e.cause = engine.ErrInvalidRequest
		}
		return e
	}
	// 内容审核拒绝也标 unauthenticated，但它是请求问题，不是账号问题。
	if strings.Contains(low, "the provider refused to serve this request based on the content") {
		return out(400, scopeRequest, msg)
	}
	if policyUnapproved(low) {
		return out(403, scopeModel, strings.TrimRight(msg, ". ")+" — 该模型需要先在 Cursor 控制台批准数据保留策略：以该账号登录打开 "+policyPage(low)+"（团队账号由管理员批准一次即可），然后重试")
	}
	if regionPattern.MatchString(msg) {
		return out(403, scopeModel, msg+" — Cursor 只在部分地区服务该账号，重新登录不会改变这一点")
	}
	if code == "permission_denied" {
		return out(403, scopeModel, msg)
	}
	if code == "unauthenticated" || status == 401 || strings.Contains(low, "expired") {
		return out(401, scopeAccount, msg)
	}
	contextTooLong := strings.Contains(low, "too long") || strings.Contains(low, "context length") || strings.Contains(low, "too many tokens")
	limit := strings.Contains(low, "quota") || strings.Contains(low, "rate limit") || strings.Contains(low, "usage limit")
	if !limit && (code == "resource_exhausted" || status == 429) && freePlanPattern.MatchString(low) {
		return out(403, scopeModel, msg+" — 免费档账号在当前设置下用不了这个模型")
	}
	if code == "resource_exhausted" && !limit && !limitWordPattern.MatchString(low) && transientPattern.MatchString(low) {
		return out(503, scopeUpstream, msg)
	}
	if code == "resource_exhausted" || limit {
		return out(429, scopeAccount, "usage limit reached: "+msg)
	}
	if contextTooLong {
		return out(400, scopeRequest, "输入超过模型上下文长度: "+msg)
	}
	if code == "invalid_argument" {
		return out(400, scopeRequest, msg)
	}
	if code == "unavailable" {
		return out(503, scopeUpstream, msg)
	}
	if code != "" {
		return out(502, scopeUpstream, msg)
	}
	if status >= 500 {
		return out(status, scopeUpstream, msg)
	}
	if status == 429 {
		return out(429, scopeAccount, msg)
	}
	return out(status, scopeRequest, msg)
}

var (
	policyPattern    = regexp.MustCompile(`acknowledge.{0,80}data retention polic`)
	freePlanPattern  = regexp.MustCompile(`^model unavailable on free(?:\s*:|\.?$)`)
	limitWordPattern = regexp.MustCompile(`\blimit\b`)
	transientPattern = regexp.MustCompile(`network error|trouble connecting|temporar|try again`)
)

func policyUnapproved(low string) bool {
	return strings.Contains(low, "review data policy") || policyPattern.MatchString(low)
}

func policyPage(low string) string {
	if strings.Contains(low, "fable") {
		return "https://cursor.com/dashboard/restricted_models/claude-fable-5"
	}
	return "https://cursor.com/dashboard"
}

// connectCode 是没有 Connect 错误体时按 HTTP 状态推断的错误码。
func connectCode(status int) string {
	switch status {
	case 400:
		return "invalid_argument"
	case 401:
		return "unauthenticated"
	case 403:
		return "permission_denied"
	case 429:
		return "resource_exhausted"
	default:
		return "unavailable"
	}
}

// ---- 请求头与一元 JSON 调用 ----

// apiClient 是一个账号对 Cursor API 的访问：token、版本号与 HTTP 客户端。
type apiClient struct {
	token   string
	version string // x-cursor-client-version，如 cli-2026.09.23-86fc751
	teamID  string
	http    *http.Client
	proxy   string
	tz      string
}

// headers 是 agent 流与一元调用共用的请求头。
func (c *apiClient) headers(contentType string) http.Header {
	h := http.Header{
		"Content-Type":             {contentType},
		"Connect-Protocol-Version": {"1"},
		"User-Agent":               {connectUserAgent},
		"Authorization":            {"Bearer " + c.token},
		"X-Cursor-Client-Version":  {c.version},
		"X-Cursor-Client-Type":     {"cli"},
		"X-Cursor-Timezone":        {c.tz},
		"X-Ghost-Mode":             {"true"},
	}
	if c.teamID != "" {
		h.Set("X-Cursor-Team-Id", c.teamID)
	}
	return h
}

// unaryJSON 发起一个 Connect 一元 JSON 调用并解码响应。
func (c *apiClient) unaryJSON(ctx context.Context, path string, body any, timeout time.Duration, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiBase+"/"+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header = c.headers("application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("连接 Cursor API 失败: %w", err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return err
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return failure(res.StatusCode, string(data))
	}
	if out == nil || len(data) == 0 {
		return nil
	}
	return json.Unmarshal(data, out)
}

// identity 是账号的邮箱与套餐名，管理台展示用。
type identity struct {
	email, plan string
}

// whoIs 查询账号邮箱与套餐名。失败返回零值，不影响聊天。
func (c *apiClient) whoIs(ctx context.Context) identity {
	var me struct {
		Email string `json:"email"`
	}
	var plan struct {
		PlanInfo struct {
			PlanName string `json:"planName"`
		} `json:"planInfo"`
	}
	out := identity{}
	if c.unaryJSON(ctx, "aiserver.v1.DashboardService/GetMe", map[string]any{}, unaryTimeout, &me) == nil {
		out.email = me.Email
	}
	if c.unaryJSON(ctx, "aiserver.v1.DashboardService/GetPlanInfo", map[string]any{}, unaryTimeout, &plan) == nil {
		out.plan = plan.PlanInfo.PlanName
	}
	return out
}

// ---- API key 兑换 ----

// keyToken 把用户 API key 兑换成 access token。token 约两个月有效，没有刷新。
func keyToken(ctx context.Context, client *http.Client, key string) (string, time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, unaryTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiBase+"/auth/exchange_user_api_key", strings.NewReader("{}"))
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	res, err := client.Do(req)
	if err != nil {
		return "", time.Time{}, &statusError{code: 502, message: "连接不上 Cursor API: " + err.Error(), scope: scopeUpstream}
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode >= 500 {
		return "", time.Time{}, &statusError{code: 502, message: fmt.Sprintf("Cursor API 返回 HTTP %d", res.StatusCode), scope: scopeUpstream}
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return "", time.Time{}, failure(res.StatusCode, string(data))
	}
	var body struct {
		AccessToken string `json:"accessToken"`
	}
	if json.Unmarshal(data, &body) != nil || body.AccessToken == "" {
		return "", time.Time{}, &statusError{code: 401, message: "Cursor 没有接受这个 API key", scope: scopeAccount}
	}
	return body.AccessToken, tokenExpiry(body.AccessToken), nil
}

// tokenExpiry 读 JWT 的 exp（不校验签名）。读不到时返回零值。
func tokenExpiry(tok string) time.Time {
	parts := strings.Split(tok, ".")
	if len(parts) < 2 {
		return time.Time{}
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil || claims.Exp <= 0 {
		return time.Time{}
	}
	return time.Unix(claims.Exp, 0)
}

// ---- 模型目录拉取 ----

// modelFetch 是一次目录拉取的结果。partial 表示辅助 RPC 有失败。
type modelFetch struct {
	raw     []entry
	partial bool
}

// fetchModels 拉三个一元接口并合并成目录。辅助 RPC 失败时标 partial，
// 由调用方决定是否沿用旧目录。
func (c *apiClient) fetchModels(ctx context.Context) (modelFetch, error) {
	var picker struct {
		Models []pickerModel `json:"models"`
	}
	var usable struct {
		Models []usableModel `json:"models"`
	}
	var catalog struct {
		Models []pickerModel `json:"models"`
	}
	if err := c.unaryJSON(ctx, "aiserver.v1.AiService/AvailableModels", map[string]any{
		"useModelParameters": true, "doNotUseMarkdown": true,
	}, 30*time.Second, &picker); err != nil {
		return modelFetch{}, err
	}
	usableErr := c.unaryJSON(ctx, "agent.v1.AgentService/GetUsableModels", map[string]any{}, secondaryList, &usable)
	catalogErr := c.unaryJSON(ctx, "aiserver.v1.AiService/AvailableModels", map[string]any{
		"useModelParameters": true, "doNotUseMarkdown": true, "scope": 3,
	}, secondaryList, &catalog)

	ids := map[string]bool{}
	for _, m := range usable.Models {
		if m.ModelID != "" {
			ids[m.ModelID] = true
		}
		if m.DisplayModelID != "" {
			ids[m.DisplayModelID] = true
		}
	}
	pickerModels := picker.Models
	var idSet map[string]bool
	if len(ids) > 0 {
		idSet = ids
		pickerModels = append(append([]pickerModel{}, picker.Models...), fromCatalog(picker.Models, catalog.Models, ids)...)
	}
	raw := modelsOf(pickerModels, idSet, usable.Models)
	if len(raw) == 0 {
		return modelFetch{}, errors.New("Cursor 没有返回任何模型")
	}
	partial := usableErr != nil || catalogErr != nil
	if usableErr != nil && onlyAuto(raw) {
		return modelFetch{}, usableErr
	}
	return modelFetch{raw: raw, partial: partial}, nil
}

func onlyAuto(raw []entry) bool {
	for _, e := range raw {
		if !autoEntry(e.id) && !autoEntry(e.run) {
			return false
		}
	}
	return true
}

// ---- 服务端配置与端点缓存 ----

// endpoint 是一个 token 的 agent 端点缓存。
type endpoint struct {
	url     string
	at      time.Time
	listed  bool // 来自服务端配置，而不是回退地址
	forceH1 bool
}

// endpoints 按 token 哈希缓存 agent 端点。
type endpoints struct {
	mu    sync.Mutex
	have  map[string]endpoint
	h1For time.Time // 此前所有 Run 直接走 HTTP/1.1
}

func newEndpoints() *endpoints { return &endpoints{have: map[string]endpoint{}} }

// config 返回 agent 端点。fresh 为真或缓存超过一分钟且并非服务端给出时重新查询。
func (es *endpoints) config(ctx context.Context, c *apiClient, fresh bool) (base string, forceH1 bool) {
	h := tokenHash(c.token)
	es.mu.Lock()
	had, ok := es.have[h]
	es.mu.Unlock()
	if ok && !fresh && (had.listed || time.Since(had.at) < time.Minute) {
		return had.url, had.forceH1
	}
	got := endpoint{url: agentFallback, at: time.Now()}
	var cfg struct {
		HTTP2Config    any `json:"http2Config"`
		AgentURLConfig struct {
			AgentURL  string `json:"agentUrl"`
			AgentnURL string `json:"agentnUrl"`
		} `json:"agentUrlConfig"`
	}
	if c.unaryJSON(ctx, "aiserver.v1.ServerConfigService/GetServerConfig", map[string]any{}, 10*time.Second, &cfg) == nil {
		got.forceH1 = serverForcesH1(cfg.HTTP2Config)
		for _, raw := range []string{cfg.AgentURLConfig.AgentURL, cfg.AgentURLConfig.AgentnURL} {
			u, err := url.Parse(raw)
			if err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" {
				got.url = strings.TrimRight(raw, "/")
				got.listed = true
				break
			}
		}
	}
	es.mu.Lock()
	es.have[h] = got
	es.mu.Unlock()
	return got.url, got.forceH1
}

// h1Blocked 报告 HTTP/2 不可用，后续 Run 在 h2BlockFor 内直接走 HTTP/1.1。
func (es *endpoints) h1Blocked() {
	es.mu.Lock()
	es.h1For = time.Now().Add(h2BlockFor)
	es.mu.Unlock()
}

// h1Cleared 清除 HTTP/1.1 强制（地区错误重试时调用）。
func (es *endpoints) h1Cleared() {
	es.mu.Lock()
	es.h1For = time.Time{}
	es.mu.Unlock()
}

func (es *endpoints) forceH1Now() bool {
	es.mu.Lock()
	defer es.mu.Unlock()
	return time.Now().Before(es.h1For)
}

// serverForcesH1 判断服务端配置是否禁用了 HTTP/2 双向流。
func serverForcesH1(v any) bool {
	switch t := v.(type) {
	case float64:
		return t == 1 || t == 3
	case string:
		switch t {
		case "HTTP2_CONFIG_FORCE_ALL_DISABLED", "FORCE_ALL_DISABLED",
			"HTTP2_CONFIG_FORCE_BIDI_DISABLED", "FORCE_BIDI_DISABLED":
			return true
		}
	}
	return false
}

// ---- Run 传输 ----

// runTransport 是一次 Run 的双向通道：write 发一条客户端消息，read 逐帧读服务端消息。
type runTransport interface {
	write(msg []byte) error
	frames() *frameReader
	status() int
	body() ([]byte, error) // 非 2xx 时的响应体
	close()
	h1() bool
}

// openRun 打开一次 Run。HTTP/2 打不开且判定为协议不支持时改走 HTTP/1.1。
func openRun(ctx context.Context, c *apiClient, es *endpoints, base string, forceH1 bool) (runTransport, error) {
	headers := c.headers("application/connect+proto")
	headers.Set("X-Request-Id", uuid.NewString())
	headers.Set("X-Cursor-Agent-Allowed-Tools", allowedToolsHeader)
	if !forceH1 && !es.forceH1Now() {
		t, err := openH2(ctx, c, base, headers)
		switch {
		case err == nil:
			return t, nil
		case errors.Is(err, errH2Blocked):
			es.h1Blocked()
		case !errors.Is(err, errH2Failed):
			return nil, err
		}
	}
	return openH1(ctx, c, headers)
}

var (
	errH2Failed  = errors.New("http2 打开失败")
	errH2Blocked = errors.New("http2 不可用")
)

// h2Transport 走标准库的 HTTP/2 双向流。Go 1.27 起 x/net/http2 的 ClientConn
// 不再导出可用方法，所以用 net/http：DialTLSContext 交回已握手的 h2 连接，
// 并 ForceAttemptHTTP2。响应头超时由调用方取消请求，不能靠 ResponseHeaderTimeout：
// 请求体是一直开着的管道，超时计时要等请求体写完才会启动。
type h2Transport struct {
	t1     *http.Transport
	res    *http.Response
	pw     *io.PipeWriter
	read   *frameReader
	cancel context.CancelFunc
	mu     sync.Mutex
	closed bool
}

func openH2(ctx context.Context, c *apiClient, base string, headers http.Header) (*h2Transport, error) {
	u, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	t1 := &http.Transport{
		DialTLSContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
			// net/http 拨号用的是去掉取消的上下文，超时得加在这里。
			dctx, stop := context.WithTimeout(dctx, h2HeadWait)
			defer stop()
			return dialTLS(dctx, c.proxy, u)
		},
		ForceAttemptHTTP2: true,
	}
	pr, pw := io.Pipe()
	reqCtx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, strings.TrimRight(base, "/")+"/agent.v1.AgentService/Run", pr)
	if err != nil {
		cancel()
		_ = pw.Close()
		return nil, err
	}
	req.Header = headers
	type got struct {
		res *http.Response
		err error
	}
	ch := make(chan got, 1)
	go func() {
		res, doErr := (&http.Client{Transport: t1}).Do(req)
		ch <- got{res, doErr}
	}()
	timer := time.NewTimer(h2HeadWait)
	defer timer.Stop()
	select {
	case g := <-ch:
		if g.err != nil {
			cancel()
			_ = pw.Close()
			t1.CloseIdleConnections()
			return nil, classifyH2(g.err)
		}
		return &h2Transport{t1: t1, res: g.res, pw: pw, read: &frameReader{r: g.res.Body}, cancel: cancel}, nil
	case <-timer.C:
		cancel()
		_ = pw.Close()
		t1.CloseIdleConnections()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: %ds 内没有 HTTP/2 响应", errH2Blocked, int(h2HeadWait.Seconds()))
	case <-ctx.Done():
		cancel()
		_ = pw.Close()
		t1.CloseIdleConnections()
		return nil, ctx.Err()
	}
}

// classifyH2 把 HTTP/2 打开阶段的错误分成「协议不支持」与「连接失败」。
func classifyH2(err error) error {
	if err == nil {
		return nil
	}
	text := err.Error()
	for _, code := range netCodes {
		if strings.Contains(text, code) {
			return fmt.Errorf("%w: %s", errH2Failed, text)
		}
	}
	if h2BlockPattern.MatchString(text) {
		return fmt.Errorf("%w: %s", errH2Blocked, text)
	}
	return fmt.Errorf("%w: %s", errH2Failed, text)
}

// dialTLS 按代理类型拨到目标并完成 TLS（ALPN h2）。
func dialTLS(ctx context.Context, proxyURL string, u *url.URL) (net.Conn, error) {
	host := u.Host
	if u.Port() == "" {
		if u.Scheme == "http" {
			host += ":80"
		} else {
			host += ":443"
		}
	}
	var raw net.Conn
	var err error
	switch {
	case proxyURL == "":
		var d net.Dialer
		raw, err = d.DialContext(ctx, "tcp", host)
	default:
		pu, perr := url.Parse(proxyURL)
		if perr != nil {
			return nil, fmt.Errorf("代理地址无效: %w", perr)
		}
		switch pu.Scheme {
		case "socks5", "socks5h":
			dialer, derr := proxy.FromURL(pu, proxy.Direct)
			if derr != nil {
				return nil, derr
			}
			raw, err = dialer.(proxy.ContextDialer).DialContext(ctx, "tcp", host)
		default:
			raw, err = dialCONNECT(ctx, pu, host)
		}
	}
	if err != nil {
		return nil, err
	}
	if u.Scheme == "http" {
		return raw, nil
	}
	tlsConn := tls.Client(raw, &tls.Config{ServerName: u.Hostname(), NextProtos: []string{"h2"}})
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		_ = raw.Close()
		return nil, err
	}
	if tlsConn.ConnectionState().NegotiatedProtocol != "h2" {
		_ = tlsConn.Close()
		return nil, fmt.Errorf("h2 is not supported: ALPN 协商结果是 %q", tlsConn.ConnectionState().NegotiatedProtocol)
	}
	return tlsConn, nil
}

// dialCONNECT 通过 HTTP 代理的 CONNECT 隧道拨到目标。
func dialCONNECT(ctx context.Context, proxyURL *url.URL, host string) (net.Conn, error) {
	addr := proxyURL.Host
	if proxyURL.Port() == "" {
		addr += ":80"
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	req := "CONNECT " + host + " HTTP/1.1\r\nHost: " + host + "\r\n"
	if proxyURL.User != nil {
		pass, _ := proxyURL.User.Password()
		req += "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(proxyURL.User.Username()+":"+pass)) + "\r\n"
	}
	req += "\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		_ = conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_ = conn.Close()
		return nil, fmt.Errorf("代理 CONNECT 返回 %s", resp.Status)
	}
	return conn, nil
}

func (t *h2Transport) write(msg []byte) error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return io.ErrClosedPipe
	}
	pw := t.pw
	t.mu.Unlock()
	_, err := pw.Write(frame(msg))
	return err
}

func (t *h2Transport) frames() *frameReader { return t.read }

func (t *h2Transport) status() int { return t.res.StatusCode }

func (t *h2Transport) body() ([]byte, error) {
	return io.ReadAll(io.LimitReader(t.res.Body, 1<<20))
}

func (t *h2Transport) close() {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	t.closed = true
	pw, res, cancel, t1 := t.pw, t.res, t.cancel, t.t1
	t.mu.Unlock()
	cancel()
	_ = pw.Close()
	if res != nil {
		_ = res.Body.Close()
	}
	t1.CloseIdleConnections()
}

func (t *h2Transport) h1() bool { return false }

// h1Transport 是 HTTP/1.1 回退：RunSSE 下行，每条消息一次 BidiAppend 上行。
type h1Transport struct {
	c       *apiClient
	headers http.Header
	id      string
	read    *frameReader
	pr      *io.PipeReader
	pw      *io.PipeWriter

	mu      sync.Mutex
	going   chan struct{} // 容量 h1AtOnce，在途的 append
	seq     int
	closed  bool
	errOnce sync.Once
}

func openH1(ctx context.Context, c *apiClient, headers http.Header) (*h1Transport, error) {
	t := &h1Transport{
		c:       c,
		headers: headers.Clone(),
		id:      headers.Get("X-Request-Id"),
		going:   make(chan struct{}, h1AtOnce),
	}
	t.pr, t.pw = io.Pipe()
	t.read = &frameReader{r: t.pr}
	go t.runSSE(ctx)
	return t, nil
}

// runSSE 打开下行流，把字节推进管道。
func (t *h1Transport) runSSE(ctx context.Context) {
	body := frame(newPB().str(1, t.id).done())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiBase+"/agent.v1.AgentService/RunSSE", bytes.NewReader(body))
	if err != nil {
		t.fail(err.Error())
		return
	}
	req.Header = t.headers.Clone()
	req.Header.Set("Content-Type", "application/connect+proto")
	req.Header.Set("X-Cursor-Streaming", "true")
	req.Header.Set("Accept-Encoding", "identity")
	res, err := t.c.http.Do(req)
	if err != nil {
		t.fail("RunSSE: " + err.Error())
		return
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		data, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		t.endFrame(res.StatusCode, string(data))
		return
	}
	buf := make([]byte, 32*1024)
	for {
		n, rerr := res.Body.Read(buf)
		if n > 0 {
			if _, werr := t.pw.Write(buf[:n]); werr != nil {
				return
			}
		}
		if rerr != nil {
			if rerr != io.EOF {
				t.fail("RunSSE: " + rerr.Error())
				return
			}
			_ = t.pw.Close()
			return
		}
	}
}

// fail 用一个 Connect 错误结束帧终止下行流。
func (t *h1Transport) fail(msg string) {
	t.errOnce.Do(func() {
		body, _ := json.Marshal(map[string]any{"error": map[string]string{"code": "unavailable", "message": msg}})
		f := frame(body)
		f[0] = 2
		_, _ = t.pw.Write(f)
		_ = t.pw.Close()
	})
}

// endFrame 把非 2xx 响应转成 Connect 结束帧。
func (t *h1Transport) endFrame(status int, text string) {
	var parsed struct {
		Code string `json:"code"`
	}
	code := connectCode(status)
	message := strings.TrimSpace(text)
	if json.Unmarshal([]byte(text), &parsed) == nil && parsed.Code != "" {
		code = parsed.Code
	}
	if message == "" {
		message = fmt.Sprintf("HTTP %d", status)
	}
	body, _ := json.Marshal(map[string]any{"error": map[string]string{"code": code, "message": message}})
	f := frame(body)
	f[0] = 2
	_, _ = t.pw.Write(f)
	_ = t.pw.Close()
}

// write 把一条消息经 BidiAppend 上行。KV 回复（首字节 0x1a）可与其他请求并行，
// 其余消息等先前的全部完成后再单独发送。
func (t *h1Transport) write(msg []byte) error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return io.ErrClosedPipe
	}
	n := t.seq
	t.seq++
	t.mu.Unlock()
	alone := len(msg) == 0 || msg[0] != 0x1a
	if alone {
		// 等所有在途请求完成。
		for i := 0; i < h1AtOnce; i++ {
			t.going <- struct{}{}
		}
		for i := 0; i < h1AtOnce; i++ {
			<-t.going
		}
	}
	t.going <- struct{}{}
	err := t.append(msg, n)
	<-t.going
	return err
}

// append 发送一个 BidiAppend。超时或失败时用结束帧终止整个 Run。
func (t *h1Transport) append(msg []byte, n int) error {
	body := newPB().str(1, hex.EncodeToString(msg)).bytes(2, newPB().str(1, t.id)).varint(3, uint64(n)).done()
	ms := h1AppendWait + time.Duration((len(body)+65535)/65536)*time.Second
	ctx, cancel := context.WithTimeout(context.Background(), ms)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiBase+"/aiserver.v1.BidiService/BidiAppend", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header = t.headers.Clone()
	req.Header.Set("Content-Type", "application/proto")
	res, err := t.c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			t.fail(fmt.Sprintf("BidiAppend 在 %ds 内没有应答", int(ms.Seconds())))
			return ctx.Err()
		}
		t.fail("BidiAppend: " + err.Error())
		return err
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode < 200 || res.StatusCode > 299 {
		t.endFrame(res.StatusCode, string(data))
		return fmt.Errorf("BidiAppend HTTP %d", res.StatusCode)
	}
	return nil
}

func (t *h1Transport) frames() *frameReader { return t.read }

func (t *h1Transport) status() int { return 200 }

func (t *h1Transport) body() ([]byte, error) { return nil, nil }

func (t *h1Transport) close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	t.closed = true
	_ = t.pw.Close()
}

func (t *h1Transport) h1() bool { return true }

// ---- 解码 ----

// runEvent 是一次 Run 解出的一个片段。
type runEvent struct {
	text      string
	reasoning string
	call      *runCall
	stop      string // "stop" 或 "tool_calls"，非空表示回合结束
	usage     tokenCount
	err       *statusError
}

// runCall 是模型发起的一次调用方工具调用。
type runCall struct {
	index     int
	id, name  string
	arguments string
}

// tokenCount 是一次回合的 token 用量。
type tokenCount struct {
	input, output, cacheRead, cacheWrite, reasoning int
	estimated                                       bool
}

func (u tokenCount) prompt() int { return u.input + u.cacheRead + u.cacheWrite }

// usageOf 从用量消息里取计数。shift 为 1 时对应 ModelCallCompletedUpdate，
// 其计数字段比 TurnEndedUpdate 整体后移一位。
func usageOf(fs []field, shift int) tokenCount {
	inp := int(pbNum(fs, 1+shift))
	cr := int(pbNum(fs, 3+shift))
	cw := int(pbNum(fs, 4+shift))
	return tokenCount{
		input:      max(inp-cr-cw, 0),
		output:     int(pbNum(fs, 2+shift)),
		cacheRead:  cr,
		cacheWrite: cw,
		reasoning:  int(pbNum(fs, 5+shift)),
	}
}

// seenReport 记录一次空回复里服务端到底发了什么，便于报错时说清楚。
type seenReport struct {
	thinking int
	refused  map[int]int
	updates  map[int]int
	messages map[int]int
}

func (s *seenReport) count(m map[int]int, k int) {
	if m == nil {
		return
	}
	m[k]++
}

// frameResult 是唯一的读帧协程交给解码循环的一帧或一个错误。
// frameReader 不能并发读，所以整次 decode 只有这一个读者。
type frameResult struct {
	ev  frameEvent
	err error
}

// decode 读服务端消息流，产出文本、思考、工具调用与最终用量。
// 服务端索要 blob、工具列表或环境信息时当场回答；Cursor 自己的工具一律拒绝。
func decode(ctx context.Context, tr runTransport, blobs map[string][]byte, tools []toolSpec, estimate int) <-chan runEvent {
	out := make(chan runEvent)
	go func() {
		defer close(out)
		emit := func(e runEvent) bool {
			select {
			case out <- e:
				return true
			case <-ctx.Done():
				return false
			}
		}
		send := func(msg []byte) { _ = tr.write(msg) }
		closeExec := func(id uint64) {
			send(newPB().bytes(5, newPB().bytes(1, newPB().varint(1, id))).done())
		}

		var (
			calls, answered, listed int
			ended                   bool
			said, wrote             int
			usage                   tokenCount
			modelCounts             []tokenCount
			seen                    = seenReport{refused: map[int]int{}, updates: map[int]int{}, messages: map[int]int{}}
			heardAt                 = time.Now()
			startedAt               = time.Now()
			gotAny                  bool
		)
		frames := make(chan frameResult, 1)
		quit := make(chan struct{})
		defer close(quit)
		go func() {
			fr := tr.frames()
			for {
				ev, err := fr.next()
				select {
				case frames <- frameResult{ev: ev, err: err}:
				case <-quit:
					return
				}
				if err != nil {
					return
				}
			}
		}()
		for {
			var wait time.Duration
			switch {
			case calls > 0 && listed == 0:
				wait = time.Until(heardAt.Add(countWait))
			default:
				w := quietTimeout
				if !gotAny {
					w = idleTimeout
				}
				wait = time.Until(startedAt.Add(w))
				if rest := time.Until(heardAt.Add(w)); rest < wait {
					wait = rest
				}
			}
			if wait < 0 {
				wait = 0
			}
			timer := time.NewTimer(wait)
			var g frameResult
			var cut bool
			select {
			case g = <-frames:
				timer.Stop()
			case <-timer.C:
				cut = true
			case <-ctx.Done():
				timer.Stop()
				return
			}
			if cut {
				if calls > 0 && listed == 0 {
					emit(finish(calls, said, estimate, usage, false))
					return
				}
				emit(runEvent{err: &statusError{code: 502, scope: scopeUpstream, message: "Cursor 没有继续回复，流超时（可重试）"}})
				return
			}
			if g.err != nil {
				if calls > 0 && strings.Contains(g.err.Error(), "EOF") {
					emit(finish(calls, said, estimate, usage, false))
					return
				}
				if g.err == io.EOF {
					if calls > 0 {
						emit(finish(calls, said, estimate, usage, false))
					} else {
						emit(runEvent{err: &statusError{code: 502, scope: scopeUpstream, message: "回复中断: EOF"}})
					}
					return
				}
				emit(runEvent{err: &statusError{code: 502, scope: scopeUpstream, message: "回复中断: " + g.err.Error()}})
				return
			}
			f := g.ev
			gotAny = true
			if !heartbeat(f.data) {
				heardAt = time.Now()
				startedAt = time.Now()
			}
			if f.end {
				if e := failure(200, string(f.data)); e != nil {
					emit(runEvent{err: e})
				} else if wrote == 0 && calls == 0 {
					emit(runEvent{err: emptyReply("Run 流结束（"+endFrameText(f.data)+"）", seen, ended, usage)})
				} else {
					emit(finish(calls, said, estimate, usage, ended))
				}
				return
			}
			handing := false
			for _, m := range fields(f.data) {
				switch m.num {
				case 1: // interaction_update
					for _, u := range fields(m.data) {
						uf := fields(u.data)
						switch u.num {
						case 1:
							if t := pbStr(uf, 1); t != "" {
								said += len(t)
								wrote += len(t)
								if !emit(runEvent{text: t}) {
									return
								}
							}
						case 4:
							if t := pbStr(uf, 1); t != "" {
								said += len(t)
								seen.thinking += len(t)
								if !emit(runEvent{reasoning: t}) {
									return
								}
							}
						case 14: // 回合结束，带用量
							usage = usageOf(uf, 0)
							ended = true
							if calls == 0 {
								if wrote == 0 {
									emit(runEvent{err: emptyReply("Cursor 结束了回合", seen, true, usage)})
								} else {
									emit(finish(0, said, estimate, usage, true))
								}
								return
							}
						case 27: // 本步工具调用的数量
							listed = int(pbNum(uf, 1))
							if listed > 0 && calls+answered >= listed {
								handing = true
							}
						case 31: // 单次模型调用的用量
							if hasCount(uf) {
								modelCounts = append(modelCounts, usageOf(uf, 1))
							}
						default:
							seen.count(seen.updates, u.num)
						}
					}
				case 2: // exec_server_message：服务端要求客户端执行什么
					if call := execMessage(m.data, tools, send, closeExec, &seen); call != nil {
						said += len(call.arguments)
						call.index = calls
						calls++
						if !emit(runEvent{call: call}) {
							return
						}
					} else if !hasField(fields(m.data), 10) {
						answered++
					}
					if listed > 0 && calls+answered >= listed {
						handing = true
					}
				case 4: // kv_server_message：索要或存放 blob
					kvReply(m.data, blobs, send)
				case 7: // interaction_query：v1 不支持网页搜索，不回答
					seen.count(seen.messages, m.num)
				default:
					seen.count(seen.messages, m.num)
				}
			}
			if handing {
				usage = awaitUsage(ctx, frames, modelCounts, usageWait)
				emit(finish(calls, said, estimate, usage, ended))
				return
			}
		}
	}()
	return out
}

// hasCount 判断用量消息是否真的带了计数字段。
func hasCount(fs []field) bool {
	for _, f := range fs {
		if f.num >= 2 && f.num <= 6 {
			return true
		}
	}
	return false
}

func hasField(fs []field, num int) bool { return findField(fs, num) != nil }

// heartbeat 判断一条消息是不是纯心跳（每个字段都是只含子字段 13 的字段 1）。
func heartbeat(data []byte) bool {
	ms := fields(data)
	if len(ms) == 0 {
		return false
	}
	for _, m := range ms {
		if m.num != 1 {
			return false
		}
		for _, u := range fields(m.data) {
			if u.num != 13 {
				return false
			}
		}
	}
	return true
}

// awaitUsage 在调用到齐后最多再等一会儿，取本步的用量。
// 帧来自 decode 的唯一读者，不再另开读帧协程。
func awaitUsage(ctx context.Context, frames <-chan frameResult, have []tokenCount, wait time.Duration) tokenCount {
	if len(have) > 0 {
		return have[len(have)-1]
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case g := <-frames:
			if g.err != nil {
				return tokenCount{}
			}
			for _, m := range fields(g.ev.data) {
				if m.num != 1 {
					continue
				}
				for _, u := range fields(m.data) {
					if u.num != 31 {
						continue
					}
					uf := fields(u.data)
					if hasCount(uf) {
						return usageOf(uf, 1)
					}
				}
			}
		case <-timer.C:
			return tokenCount{}
		case <-ctx.Done():
			return tokenCount{}
		}
	}
}

// finish 汇总回合结果。没有真实计数时按字符估算并标记。
func finish(calls, said, estimate int, usage tokenCount, counted bool) runEvent {
	if !counted && usage.output == 0 && usage.input == 0 && usage.cacheRead == 0 && usage.cacheWrite == 0 {
		usage.output = (said + 3) / 4
		usage.input = estimate
		usage.estimated = true
	}
	stop := "stop"
	if calls > 0 {
		stop = "tool_calls"
	}
	return runEvent{stop: stop, usage: usage}
}

func endFrameText(data []byte) string {
	t := strings.TrimSpace(string(data))
	switch t {
	case "", "{}":
		return "空的结束帧"
	}
	if len(t) > 300 {
		t = t[:300] + "…"
	}
	return "结束帧: " + t
}

// emptyReply 构造说明「什么都没收到」的 502，带上服务端实际发过的内容。
func emptyReply(how string, seen seenReport, ended bool, usage tokenCount) *statusError {
	list := func(m map[int]int) string {
		var b strings.Builder
		for k, n := range m {
			if b.Len() > 0 {
				b.WriteString(", ")
			}
			if n > 1 {
				fmt.Fprintf(&b, "#%d ×%d", k, n)
			} else {
				fmt.Fprintf(&b, "#%d", k)
			}
		}
		return b.String()
	}
	parts := []string{how}
	if seen.thinking > 0 {
		parts = append(parts, fmt.Sprintf("有 %d 字思考，但没有文本也没有工具调用", seen.thinking))
	} else {
		parts = append(parts, "没有思考、没有文本、没有工具调用")
	}
	if ended {
		parts = append(parts, fmt.Sprintf("Cursor 统计了 %d 个输出 token", usage.output))
	}
	if len(seen.refused) > 0 {
		parts = append(parts, "Cursor 自己的工具被拒绝: "+list(seen.refused))
	}
	if len(seen.updates) > 0 {
		parts = append(parts, "未读取的更新: "+list(seen.updates))
	}
	if len(seen.messages) > 0 {
		parts = append(parts, "未读取的消息: "+list(seen.messages))
	}
	return &statusError{code: 502, scope: scopeUpstream, message: "空回复（" + strings.Join(parts, "；") + "；可重试）"}
}

// kvReply 回答服务端的 blob 索取。
func kvReply(data []byte, blobs map[string][]byte, send func([]byte)) {
	kv := fields(data)
	id := pbNum(kv, 1)
	for _, k := range kv {
		switch k.num {
		case 2:
			want := hex.EncodeToString(nil)
			if f := findField(fields(k.data), 1); f != nil {
				want = hex.EncodeToString(f.data)
			}
			res := newPB().bytes(2, newPB().str(1, "blob not found"))
			if b, ok := blobs[want]; ok {
				res = newPB().bytes(1, b)
			}
			send(newPB().bytes(3, newPB().varint(1, id).bytes(2, res)).done())
		case 3:
			send(newPB().bytes(3, newPB().varint(1, id).bytes(3, []byte{})).done())
		}
	}
}

// execMessage 处理服务端的执行请求：调用方的工具调用交回调用方，
// 工具列表与环境信息当场回答，其余（shell、读文件、编辑）一律拒绝。
func execMessage(data []byte, tools []toolSpec, send func([]byte), closeExec func(uint64), seen *seenReport) *runCall {
	es := fields(data)
	id := pbNum(es, 1)
	execID := pbStr(es, 15)
	answer := func(num int, res *pb) {
		send(newPB().bytes(2, newPB().varint(1, id).str(15, execID).bytes(num, res)).done())
		closeExec(id)
	}
	unavailable := func() *runCall {
		kind := 0
		for _, e := range es {
			if e.num != 1 && e.num != 15 && e.num != 39 {
				kind = e.num
				break
			}
		}
		seen.count(seen.refused, kind)
		send(newPB().bytes(5, newPB().bytes(2, newPB().varint(1, id).str(2, "not available"))).done())
		closeExec(id)
		return nil
	}
	for _, e := range es {
		switch e.num {
		case 11: // mcp_args：调用方的工具调用
			a := fields(e.data)
			args := map[string]any{}
			for _, kv := range a {
				if kv.num != 2 {
					continue
				}
				ef := fields(kv.data)
				if v := findField(ef, 2); v != nil {
					args[pbStr(ef, 1)] = pbAny(v.data)
				} else {
					args[pbStr(ef, 1)] = nil
				}
			}
			name := pbStr(a, 5)
			if name == "" {
				name = bareName(pbStr(a, 1))
			}
			cid := strings.ReplaceAll(pbStr(a, 3), "\n", "__")
			if cid == "" {
				cid = "call_" + randomID(12)
			}
			encoded, _ := json.Marshal(args)
			return &runCall{id: cid, name: name, arguments: string(encoded)}
		case 36: // mcp_state_exec_args：询问有哪些工具
			srv := newPB().str(1, toolNamespace).str(2, toolNamespace).str(7, "connected")
			for _, t := range tools {
				srv.bytes(5, toolDef(t))
			}
			answer(36, newPB().bytes(1, newPB().bytes(1, srv)))
			return nil
		case 10: // request_context_args：询问环境
			answer(10, newPB().bytes(1, newPB().bytes(1, newPB().bytes(4, envMessage()))))
			return nil
		}
	}
	return unavailable()
}

// bareName 去掉工具名上的命名空间前缀。
func bareName(s string) string {
	for _, ns := range toolNamespaces {
		if rest, ok := strings.CutPrefix(s, ns+"-"); ok {
			return rest
		}
	}
	return s
}

// ---- 一次完整的 Run ----

// runResult 是一次 Run 的产出。
type runResult struct {
	events <-chan runEvent
	h1     bool
	close  func()
}

// runOnce 发起一次 Run 并返回事件流。打开阶段的错误直接返回。
func runOnce(ctx context.Context, c *apiClient, es *endpoints, base string, forceH1 bool, built builtRun, tools []toolSpec, estimate int) (runResult, error) {
	tr, err := openRun(ctx, c, es, base, forceH1)
	if err != nil {
		return runResult{}, err
	}
	var closed sync.Once
	closeAll := func() { closed.Do(tr.close) }
	go func() {
		<-ctx.Done()
		closeAll()
	}()
	if st := tr.status(); st < 200 || st > 299 {
		data, _ := tr.body()
		closeAll()
		return runResult{}, failure(st, string(data))
	}
	// 心跳：告诉服务端客户端还在。
	beat := time.NewTicker(heartbeatEvery)
	go func() {
		defer beat.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-beat.C:
				_ = tr.write(newPB().bytes(7, []byte{}).done())
			}
		}
	}()
	if err := tr.write(built.first); err != nil {
		closeAll()
		return runResult{}, err
	}
	return runResult{events: decode(ctx, tr, built.blobs, tools, estimate), h1: tr.h1(), close: closeAll}, nil
}
