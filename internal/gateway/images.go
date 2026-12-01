// images.go OpenAI 兼容的图片生成端点。
//
// POST /v1/images/generations 有两条来源：
//  1. 上游原生实现了这个接口（第三方 Key 的 OpenAI 兼容上游）→ 原样透传；
//  2. 引擎只有「生成对话」能力（Google Flow、AI Studio native）→ 转成内部
//     Chat 调用，把返回的 data URI / Markdown 图片组装成 OpenAI 的
//     {"created":…,"data":[{"b64_json":…}]} 结构。
//
// 之前这个端点只有透传一条路：订阅引擎（Flow 等）不透传，请求会一路落到
// 「未启用支持多模态透传的引擎」的 502，下游用 OpenAI 图片接口根本调不动。
package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"web2api/internal/engine"
	"web2api/internal/model"
	"web2api/internal/provider"
	"web2api/internal/redact"
	"web2api/internal/store"
)

// maxImageGenerationCount 单次请求最多生成几张图（与 OpenAI 上限一致）。
const maxImageGenerationCount = 10

// isImageGenerationEndpoint 判断是否为 OpenAI 图片生成端点。
func isImageGenerationEndpoint(method, path string) bool {
	if method != http.MethodPost {
		return false
	}
	p := strings.TrimRight(strings.TrimSpace(path), "/")
	return p == "/v1/images/generations"
}

// imageGenerationRequest 是 OpenAI 图片生成请求体。
type imageGenerationRequest struct {
	Model          string `json:"model"`
	Prompt         string `json:"prompt"`
	N              int    `json:"n"`
	Size           string `json:"size"`
	Quality        string `json:"quality"`
	Style          string `json:"style"`
	ResponseFormat string `json:"response_format"`
	// AspectRatio / ImageSize 是本网关的扩展字段：画幅与分辨率。
	// OpenAI 协议没有这两个字段，扩展它们可以让同一批模型既按模型名固定
	// 画幅（Flow 的目录就是这样编码的），又能按请求临时改。
	AspectRatio string `json:"aspect_ratio"`
	ImageSize   string `json:"image_size"`
	User        string `json:"user"`
}

// imageGenerationItem 是 OpenAI 图片结果项。
type imageGenerationItem struct {
	B64JSON       string `json:"b64_json,omitempty"`
	URL           string `json:"url,omitempty"`
	RevisedPrompt string `json:"revised_prompt,omitempty"`
}

// imageGenerationResponse 是 OpenAI 图片生成响应。
type imageGenerationResponse struct {
	Created int64                 `json:"created"`
	Data    []imageGenerationItem `json:"data"`
	Usage   model.TokenUsage      `json:"usage"`
}

