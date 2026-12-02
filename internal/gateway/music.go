package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"web2api/internal/engine"
	"web2api/internal/model"
	"web2api/internal/provider"
	"web2api/internal/redact"
	"web2api/internal/store"
)

// isMusicGenerationEndpoint 判断是否为音乐生成专用端点。
func isMusicGenerationEndpoint(method, path string) bool {
	if method != http.MethodPost {
		return false
	}
	p := strings.TrimRight(strings.TrimSpace(path), "/")
	return p == "/v1/music/generations" || p == "/v1/audio/generations"
}

// rawMusicChatRequest 是音乐请求里「像对话」的那部分字段。
//
// 统一规范（engine.MusicRequest）只描述要生成什么；Chat 兜底路径还要用
// 原始 messages / input（系统提示、参考图），所以单独留一份原始结构。
type rawMusicChatRequest struct {
	Model          string              `json:"model"`
	Prompt         string              `json:"prompt"`
	Input          any                 `json:"input"`
	Messages       []model.ChatMessage `json:"messages"`
	ResponseFormat any                 `json:"response_format"`
}

// handleMusicGeneration 统一处理 POST /v1/music/generations 与 /v1/audio/generations。
//
// 所有音乐入口共用一套请求字段与响应结构（internal/engine/music.go），
// 以 Flow Music（Lyria）的规范为基准：
//
//  1. 入参一律用 engine.ParseMusicRequest 解析（prompt 别名、时长、BPM、种子…）；
//  2. 生成交给实现了 engine.MusicEngine 的引擎，产出统一的 engine.MusicResult；
//  3. 响应由网关统一渲染成 engine.MusicResponse。
//
// 取用的顺序：
//
//	0) 引擎自己写完整响应的原生路径（engine.MusicGenerationEngine，目前只有 Flow Music）；
//	1) 类型化的统一生成路径（engine.MusicEngine：AI Studio 原生 / upstream / custom）；
//	2) 原始透传（第三方上游自己实现了 /v1/music/generations）；
//	3) Chat 兜底（音乐模型在对话协议里以媒体事件返回音频）。
//
// 类型化路径排在原生路径之前：两者渲染出的响应结构完全一致，
// 但类型化路径能对所有供应商用同一套选路与错误语义。
func (s *Server) handleMusicGeneration(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if r.Body == nil {
		writeError(w, http.StatusBadRequest, "读取请求体失败", "invalid_request_error", nil)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "读取请求体失败", "invalid_request_error", nil)
		return
	}
	// 唯一的入参解析点：所有音乐入口对同一份请求体的判断完全一致。
	req, err := engine.ParseMusicRequest(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, redact.Error(err), "invalid_request_error", nil)
		return
	}
	rawModel := strings.TrimSpace(req.Model)
	modelID := strings.TrimPrefix(rawModel, "models/")
	if modelID == "" {
		writeError(w, http.StatusBadRequest,
			"Missing required parameter: 'model'. Please provide the model id in the request body (请在请求体的 JSON 中提供 model 字段，如 {\"model\":\"lyria-3.5\",\"prompt\":\"...\"}).",
			"invalid_request_error", nil)
		return
	}
	// 原始请求体：Chat 兜底路径要用其中的 messages / input（参考图等）。
	var raw rawMusicChatRequest
	_ = json.Unmarshal(body, &raw)

	// 0) 引擎自己写完整响应的原生路径（如 flowmusic）：一次返回多首、
	//    支持 bpm/seed/时长等参数，失败不再回退到 Chat（避免重复生成、重复扣积分）。
	if s.serveNativeMusic(w, r, raw, rawModel, modelID, path, body) {
		return
	}

	// 1) 类型化的统一生成路径：所有实现了 engine.MusicEngine 的引擎
	//    （AI Studio 原生 / AI Studio upstream / custom 第三方 Key）。
	start := time.Now()
	ctx := engine.WithAccountTracking(provider.WithAttemptTrace(r.Context()))
	result, genErr := s.mgr.GenerateMusic(ctx, req)
	switch {
	case genErr == nil:
		// 成功：按统一规范渲染响应。
	case provider.IsModelNotFound(genErr), provider.IsUnsupportedEndpoint(genErr):
		// 没有供应商能按音乐规范接这个模型：继续往下走透传与 Chat 兜底。
	default:
		// 上游真的失败了（参数错误、下游报错）：不兜底，
		// 避免一次请求生成多份、重复扣积分。
		s.writeMusicError(w, r, ctx, rawModel, path, start, genErr)
		return
	}
	if result != nil {
		s.finishMusic(w, r, ctx, req, result, rawModel, path, start)
		return
	}

	// 2) 原始透传：第三方上游若自己实现了 /v1/music/generations 则原样返回。
	if s.serveMusicPassthrough(w, r, rawModel, modelID, path, body) {
		return
	}

	// 3) Chat 兜底：音乐模型在对话协议里以媒体事件返回音频时走这条路径。
	s.serveMusicChat(w, r, raw, req, rawModel, path)
}

