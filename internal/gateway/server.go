// Package gateway 提供 OpenAI 兼容 HTTP 网关 + 管理台：
//
//	POST /v1/chat/completions  — 对话（支持流式 SSE，按模型名路由到声明它的引擎，记录用量）
//	GET  /v1/models            — 聚合模型列表
//	GET  /health               — 健康检查（免鉴权）
//	GET  /v1/accounts          — 引擎与账号状态
//	/admin                     — Web 管理台（号池/Key/用户/兑换码/用量）
//	/console, /login, /register — 用户控制台与登录注册（同一个单页应用）
//	/api/*                     — 用户与登录 REST API
//	/admin/api/*               — 管理 REST API（JWT + Redis 会话）
//	GET  /v1/docs              — 对外 API OpenAPI 3.1 文档
//	POST /v1/images/generations — OpenAI 兼容图片生成（原生透传或内部生成）
//	/v1/images|videos|audio|files/* — 多模态透传（仅 upstream 模式的 AI Studio）
package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"web2api/internal/admin"
	"web2api/internal/geminiapi"
	"web2api/internal/limiter"
	"web2api/internal/logging"
	"web2api/internal/model"
	"web2api/internal/provider"
	"web2api/internal/redact"
	"web2api/internal/store"
	"web2api/internal/upgrade"
	"web2api/internal/webui"
)

// Server HTTP 网关。
type Server struct {
	mgr     *provider.Manager
	st      *store.Store
	apiKeys []string // 种子 Key（启动时导入库；空 = 无鉴权模式）
	limiter *limiter.Limiter
	httpSrv *http.Server
	startAt time.Time
	logger  *logging.Logger
	updater *upgrade.Manager
	gemini  *geminiapi.Backend
	rpm     *rpmLimiter
	devUI   http.Handler // 非 nil 时前端走 webfront dev server（仅 -tags dev 构建）
}

// NewServer 创建网关服务。
func NewServer(mgr *provider.Manager, st *store.Store, seedKeys []string, rate, capacity float64, logger *logging.Logger) (*Server, error) {
	if logger == nil {
		logger = logging.Default()
	}
	// 种子 Key 导入（config 里的 api_keys 持久化为可管理 Key）
	for _, key := range seedKeys {
		if key != "" && key != "*" {
			_ = st.ImportKey(key, "config")
		}
	}
	gemini, err := geminiapi.New(mgr.GeminiAPIConfig(), st)
	if err != nil {
		return nil, err
	}
	return &Server{
		mgr:     mgr,
		st:      st,
		apiKeys: seedKeys,
		limiter: limiter.New(rate, capacity),
		logger:  logger,
		startAt: time.Now(),
		gemini:  gemini,
		rpm:     newRPMLimiter(),
	}, nil
}

// SetUpdater attaches deployment upgrade support before starting the server.
func (s *Server) SetUpdater(updater *upgrade.Manager) { s.updater = updater }

// Handler 返回 http.Handler。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /v1/docs", s.handlePublicDocs)
	mux.HandleFunc("GET /v1/gemini-docs", s.handleGeminiDocs)
	for _, path := range geminiapi.Mounts() {
		mux.HandleFunc(path, s.withGeminiAuth(s.withUserMeteringGuard(s.withModelGuard(s.gemini.ServeHTTP))))
	}
	// 本机登录导出工具：脚本本身不含凭据，运行时仍需管理员 JWT。
	mux.HandleFunc("GET /tools/export-storage.sh", s.handleExportToolScript)
	mux.HandleFunc("GET /tools/export-storage.js", s.handleExportToolScript)
	mux.HandleFunc("GET /v1/models", s.withAuth(s.handleModels))
	// Codex 模型目录（model_catalog_url 拉取，Bearer 或 ?key= 鉴权）
	mux.HandleFunc("GET /v1/codex/catalog", s.handleCodexCatalog)
	mux.HandleFunc("GET /v1/usage", s.handleKeyUsage)
	mux.HandleFunc("POST /v1/chat/completions", s.withAuth(s.handleChat))
	// OpenAI Responses 协议兼容端点：供 Codex 等只讲 Responses 的客户端直连，
	// 避免再经本地路由做协议转换。
	mux.HandleFunc("POST /v1/responses", s.withAuth(s.handleResponses))
	// Veo 视频长任务：创建、轮询和下载结果。
	mux.HandleFunc("POST /v1/videos", s.withAuth(s.handleCreateVideo))
	mux.HandleFunc("GET /v1/videos/{id}/content", s.withAuth(s.handleVideoContent))
	mux.HandleFunc("GET /v1/videos/{id}", s.withAuth(s.handleGetVideo))

	// 多模态透传
	for _, sub := range []string{"images", "videos", "audio", "music", "files", "embeddings"} {
		mux.HandleFunc("/v1/"+sub+"/", s.withAuth(s.withUserMeteringGuard(s.withModelGuard(s.handlePassthrough))))
		mux.HandleFunc("/v1/"+sub, s.withAuth(s.withUserMeteringGuard(s.withModelGuard(s.handlePassthrough))))
	}

	mux.HandleFunc("GET /v1/accounts", s.withAuth(s.handleAccounts))

	// 管理台与 REST
	adminAPI := admin.New(s.mgr, s.st, s.logger, s.updater)
	adminAPI.Mount(mux)
	mux.Handle("GET /admin/assets/", webui.Assets())
	// 开发态（wf dev）：前端模块与 HMR 由 webfront 的 dev server 提供。
	// 生产构建里 newDevUI 返回 nil，这段整体不生效。
	if s.devUI = newDevUI(); s.devUI != nil {
		for _, p := range []string{"/src/", "/@deps/", "/@fs/"} {
			mux.Handle(p, s.devUI)
		}
		for _, p := range []string{"/__wf_hmr", "/__wf_ping", "/__wf_error"} {
			mux.HandleFunc(p, s.devUI.ServeHTTP)
		}
	}
	// 单页应用：管理台、用户控制台、登录与注册共用同一个入口页面。
	for _, p := range []string{"/admin", "/admin/", "/console", "/console/", "/login", "/register"} {
		mux.HandleFunc("GET "+p, s.serveIndex)
	}
	// 未知的 API 路径返回 JSON 404，而不是落到单页应用的 HTML 上。
	// （按方法逐个注册，避免与 "GET /admin/" 冲突。）
	for _, m := range []string{"GET", "POST", "PUT", "PATCH", "DELETE"} {
		mux.HandleFunc(m+" /admin/api/", apiNotFound)
	}
	mux.HandleFunc("/api/", apiNotFound)

	mux.HandleFunc("/", s.handleRoot)

	return s.withLogging(mux)
}