// handleImageGeneration 处理 POST /v1/images/generations：
//  1. 先尝试原生透传（上游自己实现了该接口就原样返回）；
//  2. 否则转成内部 Chat 调用，从引擎返回的 data URI / Markdown 图片里
//     取出 Base64，组装成标准图片生成响应。
func (s *Server) handleImageGeneration(w http.ResponseWriter, r *http.Request) {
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
	var req imageGenerationRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "请求体必须是合法 JSON: "+redact.Error(err), "invalid_request_error", nil)
		return
	}
	rawModel := strings.TrimSpace(req.Model)
	modelID := strings.TrimPrefix(rawModel, "models/")
	if modelID == "" {
		writeError(w, http.StatusBadRequest,
			"Missing required parameter: 'model'. Please provide the model id in the request body (请在请求体的 JSON 中提供 model 字段，如 {\"model\":\"gemini-3.1-flash-image\",\"prompt\":\"...\"}).",
			"invalid_request_error", nil)
		return
	}

	// 请求一开始就记一行：上游挂住时也能看到「请求进来了、路由到了哪个引擎」。
	s.logger.Printf("[request] 开始 %s %s model=%q engine=%q client=%q ip=%q",
		r.Method, path, modelID, s.mgr.EngineForModel(modelID), clientName(r), requestIP(r))

	// 1) 尝试原生透传：第三方 Key 上游若自己实现了 /v1/images/generations 就优先原样返回。
	contentType := r.Header.Get("Content-Type")
	buf := newBufferedPassthroughWriter()
	handled, passErr := s.mgr.ServeModelPassthrough(r.Context(), modelID, r.Method, path, bytes.NewReader(body), contentType, buf)
	if !handled {
		if eng := s.mgr.PassthroughEngine(); eng != nil {
			handled = true
			passErr = eng.ServePassthrough(r.Context(), r.Method, path, bytes.NewReader(body), contentType, buf)
		}
	}
	if handled {
		if passErr == nil && buf.status >= 200 && buf.status < 300 && buf.body.Len() > 0 {
			buf.flushTo(w)
			return
		}
		if buf.status < 200 || buf.status >= 300 {
			// 上游用非 2xx 明确拒绝了请求：原样透传，别再改成 Chat 调用。
			buf.flushTo(w)
			return
		}
		if passErr != nil {
			s.logger.Printf("[images] 上游透传失败 model=%q: %v", modelID, passErr)
			message := redact.Error(passErr)
			switch {
			case provider.IsModelDisabled(passErr):
				writeError(w, http.StatusNotFound, message, "invalid_request_error", "model_unavailable")
			case provider.IsModelNotFound(passErr):
				writeError(w, http.StatusNotFound, message, "invalid_request_error", "model_not_found")
			default:
				writeError(w, http.StatusBadGateway, "上游转发失败: "+message, "api_error", nil)
			}
			return
		}
	}

	// 2) 转成内部 Chat 调用。
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		writeError(w, http.StatusBadRequest,
			"Missing required parameter: 'prompt' (请在请求体中提供 prompt).",
			"invalid_request_error", nil)
		return
	}
	count := req.N
	if count <= 0 {
		count = 1
	}
	if count > maxImageGenerationCount {
		count = maxImageGenerationCount
	}

	items := make([]imageGenerationItem, 0, count)
	var usage model.TokenUsage
	var lastRec store.UsageRecord
	for i := 0; i < count; i++ {
		chatReq := buildImageChatRequest(modelID, prompt, req)
		start := time.Now()
		ctx := engine.WithAccountTracking(provider.WithAttemptTrace(provider.WithSessionHint(r.Context(), sessionHintFrom(r))))
		res, chatErr := s.mgr.Chat(ctx, chatReq)
		if chatErr != nil {
			status := upstreamErrorStatus(chatErr)
			s.logRequestFailure(ctx, r, chatReq.Model, path, false, res, status, chatErr)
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
				writeError(w, status, message, "api_error", nil)
			}
			return
		}
		lastRec = s.recordChat(ctx, r, chatReq, res, false, nil, start, path, http.StatusOK, 0)
		one := resolveUsage(chatReq, res).Normalize()
		usage.PromptTokens += one.PromptTokens
		usage.CompletionTokens += one.CompletionTokens
		usage.TotalTokens += one.TotalTokens

		found := extractImageItems(res.Text)
		if len(found) == 0 {
			s.logger.Warnf("[images] 模型 %s 未返回图片内容: %q", modelID, truncateForLog(res.Text))
			writeError(w, http.StatusBadGateway,
				"模型 "+modelID+" 没有返回图片内容（引擎返回的不是图片数据）", "api_error", nil)
			return
		}
		items = append(items, found...)
	}
	usage = usage.Normalize()

	w.Header().Set("X-Web2api-Usage-Source", usageSource(lastRec.Estimated))
	w.Header().Set("X-Web2api-Multiplier", strconv.FormatFloat(lastRec.Multiplier, 'f', -1, 64))
	w.Header().Set("X-Web2api-Cost-Micros", strconv.FormatInt(lastRec.CostMicros, 10))
	if lastRec.UserID > 0 && lastRec.CostMicros > 0 {
		w.Header().Set("X-Web2api-Balance-Micros", strconv.FormatInt(lastRec.BalanceAfter, 10))
	}
	writeJSON(w, http.StatusOK, imageGenerationResponse{
		Created: time.Now().Unix(),
		Data:    items,
		Usage:   usage,
	})
}