// finishMusic 按统一规范渲染一次音乐生成的结果（含二进制响应与用量记录）。
func (s *Server) finishMusic(w http.ResponseWriter, r *http.Request, ctx context.Context, req engine.MusicRequest, result *engine.MusicResult, rawModel, path string, start time.Time) {
	rec := s.recordMusic(ctx, r, rawModel, req, result, path, start, http.StatusOK)
	usage := resolveMusicUsage(req, result).Normalize()
	w.Header().Set("X-Web2api-Usage-Source", usageSource(rec.Estimated))
	w.Header().Set("X-Web2api-Multiplier", strconv.FormatFloat(rec.Multiplier, 'f', -1, 64))
	w.Header().Set("X-Web2api-Cost-Micros", strconv.FormatInt(rec.CostMicros, 10))
	if rec.UserID > 0 && rec.CostMicros > 0 {
		w.Header().Set("X-Web2api-Balance-Micros", strconv.FormatInt(rec.BalanceAfter, 10))
	}

	// 二进制响应：response_format 要求直接给音频字节时交给引擎下载。
	if engine.WantsBinaryAudio(req.ResponseFormat) {
		if s.serveMusicBinary(w, ctx, req, result) {
			return
		}
	}

	writeJSON(w, http.StatusOK, s.musicResponse(req, result, usage))
}

// serveMusicPassthrough 尝试把请求原样透传给实现了该端点的上游。
func (s *Server) serveMusicPassthrough(w http.ResponseWriter, r *http.Request, rawModel, modelID, path string, body []byte) bool {
	contentType := r.Header.Get("Content-Type")
	buf := newBufferedPassthroughWriter()
	handled, passErr := s.mgr.ServeModelPassthrough(r.Context(), modelID, r.Method, path, bytes.NewReader(body), contentType, buf)
	if !handled {
		if eng := s.mgr.PassthroughEngine(); eng != nil {
			handled = true
			passErr = eng.ServePassthrough(r.Context(), r.Method, path, bytes.NewReader(body), contentType, buf)
		}
	}
	if handled && passErr == nil && buf.status >= 200 && buf.status < 300 && buf.body.Len() > 0 {
		buf.flushTo(w)
		return true
	}
	return false
}

