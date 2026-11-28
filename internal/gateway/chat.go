package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"web2api/internal/engine"
	"web2api/internal/ir"
	"web2api/internal/model"
	"web2api/internal/provider"
	"web2api/internal/redact"
	"web2api/internal/store"
	"web2api/internal/wire/chat"
)

// handleChat 处理 /v1/chat/completions。
//
// 仅做协议无关的中枢职责：读 body → wire.chat 解码 → 模型白名单 → manager
// → wire.chat 编码 → 写 body。具体的请求解析与 SSE chunk 结构都下沉到了
// wire/chat，本函数不再持有任何协议形状。
func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "读取请求体失败", "invalid_request_error", nil)
		return
	}
	req, err := chat.Decode(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, redact.Error(err), "invalid_request_error", nil)
		return
	}
	// 统一 IR 入口：与 /v1/responses 走同一套规范化不变量（非 function
	// 工具丢弃、空 assistant content、tool name 回填）。
	req = ir.NormalizeChat(req, s.logger.Printf)
	if !s.modelAllowed(w, r, req.Model) {
		return
	}
	// 账号跟踪必须在进入 manager 前挂到调用方 ctx 上：manager 会基于它派生
	// 选路的 ctx，引擎把实际接单账号写回同一份跟踪状态，落库时才能读到。
	ctx := engine.WithAccountTracking(provider.WithAttemptTrace(provider.WithSessionHint(r.Context(), sessionHintFrom(r))))
	start := time.Now()
	// 路由结果先记一行：上游挂住时，日志里要能看到「这个模型判给了哪个引擎」，
	// 否则只有一条访问日志，看不出卡在哪一步。
	s.logger.Printf("[request] 路由 model=%q engine=%q client=%q ip=%s",
		req.Model, s.mgr.EngineForModel(req.Model), clientName(r), requestIP(r))

	// 流式 SSE
	if req.Stream {
		s.handleChatStream(w, r, req, start)
		return
	}

	// 非流式
	res, err := s.mgr.Chat(ctx, req)
	if err != nil {
		status := upstreamErrorStatus(err)
		s.logRequestFailure(ctx, r, req.Model, "/v1/chat/completions", false, res, status, err)
		s.recordChat(ctx, r, req, res, false, err, start, "/v1/chat/completions", status, 0)
		message := redact.Error(err)
		switch {
		case provider.IsModelDisabled(err):
			writeError(w, status, message, "invalid_request_error", "model_unavailable")
		case provider.IsModelNotFound(err):
			writeError(w, status, message, "invalid_request_error", "model_not_found")
		case provider.IsUnsupportedEndpoint(err):
			writeError(w, status, message, "invalid_request_error", "unsupported_endpoint")
		case provider.IsToolsNotSupported(err):
			writeError(w, status, message, "invalid_request_error", "tools_not_supported")
		default:
			writeError(w, status, message, "api_error", nil)
		}
		return
	}
	rec := s.recordChat(ctx, r, req, res, false, nil, start, "/v1/chat/completions", http.StatusOK, 0)
	usage := resolveUsage(req, res).Normalize()
	resp := chat.NonStreamResponse(req, res, usage)
	w.Header().Set("X-Web2api-Usage-Source", usageSource(rec.Estimated))
	w.Header().Set("X-Web2api-Multiplier", strconv.FormatFloat(rec.Multiplier, 'f', -1, 64))
	w.Header().Set("X-Web2api-Cost-Micros", strconv.FormatInt(rec.CostMicros, 10))
	if rec.UserID > 0 && rec.CostMicros > 0 {
		w.Header().Set("X-Web2api-Balance-Micros", strconv.FormatInt(rec.BalanceAfter, 10))
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleChatStream 以 chat.completion.chunk 事件流返回结果。
// sessionHintFrom 读取客户端显式会话标识，供会话粘性保持同一账号。
// 没有这些请求头时，会话键会退回「system + 首条 user 消息」的哈希。
func sessionHintFrom(r *http.Request) string {
	for _, name := range []string{"X-Session-Id", "X-Conversation-Id", "X-Thread-Id", "Session-Id"} {
		if v := strings.TrimSpace(r.Header.Get(name)); v != "" {
			return v
		}
	}
	return ""
}

func (s *Server) handleChatStream(w http.ResponseWriter, r *http.Request, req model.ChatRequest, start time.Time) {
	sse := newSSEStream(w)
	if err := sse.Start(); err != nil {
		s.logger.Printf("[chat] 初始化流失败: %v", err)
		return
	}
	defer sse.Close()

	ctx := engine.WithAccountTracking(provider.WithAttemptTrace(provider.WithSessionHint(r.Context(), sessionHintFrom(r))))
	enc := chat.NewStreamEncoder(req, sse)
	sink := newTimedSink(enc.Sink(), start)
	res, runErr := s.mgr.ChatStream(ctx, req, sink)
	// 流式响应头已经发出，错误也以 200 + 流内错误提示交付。
	if runErr != nil {
		s.logRequestFailure(ctx, r, req.Model, "/v1/chat/completions", true, res, http.StatusOK, runErr)
		s.recordChat(ctx, r, req, res, true, runErr, start, "/v1/chat/completions", http.StatusOK, sink.TTFT())
		stop := "stop"
		_ = enc.WriteRaw(model.Delta{Content: "[Error] " + redact.Error(runErr)}, &stop, nil)
		_ = sse.Write("", []byte("[DONE]"))
		return
	}
	_ = s.recordChat(ctx, r, req, res, true, nil, start, "/v1/chat/completions", http.StatusOK, sink.TTFT())
	usage := resolveUsage(req, res).Normalize()
	includeUsage := req.StreamOptions != nil && req.StreamOptions.IncludeUsage
	if err := enc.Finish(res, usage, includeUsage); err != nil {
		return
	}
	_ = sse.Write("", []byte("[DONE]"))
}

// resolveUsage 优先使用引擎返回的上游权威用量；引擎没有用量时按文本长度估算，
// 并标记 Estimated=true（管理台显示为“估算”）。
func resolveUsage(req model.ChatRequest, res *model.ChatResult) model.TokenUsage {
	if res != nil && res.Usage != nil {
		return res.Usage.Normalize()
	}
	completion := ""
	if res != nil {
		completion = res.Text
	}
	return model.TokenUsage{
		PromptTokens:     estimateTokens(messagesText(req.Messages)),
		CompletionTokens: estimateTokens(completion),
		Estimated:        true,
	}.Normalize()
}

func usageSource(estimated bool) string {
	if estimated {
		return "estimated"
	}
	return "upstream"
}

// estimateTokens 粗略估算 Token 数（中英混合 ~4 字符/Token）。
func estimateTokens(text string) int64 {
	if text == "" {
		return 0
	}
	runes := 0
	for range text {
		runes++
	}
	return int64((runes + 3) / 4)
}

// messagesText 拼接全部消息文本（估算 prompt tokens）。
func messagesText(messages []model.ChatMessage) string {
	var sb strings.Builder
	for _, m := range messages {
		sb.WriteString(m.Text())
		sb.WriteString("\n")
	}
	return sb.String()
}

// logRequestFailure 输出可排查的请求失败日志：模型、实际引擎、接单账号、
// 客户端、状态码与路由尝试轨迹，全部在一行内，便于 grep 和日志系统聚合。
func (s *Server) logRequestFailure(ctx context.Context, r *http.Request, modelName, endpoint string, stream bool, res *model.ChatResult, status int, err error) {
	engineName := ""
	if res != nil {
		engineName = res.Engine
	}
	account := ""
	if id, ok := engine.ServedAccount(ctx); ok {
		account = id
	}
	path := ""
	if attempts := provider.AttemptTrace(ctx); len(attempts) > 0 {
		parts := make([]string, 0, len(attempts))
		for _, a := range attempts {
			if a.Error == "" {
				parts = append(parts, a.Engine)
				continue
			}
			parts = append(parts, a.Engine+"(失败)")
		}
		path = strings.Join(parts, " -> ")
	}
	kind := provider.ErrorKind(err)
	streamLabel := ""
	if stream {
		streamLabel = " (stream)"
	}
	s.logger.Warnf("[request] %s%s 失败 model=%q engine=%q account=%q client=%q ip=%q status=%d kind=%s path=%q: %v",
		endpoint, streamLabel, modelName, engineName, account, clientName(r), requestIP(r), status, kind, path, err)
}

// recordChat 写入逐请求用量并按倍率扣减 Key 额度。失败请求只记录、不扣额度。
// endpoint 为调用入口（/v1/chat/completions 或 /v1/responses），用于用量归因。
// ctx 必须是实际调用引擎的那一个：引擎把「真实接单账号」写在它的 context 里。
// status 是最终返回给客户端的 HTTP 状态码；ttft 是流式首字耗时（非流式为 0）。
func (s *Server) recordChat(ctx context.Context, r *http.Request, req model.ChatRequest, res *model.ChatResult, stream bool, runErr error, start time.Time, endpoint string, status int, ttft time.Duration) store.UsageRecord {
	rec := store.UsageRecord{
		APIKey:     s.currentKey(r),
		Model:      req.Model,
		Endpoint:   endpoint,
		Stream:     stream,
		Success:    runErr == nil,
		LatencyMs:  time.Since(start).Milliseconds(),
		Client:     clientName(r),
		ClientIP:   requestIP(r),
		StatusCode: int64(status),
		TTFTMs:     ttft.Milliseconds(),
	}
	if info, ok := keyInfoFrom(r); ok {
		rec.KeyID = info.ID
	}
	if res != nil && strings.TrimSpace(res.Engine) != "" {
		rec.Engine = res.Engine
	} else if s.mgr != nil {
		rec.Engine = s.mgr.EngineForModel(req.Model)
	}
	if res != nil {
		rec.ActualModel = strings.TrimSpace(res.ActualModel)
	}
	// 引擎在 context 里回传真正接单的账号；账号名称落库成快照，
	// 之后账号被删除或改名也能还原这次请求走的是谁。
	if id, ok := engine.ServedAccount(ctx); ok {
		rec.AccountID, _ = strconv.ParseInt(id, 10, 64)
		if s.mgr != nil {
			if _, label, provider, found := s.mgr.AccountRef(id); found {
				rec.AccountLabel = label
				rec.Provider = provider
			}
		}
	}
	if runErr != nil {
		rec.Error = runErr.Error()
		rec.ErrorKind = provider.ErrorKind(runErr)
	} else {
		usage := resolveUsage(req, res)
		rec.PromptTokens, rec.CompletionTokens, rec.TotalTokens = usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens
		rec.Estimated = usage.Estimated
		rec.CachedTokens = usage.CachedTokens
	}
	// 换号/换供应商轨迹：只有发生多次尝试时才值得落库，成功单次不写。
	if attempts := provider.AttemptTrace(ctx); len(attempts) > 1 || (len(attempts) == 1 && attempts[0].Error != "") {
		if b, err := json.Marshal(attempts); err == nil {
			rec.Attempts = string(b)
		}
	}
	saved, err := s.st.RecordRequest(rec)
	if err != nil {
		s.logger.Printf("[usage] 记录用量失败 model=%q: %v", req.Model, err)
		return rec
	}
	return saved
}