// Start 启动 HTTP 服务（阻塞）。
func (s *Server) Start(listen string) error {
	s.httpSrv = &http.Server{
		Addr:              listen,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 30 * time.Second,
	}
	s.logger.Printf("[gateway] OpenAI 兼容网关监听 %s", listen)
	s.logger.Printf("[gateway] 管理台: http://localhost:%s/admin", portOf(listen))
	return s.httpSrv.ListenAndServe()
}

// Shutdown 优雅关闭。
func (s *Server) Shutdown(ctx context.Context) error {
	defer s.gemini.Close()
	if s.httpSrv != nil {
		return s.httpSrv.Shutdown(ctx)
	}
	return nil
}

func portOf(listen string) string {
	if idx := strings.LastIndex(listen, ":"); idx >= 0 {
		return listen[idx+1:]
	}
	return listen
}

// withLogging 访问日志中间件。
//
// 请求进来时先记一行「开始」，处理完再记一行「完成」。只记完成行的话，
// 上游挂住的那段时间里日志是完全空的——下游看到的就是「没反应、日志也没有」。
// 开始行让挂起的请求在日志里可见，也带上了客户端与来源 IP。
func (s *Server) withLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		quiet := strings.HasPrefix(r.URL.Path, "/admin")
		if !quiet {
			s.logger.Printf("[http] 开始 %s %s client=%q ip=%s", r.Method, r.URL.Path, clientName(r), requestIP(r))
		}
		next.ServeHTTP(sw, r)
		// 管理台静态资源不打日志
		if !quiet {
			s.logger.Printf("[http] %s %s %d %s ip=%s", r.Method, r.URL.Path, sw.status, time.Since(start).Round(time.Millisecond), requestIP(r))
		}
	})
}

type statusWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *statusWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.status = code
	w.wroteHeader = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

// Unwrap/Flush 让 http.ResponseController 穿透访问日志包装器，保证 SSE
// 分片能及时发送到客户端，而不是等整个响应结束后才一次性写出。
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Hijack 让 WebSocket 升级（如 webfront dev 的 /__wf_hmr）能拿到原始连接。
// gorilla/websocket 只认 http.Hijacker，不会走 Unwrap。
func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("底层 ResponseWriter 不支持 Hijack")
	}
	return h.Hijack()
}

func (w *statusWriter) Flush() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// authDisabled 无鉴权模式（库中无 Key 且配置未提供）。
func (s *Server) authDisabled() bool {
	if len(s.apiKeys) > 0 {
		return false
	}
	keys, err := s.st.ListKeys()
	if err != nil {
		return false
	}
	return len(keys) == 0
}

// bearerKey 提取 Authorization Bearer。
func bearerKey(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	}
	return ""
}