// serveMusicChat 把音乐请求转成一次对话调用，从回应里提取音频与歌词，
// 再按统一规范渲染成音乐响应。覆盖对话协议里以媒体事件返回音频的引擎。
func (s *Server) serveMusicChat(w http.ResponseWriter, r *http.Request, raw rawMusicChatRequest, req engine.MusicRequest, rawModel, path string) {
	chatReq, ok := buildMusicChatRequest(raw)
	if !ok {
		writeError(w, http.StatusBadRequest,
			"Missing required parameter: 'prompt' (请在请求体中提供 prompt、input 或 messages).",
			"invalid_request_error", nil)
		return
	}
	chatReq.Model = rawModel
	start := time.Now()
	ctx := engine.WithAccountTracking(provider.WithAttemptTrace(r.Context()))
	res, chatErr := s.mgr.Chat(ctx, chatReq)
	if chatErr != nil {
		status := upstreamErrorStatus(chatErr)
		s.logRequestFailure(ctx, r, rawModel, path, false, res, status, chatErr)
		s.recordChat(ctx, r, chatReq, res, false, chatErr, start, path, status, 0)
		message := redact.Error(chatErr)
		switch {
		case provider.IsModelDisabled(chatErr):
			writeError(w, http.StatusNotFound, message, "invalid_request_error", "model_unavailable")
		case provider.IsModelNotFound(chatErr):
			writeError(w, http.StatusNotFound, message, "invalid_request_error", "model_not_found")
		case provider.IsUnsupportedEndpoint(chatErr):
			writeError(w, http.StatusBadRequest, message, "invalid_request_error", "unsupported_endpoint")
		default:
			writeError(w, http.StatusBadGateway, message, "api_error", nil)
		}
		return
	}

	rec := s.recordChat(ctx, r, chatReq, res, false, nil, start, path, http.StatusOK, 0)
	usage := resolveUsage(chatReq, res).Normalize()
	w.Header().Set("X-Web2api-Usage-Source", usageSource(rec.Estimated))
	w.Header().Set("X-Web2api-Multiplier", strconv.FormatFloat(rec.Multiplier, 'f', -1, 64))
	w.Header().Set("X-Web2api-Cost-Micros", strconv.FormatInt(rec.CostMicros, 10))
	if rec.UserID > 0 && rec.CostMicros > 0 {
		w.Header().Set("X-Web2api-Balance-Micros", strconv.FormatInt(rec.BalanceAfter, 10))
	}

	clips := extractMusicItemsFromText(res.Text)
	// 二进制响应：调用方要字节时直接给音频。
	if wantsBinaryAudio(raw.ResponseFormat, r.Header.Get("Accept")) {
		for _, item := range clips {
			if item.B64JSON == "" {
				continue
			}
			rawAudio, decErr := base64.StdEncoding.DecodeString(item.B64JSON)
			if decErr != nil || len(rawAudio) == 0 {
				continue
			}
			mime := strings.TrimSpace(item.MIMEType)
			if mime == "" {
				mime = "audio/mpeg"
			}
			w.Header().Set("Content-Type", mime)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(rawAudio)
			return
		}
	}

	// 统一规范：响应里的 model 与请求一致，元信息按请求回填。
	meta := engine.MusicMeta{
		SelectedModel:   rawModel,
		SoundPrompt:     req.SoundPrompt(),
		LyricsText:      req.LyricsText(),
		Instrumental:    req.Instrumental,
		DurationSeconds: req.DurationSeconds,
		AutoDuration:    req.DurationSeconds <= 0,
		BPM:             req.BPM,
		Seed:            req.Seed,
		Ghostwriter:     req.Ghostwriter,
	}
	writeJSON(w, http.StatusOK, engine.MusicResponse{
		Created:  time.Now().Unix(),
		Model:    rawModel,
		Data:     clips,
		Warnings: req.Warnings,
		Usage:    usage,
		Music:    meta,
	})
}

// musicResponse 按统一规范渲染音乐响应。
func (s *Server) musicResponse(req engine.MusicRequest, result *engine.MusicResult, usage model.TokenUsage) engine.MusicResponse {
	meta := result.Meta
	meta.DurationSeconds = req.DurationSeconds
	meta.AutoDuration = req.DurationSeconds <= 0
	meta.BPM = req.BPM
	meta.Seed = req.Seed
	meta.Ghostwriter = req.Ghostwriter
	meta.Instrumental = req.Instrumental
	if meta.SelectedModel == "" {
		meta.SelectedModel = result.ActualModel
	}
	if meta.SoundPrompt == "" {
		meta.SoundPrompt = req.SoundPrompt()
	}
	if meta.LyricsText == "" {
		meta.LyricsText = req.LyricsText()
	}
	clips := engine.NormalizeMusicClips(result.Clips)
	return engine.MusicResponse{
		Created:  time.Now().Unix(),
		Model:    req.Model,
		Data:     clips,
		Warnings: result.Warnings,
		Usage:    usage,
		Music:    meta,
	}
}

// resolveMusicUsage 优先用上游返回的权威用量，没有时按统一规范的参数估算。
func resolveMusicUsage(req engine.MusicRequest, result *engine.MusicResult) model.TokenUsage {
	if result != nil && result.Usage != nil {
		return result.Usage.Normalize()
	}
	return model.TokenUsage{
		PromptTokens:     estimateTokens(req.SoundPrompt()),
		CompletionTokens: 0,
		Estimated:        true,
	}.Normalize()
}