// buildImageChatRequest 把图片生成请求转成内部 Chat 请求。
//
// 画幅与分辨率通过 Extra 传给引擎（Flow 的 applyImageRequest 会读
// image_size / aspect_ratio / size 三个字段）。网关层不经过 wire/chat
// 解码，所以 Extra 只能在这里直接填。
func buildImageChatRequest(modelID, prompt string, req imageGenerationRequest) model.ChatRequest {
	chatReq := model.ChatRequest{
		Model:     modelID,
		Messages:  []model.ChatMessage{{Role: "user", Content: prompt}},
		User:      req.User,
		ImageSize: strings.TrimSpace(req.ImageSize),
	}
	extra := map[string]any{}
	// 画幅与分辨率是独立参数，同时传给引擎分别生效。
	if res := strings.TrimSpace(req.ImageSize); res != "" {
		extra["image_size"] = res
	}
	if aspect := imageAspectFromRequest(req); aspect != "" {
		extra["aspect_ratio"] = aspect
	}
	if len(extra) > 0 {
		if raw, err := json.Marshal(extra); err == nil {
			chatReq.Extra = raw
		}
	}
	return chatReq
}

// imageAspectFromRequest 从请求里取出画幅：显式 aspect_ratio 优先，
// 其次把 OpenAI 的 size（像素尺寸）翻译成宽高比。
func imageAspectFromRequest(req imageGenerationRequest) string {
	if aspect := strings.TrimSpace(req.AspectRatio); aspect != "" {
		return aspect
	}
	return imageAspectFromSize(req.Size)
}

// imageAspectFromSize 把 OpenAI 的像素尺寸翻译成宽高比。
// 认不出的尺寸返回空串——此时用模型自带的画幅，不报错。
func imageAspectFromSize(size string) string {
	switch strings.ToLower(strings.TrimSpace(size)) {
	case "1024x1024", "1:1", "square":
		return "1:1"
	case "1536x1024", "4:3":
		return "4:3"
	case "1792x1024", "16:9", "landscape":
		return "16:9"
	case "1024x1536", "3:4":
		return "3:4"
	case "1024x1792", "9:16", "portrait":
		return "9:16"
	}
	return ""
}

// extractImageItems 从引擎返回的文本里取出图片。
// 支持三种形态：Markdown 图片（![media](...)）、裸 data URI、裸 URL。
func extractImageItems(text string) []imageGenerationItem {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil
	}
	var items []imageGenerationItem
	for _, m := range markdownMediaPattern.FindAllStringSubmatch(trimmed, -1) {
		if len(m) < 2 {
			continue
		}
		if item, ok := imageItemFromTarget(strings.TrimSpace(m[1])); ok {
			items = append(items, item)
		}
	}
	if len(items) > 0 {
		return items
	}
	if item, ok := imageItemFromTarget(trimmed); ok {
		return []imageGenerationItem{item}
	}
	return nil
}

// imageItemFromTarget 把一个图片地址（data URI 或 http URL）转成结果项。
func imageItemFromTarget(target string) (imageGenerationItem, bool) {
	if target == "" {
		return imageGenerationItem{}, false
	}
	if strings.HasPrefix(target, "data:") {
		rest := target[len("data:"):]
		semi := strings.Index(rest, ";base64,")
		if semi < 0 {
			return imageGenerationItem{}, false
		}
		b64 := strings.TrimSpace(rest[semi+len(";base64,"):])
		if b64 == "" {
			return imageGenerationItem{}, false
		}
		// b64_json 是裸 Base64（不带 data: 前缀），url 保留完整 data URI。
		return imageGenerationItem{B64JSON: b64, URL: target}, true
	}
	if strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") {
		return imageGenerationItem{URL: target}, true
	}
	return imageGenerationItem{}, false
}

// truncateForLog 日志里截断长文本。
func truncateForLog(text string) string {
	const limit = 200
	text = strings.TrimSpace(text)
	if len(text) <= limit {
		return text
	}
	return text[:limit] + "..."
}