// withAuth 鉴权中间件：动态查 Key 库 + 限流。
func (s *Server) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.authDisabled() {
			s.logger.Printf("[auth] 警告：当前无任何 API Key，网关处于无鉴权模式")
			next(w, r)
			return
		}
		key := bearerKey(r)
		if key == "" {
			writeError(w, http.StatusUnauthorized, "Invalid API key", "authentication_error", nil)
			return
		}
		info, found, err := s.st.LookupKey(key)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "校验 Key 失败: "+err.Error(), "api_error", nil)
			return
		}
		if !found || !info.Enabled {
			writeError(w, http.StatusUnauthorized, "Invalid API key", "authentication_error", nil)
			return
		}
		now := time.Now()
		if info.Expired(now.Unix()) {
			writeKeyExpired(w, info.ExpiresAt)
			return
		}
		if info.Exhausted() {
			writeQuotaExceeded(w, info)
			return
		}
		if info.UserID > 0 && !info.UserEnabled {
			writeError(w, http.StatusForbidden, "The account that owns this API key is disabled (Key 所属账号已停用).",
				"permission_error", "account_disabled")
			return
		}
		if info.BalanceExhausted() {
			writeInsufficientBalance(w, info)
			return
		}
		if ok, retryAfter := s.rpm.Allow(info.ID, info.RPMLimit, now); !ok {
			writeRPMExceeded(w, info.RPMLimit, retryAfter)
			return
		}
		if !s.limiter.Allow(key) {
			writeError(w, http.StatusTooManyRequests, "Rate limit exceeded, please retry later", "rate_limit_error", nil)
			return
		}
		next(w, withKeyInfo(r, info))
	}
}

// currentKey 当前请求的调用方 Key（无鉴权模式记 anonymous）。
func (s *Server) currentKey(r *http.Request) string {
	if s.authDisabled() {
		return "anonymous"
	}
	if key := bearerKey(r); key != "" {
		return key
	}
	return "anonymous"
}

// writeQuotaExceeded Key 的金额额度用尽：HTTP 429 + OpenAI 兼容 insufficient_quota。
// limit / used 都是微元（1 元 = 1000000 微元）。
func writeQuotaExceeded(w http.ResponseWriter, info store.KeyAuth) {
	w.Header().Set("X-Web2api-Cost-Limit-Micros", strconv.FormatInt(info.CostLimit, 10))
	w.Header().Set("X-Web2api-Cost-Used-Micros", strconv.FormatInt(info.CostUsed, 10))
	writeError(w, http.StatusTooManyRequests, fmt.Sprintf(
		"API key spending limit exhausted (Key 金额额度已用尽): used %d of %d micros. "+
			"Ask the administrator to raise cost_limit or reset usage for this key.",
		info.CostUsed, info.CostLimit), "insufficient_quota", "cost_limit_exceeded")
}

// writeInsufficientBalance Key 所属用户余额不足：HTTP 402 + OpenAI 兼容错误体。
func writeInsufficientBalance(w http.ResponseWriter, info store.KeyAuth) {
	w.Header().Set("X-Web2api-Balance-Micros", strconv.FormatInt(info.Balance, 10))
	writeError(w, http.StatusPaymentRequired, fmt.Sprintf(
		"Insufficient balance (余额不足): your account balance is %d micros (1 yuan = 1000000 micros). "+
			"Redeem a code in the console or ask the administrator to top up.", info.Balance),
		"insufficient_quota", "insufficient_balance")
}

func writeError(w http.ResponseWriter, status int, msg, errType string, code any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(model.ErrorResponse{
		Error: model.ErrorDetail{Message: redact.Text(msg), Type: errType, Code: code},
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// serveIndex 输出单页应用入口：开发态交给 webfront dev server（模块转译 + HMR），
// 生产态发内嵌的 dist/index.html。
func (s *Server) serveIndex(w http.ResponseWriter, r *http.Request) {
	if s.devUI != nil {
		s.devUI.ServeHTTP(w, r)
		return
	}
	var siteName, siteLogo string
	if s.st != nil {
		if settings, err := s.st.GetPlatformSettings(); err == nil {
			siteName, siteLogo = settings.SiteName, settings.SiteLogo
		}
	}
	webui.ServeIndexWithBrand(w, r, siteName, siteLogo)
}

func apiNotFound(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusNotFound, map[string]any{"error": "接口不存在: " + r.Method + " " + r.URL.Path})
}

// handleRoot 根路径：浏览器访问 / 时进入单页应用（按登录状态跳到控制台或登录页），
// 其他客户端（curl、健康探测等）仍得到原来的 JSON 服务说明。
func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/" && r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/html") {
		s.serveIndex(w, r)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"service": "web2api",
		"status":  "running",
		"endpoints": []string{
			"GET  /health",
			"GET  /v1/docs",
			"GET  /tools/export-storage.sh",
			"POST /v1/chat/completions",
			"POST /v1/videos",
			"GET  /v1/videos/{id}",
			"GET  /v1/videos/{id}/content",
			"GET  /v1/models",
			"GET  /v1/codex/catalog (Codex model_catalog_url)",
			"POST /v1/responses (OpenAI Responses 兼容)",
			"POST /v1/images/generations (OpenAI 图片生成兼容：原生透传或内部生成)",
			"GET  /v1/accounts",
			"GET  /admin        (管理台)",
			"GET  /console      (用户控制台)",
			"GET  /admin/api/docs (管理 API OpenAPI 文档)",
			"多模态透传: /v1/images|videos|audio|music|files|embeddings/*（按模型路由）",
		},
	})
}