// serveMusicBinary 让引擎把音频字节取回来直接写给调用方。
//
// 引擎取不到时退回片段里的内联音频（AI Studio 原生只有 inline data）。
func (s *Server) serveMusicBinary(w http.ResponseWriter, ctx context.Context, req engine.MusicRequest, result *engine.MusicResult) bool {
	if fetcher, ok := s.mgr.MusicAudioFetcher(req.Model); ok {
		audio, err := fetcher.FetchMusicAudio(ctx, req, result, -1)
		if err == nil && len(audio.Data) > 0 {
			mime := audio.MIME
			if mime == "" {
				mime = "audio/mpeg"
			}
			w.Header().Set("Content-Type", mime)
			if audio.ClipCount > 0 {
				w.Header().Set("X-Web2api-Music-Clip-Count", strconv.Itoa(audio.ClipCount))
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(audio.Data)
			return true
		}
	}
	for _, c := range result.Clips {
		b64 := strings.TrimSpace(c.B64JSON)
		if b64 == "" {
			continue
		}
		rawAudio, err := base64.StdEncoding.DecodeString(b64)
		if err != nil || len(rawAudio) == 0 {
			continue
		}
		mime := strings.TrimSpace(c.MIMEType)
		if mime == "" {
			mime = "audio/mpeg"
		}
		w.Header().Set("Content-Type", mime)
		w.Header().Set("X-Web2api-Music-Clip-Count", strconv.Itoa(len(result.Clips)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(rawAudio)
		return true
	}
	return false
}

// writeMusicError 把音乐生成失败写成统一的错误响应。
func (s *Server) writeMusicError(w http.ResponseWriter, r *http.Request, ctx context.Context, rawModel, path string, start time.Time, err error) {
	status := upstreamErrorStatus(err)
	errType, code := "api_error", any(nil)
	switch {
	case errors.Is(err, engine.ErrInvalidRequest):
		status, errType = http.StatusBadRequest, "invalid_request_error"
	case provider.IsModelDisabled(err):
		status, errType, code = http.StatusNotFound, "invalid_request_error", "model_unavailable"
	case provider.IsModelNotFound(err):
		status, errType, code = http.StatusNotFound, "invalid_request_error", "model_not_found"
	case provider.IsUnsupportedEndpoint(err):
		status, errType, code = http.StatusBadRequest, "invalid_request_error", "unsupported_endpoint"
	default:
		if st, ok := engine.StatusOf(err); ok {
			status = st
		}
	}
	res := &model.ChatResult{Model: rawModel}
	s.logRequestFailure(ctx, r, rawModel, path, false, res, status, err)
	s.recordChat(ctx, r, model.ChatRequest{Model: rawModel}, res, false, err, start, path, status, 0)
	writeError(w, status, redact.Error(err), errType, code)
}

// serveNativeMusic 交给实现了 engine.MusicGenerationEngine 的引擎处理；返回 false 表示
// 没有这类引擎认领该模型。用量按 Chat 路径同样的口径记录（端点、账号、成败）。
func (s *Server) serveNativeMusic(w http.ResponseWriter, r *http.Request, raw rawMusicChatRequest, rawModel, modelID, path string, body []byte) bool {
	start := time.Now()
	ctx := engine.WithAccountTracking(provider.WithAttemptTrace(r.Context()))
	buf := newBufferedPassthroughWriter()
	handled, err := s.mgr.ServeMusicGeneration(ctx, modelID, path, body, buf)
	if !handled {
		return false
	}
	chatReq, ok := buildMusicChatRequest(raw)
	if !ok {
		chatReq = model.ChatRequest{Model: rawModel}
	}
	chatReq.Model = rawModel
	if err != nil {
		status := upstreamErrorStatus(err)
		errType, code := "api_error", any(nil)
		switch {
		case errors.Is(err, engine.ErrInvalidRequest):
			status, errType = http.StatusBadRequest, "invalid_request_error"
		case provider.IsModelDisabled(err):
			errType, code = "invalid_request_error", "model_unavailable"
		case provider.IsModelNotFound(err):
			errType, code = "invalid_request_error", "model_not_found"
		default:
			if st, ok := engine.StatusOf(err); ok {
				status = st
			}
		}
		res := &model.ChatResult{Model: rawModel}
		s.logRequestFailure(ctx, r, rawModel, path, false, res, status, err)
		s.recordChat(ctx, r, chatReq, res, false, err, start, path, status, 0)
		writeError(w, status, redact.Error(err), errType, code)
		return true
	}
	engName := s.mgr.EngineForModel(modelID)
	res := &model.ChatResult{Engine: engName, Model: rawModel, Text: musicURLsFromBody(buf)}
	rec := s.recordChat(ctx, r, chatReq, res, false, nil, start, path, buf.status, 0)
	buf.header.Set("X-Web2api-Usage-Source", usageSource(rec.Estimated))
	buf.header.Set("X-Web2api-Multiplier", strconv.FormatFloat(rec.Multiplier, 'f', -1, 64))
	buf.header.Set("X-Web2api-Cost-Micros", strconv.FormatInt(rec.CostMicros, 10))
	if rec.UserID > 0 && rec.CostMicros > 0 {
		buf.header.Set("X-Web2api-Balance-Micros", strconv.FormatInt(rec.BalanceAfter, 10))
	}
	buf.flushTo(w)
	return true
}

// musicURLsFromBody 从原生音乐响应里取出音频地址，作为用量记录的「输出文本」。
// 二进制响应没有可读文本，返回空串。
func musicURLsFromBody(buf *bufferedPassthroughWriter) string {
	if !strings.Contains(buf.header.Get("Content-Type"), "json") {
		return ""
	}
	var out struct {
		Data []struct {
			URL string `json:"url"`
		} `json:"data"`
	}
	if json.Unmarshal(buf.body.Bytes(), &out) != nil {
		return ""
	}
	urls := make([]string, 0, len(out.Data))
	for _, d := range out.Data {
		if d.URL != "" {
			urls = append(urls, d.URL)
		}
	}
	return strings.Join(urls, "\n")
}

// recordMusic 把一次音乐生成记成一条用量明细。口径与 Chat 路径一致：
// 端点、实际接单账号、成败、Token 用量。
func (s *Server) recordMusic(ctx context.Context, r *http.Request, rawModel string, req engine.MusicRequest, result *engine.MusicResult, path string, start time.Time, status int) store.UsageRecord {
	chatReq := model.ChatRequest{
		Model:    rawModel,
		Messages: []model.ChatMessage{{Role: "user", Content: musicRequestText(req)}},
	}
	res := &model.ChatResult{Model: rawModel}
	if result != nil {
		res.Engine = result.Engine
		res.ActualModel = result.ActualModel
		res.Usage = result.Usage
		res.Text = musicClipText(result.Clips)
	}
	return s.recordChat(ctx, r, chatReq, res, false, nil, start, path, status, 0)
}

// musicRequestText 把统一规范的请求折成一段文本（用量估算与提示词都用它）。
func musicRequestText(req engine.MusicRequest) string {
	prompt := strings.TrimSpace(req.SoundPrompt())
	if lyrics := strings.TrimSpace(req.Lyrics); lyrics != "" {
		if prompt == "" {
			return lyrics
		}
		return prompt + "\n" + lyrics
	}
	return prompt
}

// musicClipText 把片段里的音频地址拼起来（作为用量记录的输出文本）。
func musicClipText(clips []engine.MusicClip) string {
	urls := make([]string, 0, len(clips))
	for _, c := range clips {
		u := strings.TrimSpace(c.AudioURL)
		if u == "" {
			u = strings.TrimSpace(c.URL)
		}
		if u == "" {
			continue
		}
		urls = append(urls, u)
	}
	return strings.Join(urls, "\n")
}

// buildMusicChatRequest 把请求里「像对话」的部分转成一条 Chat 请求。
func buildMusicChatRequest(req rawMusicChatRequest) (model.ChatRequest, bool) {
	if len(req.Messages) > 0 {
		return model.ChatRequest{
			Model:    req.Model,
			Messages: req.Messages,
		}, true
	}
	if p := strings.TrimSpace(req.Prompt); p != "" {
		return model.ChatRequest{
			Model:    req.Model,
			Messages: []model.ChatMessage{{Role: "user", Content: p}},
		}, true
	}
	switch in := req.Input.(type) {
	case string:
		if s := strings.TrimSpace(in); s != "" {
			return model.ChatRequest{
				Model:    req.Model,
				Messages: []model.ChatMessage{{Role: "user", Content: s}},
			}, true
		}
	case []any:
		var parts []model.ContentPart
		for _, raw := range in {
			switch v := raw.(type) {
			case string:
				if strings.TrimSpace(v) != "" {
					parts = append(parts, model.ContentPart{Type: "text", Text: v})
				}
			case map[string]any:
				typ, _ := v["type"].(string)
				switch typ {
				case "text", "input_text", "":
					if t, _ := v["text"].(string); strings.TrimSpace(t) != "" {
						parts = append(parts, model.ContentPart{Type: "text", Text: t})
					}
				case "image", "input_image":
					if data, _ := v["data"].(string); strings.TrimSpace(data) != "" {
						mime, _ := v["mime_type"].(string)
						if mime == "" {
							mime = "image/jpeg"
						}
						parts = append(parts, model.NewImagePart("data:"+mime+";base64,"+strings.TrimSpace(data)))
					} else if u, _ := v["url"].(string); strings.TrimSpace(u) != "" {
						parts = append(parts, model.NewImagePart(strings.TrimSpace(u)))
					}
				case "image_url":
					if img, ok := v["image_url"].(map[string]any); ok {
						if u, _ := img["url"].(string); strings.TrimSpace(u) != "" {
							parts = append(parts, model.NewImagePart(strings.TrimSpace(u)))
						}
					}
				}
			}
		}
		if len(parts) > 0 {
			return model.ChatRequest{
				Model:    req.Model,
				Messages: []model.ChatMessage{{Role: "user", Content: parts}},
			}, true
		}
	}
	return model.ChatRequest{}, false
}

var markdownMediaPattern = regexp.MustCompile(`!\[[^\]]*\]\(([^)]+)\)`)

// extractMusicItemsFromText 从 Chat 文本里抽出音乐片段（统一规范的结构）。
func extractMusicItemsFromText(text string) []engine.MusicClip {
	clips := engine.ClipsFromMarkdown(text)
	cleaned := strings.TrimSpace(markdownMediaPattern.ReplaceAllString(text, ""))
	if len(clips) == 0 {
		return []engine.MusicClip{{Index: 0, Text: cleaned}}
	}
	if cleaned != "" {
		clips[0].Text = cleaned
	}
	return clips
}

// wantsBinaryAudio 判断调用方是否想要音频字节（而不是 JSON）。
func wantsBinaryAudio(respFormat any, acceptHeader string) bool {
	switch v := respFormat.(type) {
	case string:
		f := strings.ToLower(strings.TrimSpace(v))
		if f == "mp3" || f == "wav" || f == "audio" || f == "binary" || strings.HasPrefix(f, "audio/") {
			return true
		}
	case map[string]any:
		if t, _ := v["type"].(string); strings.EqualFold(strings.TrimSpace(t), "audio") {
			return true
		}
	}
	accept := strings.ToLower(acceptHeader)
	return strings.Contains(accept, "audio/") && !strings.Contains(accept, "application/json")
}

type bufferedPassthroughWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func newBufferedPassthroughWriter() *bufferedPassthroughWriter {
	return &bufferedPassthroughWriter{
		header: make(http.Header),
		status: http.StatusOK,
	}
}

func (b *bufferedPassthroughWriter) Header() http.Header {
	return b.header
}

func (b *bufferedPassthroughWriter) WriteHeader(status int) {
	b.status = status
}

func (b *bufferedPassthroughWriter) Write(p []byte) (int, error) {
	return b.body.Write(p)
}

func (b *bufferedPassthroughWriter) flushTo(w http.ResponseWriter) {
	for k, vals := range b.header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(b.status)
	_, _ = w.Write(b.body.Bytes())
}
