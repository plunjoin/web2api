package upstream

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"web2api/internal/engine"
	"web2api/internal/model"
)

// isMusicModel 判断模型是否为音乐生成模型（Lyria 等）。
//
// 管理员显式声明的用途优先于按名字推断：第三方供应商的音乐模型名未必带
// lyria/music 字样，猜不中就会退回 OpenAI 兼容的 chat 端点，
// 拿不到 Gemini 原生协议才能返回的音频。
func isMusicModel(ctx context.Context, modelID string) bool {
	return engine.KindOf(ctx, modelID) == model.KindMusic
}

// isGeminiOpenAIBase 判断 base_url 是否指向 Gemini 的 OpenAI 兼容层或原生地址。
func isGeminiOpenAIBase(baseURL string) bool {
	u := strings.ToLower(strings.TrimRight(strings.TrimSpace(baseURL), "/"))
	return strings.Contains(u, "generativelanguage.googleapis.com") ||
		strings.HasSuffix(u, "/v1beta/openai") ||
		strings.HasSuffix(u, "/v1alpha/openai") ||
		strings.HasSuffix(u, "/v1beta")
}

// geminiAPIBase 从 OpenAI 兼容 base_url 推导 Gemini 原生 REST 根路径（…/v1beta）。
func geminiAPIBase(baseURL string) string {
	u := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	lower := strings.ToLower(u)
	if strings.HasSuffix(lower, "/openai") {
		u = strings.TrimRight(u[:len(u)-len("/openai")], "/")
		lower = strings.ToLower(u)
	}
	if strings.HasSuffix(lower, "/v1beta") || strings.HasSuffix(lower, "/v1alpha") {
		return u
	}
	if strings.HasSuffix(lower, "/v1") {
		return u[:len(u)-len("/v1")] + "/v1beta"
	}
	return u + "/v1beta"
}

// musicInput 是一次音乐调用的内部表示：统一规范的请求 + 原始消息。
//
// 统一规范只描述「要生成什么」，而 Gemini 原生协议还要用原始 messages
// （system 提示、参考图），所以两者一起往下传。
type musicInput struct {
	req   engine.MusicRequest
	msgs  []model.ChatMessage
	model string
	// temperature / topP 只在 Chat 路径有值（Gemini 原生协议透传）。
	temperature *float64
	topP        *float64
}

// musicPayload 是上游音乐产出的内部表示：切分成「片段 + 文本」。
//
// 统一规范下，音频一律变成 engine.MusicClip；文本（歌词、说明）留在 Text 里。
type musicPayload struct {
	clips []engine.MusicClip
	text  string
	usage *model.TokenUsage
}

// renderText 把产出渲染成 Chat 路径用的文本（Markdown 媒体 + 文本）。
func (p *musicPayload) renderText() string {
	var b strings.Builder
	if t := strings.TrimSpace(p.text); t != "" {
		b.WriteString(t)
		b.WriteString("\n")
	}
	b.WriteString(engine.MusicMarkdown(p.clips))
	return strings.TrimSpace(b.String())
}

// chatMusic 将音乐模型的对话请求转换为上游支持的音乐生成协议（Gemini generateContent /
// Interactions 或 /v1/music/generations），并将产出的音频编码为 Markdown data URI 返回。
func (o *OpenAI) chatMusic(ctx context.Context, req model.ChatRequest, sink model.StreamSink) (*model.ChatResult, error) {
	prompt := extractMusicPrompt(req.Messages)
	if prompt == "" {
		prompt = "music"
	}
	in := musicInput{
		req: engine.MusicRequest{
			Model:           req.Model,
			Prompt:          prompt,
			Instrumental:    true,
			DurationSeconds: engine.DefaultDurationSeconds,
			Ghostwriter:     "standard",
		},
		msgs:       req.Messages,
		model:      req.Model,
		temperature: req.Temperature,
		topP:        req.TopP,
	}
	payload, err := o.musicAttempts(ctx, in)
	if err != nil {
		return nil, err
	}
	text := payload.renderText()
	o.MarkReady()
	if sink != nil {
		if err := sink.Text(text); err != nil {
			return nil, err
		}
	}
	return &model.ChatResult{
		Text:         text,
		Engine:       o.name,
		Model:        req.Model,
		Usage:        payload.usage,
		FinishReason: "stop",
	}, nil
}

// GenerateMusic 实现 engine.MusicEngine：按统一规范生成音乐。
//
// 和 chatMusic 共用同一条尝试链（Gemini 原生 / Interactions / OpenAI 风格端点），
// 只是产出换成类型化的 engine.MusicClip，交给网关统一渲染。
func (o *OpenAI) GenerateMusic(ctx context.Context, request engine.MusicRequest) (*engine.MusicResult, error) {
	if strings.TrimSpace(request.Prompt) == "" {
		return nil, engine.InvalidRequest("缺少 prompt（风格描述）")
	}
	modelID := strings.TrimSpace(request.Model)
	if modelID == "" {
		return nil, engine.InvalidRequest("缺少 model")
	}
	msgs := []model.ChatMessage{{Role: "user", Content: musicPromptText(request)}}
	in := musicInput{req: request, msgs: msgs, model: modelID}
	payload, err := o.musicAttempts(ctx, in)
	if err != nil {
		return nil, err
	}
	o.MarkReady()
	res := &engine.MusicResult{
		Clips:       payload.clips,
		ActualModel: modelID,
		Engine:      o.name,
		Usage:       payload.usage,
	}
	if len(payload.clips) == 0 && strings.TrimSpace(payload.text) == "" {
		return nil, fmt.Errorf("上游音乐生成未返回有效内容")
	}
	return res, nil
}

// musicPromptText 把统一规范里的风格描述与歌词拼成一段提示词。
func musicPromptText(req engine.MusicRequest) string {
	prompt := strings.TrimSpace(req.SoundPrompt())
	if lyrics := strings.TrimSpace(req.Lyrics); lyrics != "" {
		if prompt == "" {
			return lyrics
		}
		return prompt + "\n" + lyrics
	}
	return prompt
}

// musicAttempts 按优先级尝试各上游协议，返回第一个有内容的产出。
func (o *OpenAI) musicAttempts(ctx context.Context, in musicInput) (*musicPayload, error) {
	type attemptFunc func(context.Context, musicInput) (*musicPayload, error)
	var attempts []attemptFunc
	if isGeminiOpenAIBase(o.baseURL) {
		attempts = []attemptFunc{
			o.musicViaGeminiGenerateContent,
			o.musicViaGeminiInteractions,
			o.musicViaEndpoint,
		}
	} else {
		attempts = []attemptFunc{
			o.musicViaEndpoint,
			o.musicViaGeminiGenerateContent,
			o.musicViaGeminiInteractions,
		}
	}

	var lastErr error
	for _, fn := range attempts {
		payload, err := fn(ctx, in)
		if err == nil && payload != nil && payload.hasContent() {
			return payload, nil
		}
		if err != nil {
			lastErr = err
			// 上游明确说「请求本身不对」（400/422）：换协议也是同样的结果，
			// 直接把状态码透出去，别把参数错误说成 502。
			if status, ok := upstreamStatus(err); ok && (status == http.StatusBadRequest || status == http.StatusUnprocessableEntity) {
				return nil, err
			}
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("上游音乐生成未返回有效内容")
}

// upstreamStatus 取错误链上的上游 HTTP 状态码。
func upstreamStatus(err error) (int, bool) {
	var se interface{ HTTPStatus() int }
	if errors.As(err, &se) {
		if code := se.HTTPStatus(); code >= 400 && code <= 599 {
			return code, true
		}
	}
	return 0, false
}

// hasContent 是否拿到了可用产出（音频片段或文本）。
func (p *musicPayload) hasContent() bool {
	return len(p.clips) > 0 || strings.TrimSpace(p.text) != ""
}

// musicViaGeminiGenerateContent 调用 Gemini /v1beta/models/{model}:generateContent 生成音频。
func (o *OpenAI) musicViaGeminiGenerateContent(ctx context.Context, in musicInput) (*musicPayload, error) {
	bareModel := strings.TrimPrefix(strings.TrimSpace(in.model), "models/")
	if bareModel == "" {
		return nil, fmt.Errorf("model 不能为空")
	}
	url := geminiAPIBase(o.baseURL) + "/models/" + bareModel + ":generateContent"
	contents, sysText := buildGeminiContents(in.msgs, "generate music")

	modalitiesList := [][]string{
		{"AUDIO", "TEXT"},
		{"AUDIO"},
	}
	var lastErr error
	for _, modalities := range modalitiesList {
		genCfg := map[string]any{
			"responseModalities": modalities,
		}
		if in.temperature != nil {
			genCfg["temperature"] = *in.temperature
		}
		if in.topP != nil {
			genCfg["topP"] = *in.topP
		}
		payload := map[string]any{
			"contents":         contents,
			"generationConfig": genCfg,
		}
		if sysText != "" {
			payload["systemInstruction"] = map[string]any{
				"parts": []map[string]any{{"text": sysText}},
			}
		}
		data, status, _, err := o.doGeminiJSON(ctx, url, payload)
		if err != nil {
			return nil, err
		}
		if status == http.StatusOK {
			res, parseErr := parseGeminiGenerateContentMusic(data)
			if parseErr == nil {
				return res, nil
			}
			lastErr = parseErr
			break
		}
		lastErr = upstreamError(status, url, data)
		msg := strings.ToLower(string(data))
		if status == http.StatusBadRequest && (strings.Contains(msg, "modality") || strings.Contains(msg, "modalities")) {
			continue
		}
		break
	}
	return nil, lastErr
}

// musicViaGeminiInteractions 调用 Gemini /v1beta/interactions 生成音乐（Lyria 官方 Interactions API）。
func (o *OpenAI) musicViaGeminiInteractions(ctx context.Context, in musicInput) (*musicPayload, error) {
	bareModel := strings.TrimPrefix(strings.TrimSpace(in.model), "models/")
	if bareModel == "" {
		return nil, fmt.Errorf("model 不能为空")
	}
	url := geminiAPIBase(o.baseURL) + "/interactions"
	input := buildGeminiInteractionInput(in.msgs)
	payload := map[string]any{
		"model": bareModel,
		"input": input,
	}
	data, status, _, err := o.doGeminiJSON(ctx, url, payload)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, upstreamError(status, url, data)
	}
	return parseGeminiInteractionsMusic(data)
}

// musicViaEndpoint 调用 OpenAI 风格 /v1/music/generations 端点生成音乐。
//
// 请求体按统一规范转发：调用方给什么字段，这里就原样传什么字段，
// 上游认哪些字段由上游决定。
func (o *OpenAI) musicViaEndpoint(ctx context.Context, in musicInput) (*musicPayload, error) {
	rawBody, err := json.Marshal(musicEndpointPayload(in.req))
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, o.endpoint("/v1/music/generations"), bytes.NewReader(rawBody))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if o.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+o.apiKey)
	}
	resp, err := o.http.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, upstreamError(resp.StatusCode, "/v1/music/generations", data)
	}
	ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
	if strings.HasPrefix(ct, "audio/") {
		mime := strings.TrimSpace(strings.Split(ct, ";")[0])
		b64 := base64.StdEncoding.EncodeToString(data)
		return &musicPayload{clips: []engine.MusicClip{{
			Index:    0,
			B64JSON:  b64,
			MIMEType: mime,
		}}}, nil
	}
	return parseMusicGenerationJSON(data)
}

// musicEndpointPayload 把统一规范的请求转成上游 /v1/music/generations 的请求体。
func musicEndpointPayload(req engine.MusicRequest) map[string]any {
	payload := map[string]any{
		"model":  req.Model,
		"prompt": strings.TrimSpace(req.SoundPrompt()),
	}
	if req.Instrumental {
		payload["instrumental"] = true
	}
	if lyrics := strings.TrimSpace(req.Lyrics); lyrics != "" {
		payload["lyrics"] = lyrics
	}
	if req.DurationSeconds > 0 {
		payload["duration"] = req.DurationSeconds
	}
	if req.BPM > 0 {
		payload["bpm"] = req.BPM
	}
	if req.Seed != nil {
		payload["seed"] = *req.Seed
	}
	if title := strings.TrimSpace(req.Title); title != "" {
		payload["title"] = title
	}
	if req.Ghostwriter != "" {
		payload["ghostwriter"] = req.Ghostwriter
	}
	if req.ResponseFormat != "" {
		payload["response_format"] = req.ResponseFormat
	}
	return payload
}

func (o *OpenAI) doGeminiJSON(ctx context.Context, url string, body any) ([]byte, int, string, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, 0, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return nil, 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if o.apiKey != "" {
		req.Header.Set("X-Goog-Api-Key", o.apiKey)
		// Google 官方原生端点如果收到非 OAuth 的 Authorization: Bearer AIza... 会 401，
		// 因此仅在非 googleapis.com 的第三方反代上同时附带 Bearer。
		if !strings.Contains(strings.ToLower(url), "googleapis.com") {
			req.Header.Set("Authorization", "Bearer "+o.apiKey)
		}
	}
	resp, err := o.http.Do(req)
	if err != nil {
		return nil, 0, "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, resp.StatusCode, "", err
	}
	return data, resp.StatusCode, resp.Header.Get("Content-Type"), nil
}

// buildGeminiContents 把 OpenAI messages 转为 Gemini contents + systemInstruction 文本。
// 音乐、图片等原生生成协议共用：文本与 data URI 图片都会转成 Gemini parts。
// fallback 是 messages 为空时的占位提示（音乐与图片的提示词不同）。
func buildGeminiContents(messages []model.ChatMessage, fallback string) ([]map[string]any, string) {
	var sysParts []string
	var contents []map[string]any
	for _, m := range messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role == "system" || role == "developer" {
			if t := strings.TrimSpace(m.Text()); t != "" {
				sysParts = append(sysParts, t)
			}
			continue
		}
		geminiRole := "user"
		if role == "assistant" || role == "model" {
			geminiRole = "model"
		}
		parts := extractGeminiParts(m)
		if len(parts) == 0 {
			continue
		}
		contents = append(contents, map[string]any{
			"role":  geminiRole,
			"parts": parts,
		})
	}
	if len(contents) == 0 {
		if strings.TrimSpace(fallback) == "" {
			fallback = "generate content"
		}
		contents = []map[string]any{
			{"role": "user", "parts": []map[string]any{{"text": fallback}}},
		}
	}
	return contents, strings.Join(sysParts, "\n")
}

func extractGeminiParts(m model.ChatMessage) []map[string]any {
	var parts []map[string]any
	switch c := m.Content.(type) {
	case string:
		if strings.TrimSpace(c) != "" {
			parts = append(parts, map[string]any{"text": c})
		}
	case []model.ContentPart:
		for _, p := range c {
			switch p.Type {
			case "text":
				if strings.TrimSpace(p.Text) != "" {
					parts = append(parts, map[string]any{"text": p.Text})
				}
			case "image_url":
				if p.ImageURL != nil {
					if mime, b64, ok := parseDataURI(p.ImageURL.URL); ok {
						parts = append(parts, map[string]any{
							"inlineData": map[string]any{"mimeType": mime, "data": b64},
						})
					}
				}
			}
		}
	case []any:
		for _, raw := range c {
			pm, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			switch pm["type"] {
			case "text":
				if s, ok := pm["text"].(string); ok && strings.TrimSpace(s) != "" {
					parts = append(parts, map[string]any{"text": s})
				}
			case "image_url":
				if img, ok := pm["image_url"].(map[string]any); ok {
					if u, ok := img["url"].(string); ok {
						if mime, b64, ok := parseDataURI(u); ok {
							parts = append(parts, map[string]any{
								"inlineData": map[string]any{"mimeType": mime, "data": b64},
							})
						}
					}
				}
			}
		}
	}
	return parts
}

func buildGeminiInteractionInput(messages []model.ChatMessage) []map[string]any {
	var items []map[string]any
	for _, m := range messages {
		switch c := m.Content.(type) {
		case string:
			if strings.TrimSpace(c) != "" {
				items = append(items, map[string]any{"type": "text", "text": c})
			}
		case []model.ContentPart:
			for _, p := range c {
				switch p.Type {
				case "text":
					if strings.TrimSpace(p.Text) != "" {
						items = append(items, map[string]any{"type": "text", "text": p.Text})
					}
				case "image_url":
					if p.ImageURL != nil {
						if mime, b64, ok := parseDataURI(p.ImageURL.URL); ok {
							items = append(items, map[string]any{"type": "image", "mime_type": mime, "data": b64})
						}
					}
				}
			}
		default:
			if t := strings.TrimSpace(m.Text()); t != "" {
				items = append(items, map[string]any{"type": "text", "text": t})
			}
		}
	}
	if len(items) == 0 {
		items = []map[string]any{{"type": "text", "text": "generate music"}}
	}
	return items
}

func extractMusicPrompt(messages []model.ChatMessage) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if strings.EqualFold(messages[i].Role, "user") {
			if t := strings.TrimSpace(messages[i].Text()); t != "" {
				return t
			}
		}
	}
	var all []string
	for _, m := range messages {
		if t := strings.TrimSpace(m.Text()); t != "" {
			all = append(all, t)
		}
	}
	return strings.Join(all, "\n")
}

func parseDataURI(uri string) (mime, b64 string, ok bool) {
	uri = strings.TrimSpace(uri)
	if !strings.HasPrefix(uri, "data:") {
		return "", "", false
	}
	rest := uri[len("data:"):]
	semi := strings.Index(rest, ";base64,")
	if semi < 0 {
		return "", "", false
	}
	mime = strings.TrimSpace(rest[:semi])
	b64 = strings.TrimSpace(rest[semi+len(";base64,"):])
	if mime == "" || b64 == "" {
		return "", "", false
	}
	return mime, b64, true
}

func parseGeminiGenerateContentMusic(data []byte) (*musicPayload, error) {
	var resp struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text       string `json:"text"`
					InlineData *struct {
						MIMEType string `json:"mimeType"`
						AltMIME  string `json:"mime_type"`
						Data     string `json:"data"`
					} `json:"inlineData"`
					AltInlineData *struct {
						MIMEType string `json:"mimeType"`
						AltMIME  string `json:"mime_type"`
						Data     string `json:"data"`
					} `json:"inline_data"`
				} `json:"parts"`
			} `json:"content"`
			FinishReason string `json:"finishReason"`
		} `json:"candidates"`
		UsageMetadata *struct {
			PromptTokenCount     int64 `json:"promptTokenCount"`
			CandidatesTokenCount int64 `json:"candidatesTokenCount"`
			TotalTokenCount      int64 `json:"totalTokenCount"`
		} `json:"usageMetadata"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("解析 Gemini 响应失败: %w", err)
	}
	out := &musicPayload{}
	var text strings.Builder
	for _, cand := range resp.Candidates {
		for _, part := range cand.Content.Parts {
			if part.Text != "" {
				text.WriteString(part.Text)
			}
			inline := part.InlineData
			if inline == nil {
				inline = part.AltInlineData
			}
			if inline != nil && strings.TrimSpace(inline.Data) != "" {
				mime := strings.TrimSpace(inline.MIMEType)
				if mime == "" {
					mime = strings.TrimSpace(inline.AltMIME)
				}
				if mime == "" {
					mime = "audio/mpeg"
				}
				out.clips = append(out.clips, engine.MusicClip{
					Index:    len(out.clips),
					B64JSON:  strings.TrimSpace(inline.Data),
					MIMEType: mime,
				})
			}
		}
	}
	out.text = strings.TrimSpace(text.String())
	if !out.hasContent() {
		return nil, fmt.Errorf("Gemini 响应未包含音频或文本内容")
	}
	if resp.UsageMetadata != nil && resp.UsageMetadata.TotalTokenCount > 0 {
		u := model.TokenUsage{
			PromptTokens:     resp.UsageMetadata.PromptTokenCount,
			CompletionTokens: resp.UsageMetadata.CandidatesTokenCount,
			TotalTokens:      resp.UsageMetadata.TotalTokenCount,
		}.Normalize()
		out.usage = &u
	}
	return out, nil
}

func parseGeminiInteractionsMusic(data []byte) (*musicPayload, error) {
	var resp struct {
		Steps []struct {
			Type    string `json:"type"`
			Content []struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				MIMEType string `json:"mime_type"`
				Data     string `json:"data"`
			} `json:"content"`
		} `json:"steps"`
		OutputText  string `json:"output_text"`
		OutputAudio *struct {
			MIMEType string `json:"mime_type"`
			Data     string `json:"data"`
		} `json:"output_audio"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("解析 Gemini Interactions 响应失败: %w", err)
	}
	out := &musicPayload{}
	var text strings.Builder
	for _, step := range resp.Steps {
		if step.Type != "" && step.Type != "model_output" {
			continue
		}
		for _, c := range step.Content {
			switch c.Type {
			case "text":
				if c.Text != "" {
					text.WriteString(c.Text)
				}
			case "audio":
				if strings.TrimSpace(c.Data) != "" {
					mime := strings.TrimSpace(c.MIMEType)
					if mime == "" {
						mime = "audio/mpeg"
					}
					out.clips = append(out.clips, engine.MusicClip{
						Index:    len(out.clips),
						B64JSON:  strings.TrimSpace(c.Data),
						MIMEType: mime,
					})
				}
			}
		}
	}
	out.text = strings.TrimSpace(text.String())
	if out.text == "" && resp.OutputText != "" {
		out.text = strings.TrimSpace(resp.OutputText)
	}
	if len(out.clips) == 0 && resp.OutputAudio != nil && strings.TrimSpace(resp.OutputAudio.Data) != "" {
		mime := strings.TrimSpace(resp.OutputAudio.MIMEType)
		if mime == "" {
			mime = "audio/mpeg"
		}
		out.clips = append(out.clips, engine.MusicClip{
			Index:    0,
			B64JSON:  strings.TrimSpace(resp.OutputAudio.Data),
			MIMEType: mime,
		})
	}
	if !out.hasContent() {
		return nil, fmt.Errorf("Gemini Interactions 响应未包含音频内容")
	}
	return out, nil
}

// musicClipJSON 是音乐响应里的片段条目。
//
// 统一规范的字段（variant / clip_id / title / duration / lyrics…）与
// 兼容字段（audio / data）都在这里，上游给哪种都认。
type musicClipJSON struct {
	// 统一规范的片段字段。
	Index       int     `json:"index"`
	Variant     string  `json:"variant"`
	ClipID      string  `json:"clip_id"`
	OperationID string  `json:"operation_id"`
	Title       string  `json:"title"`
	URL         string  `json:"url"`
	B64JSON     string  `json:"b64_json"`
	MIMEType    string  `json:"mime_type"`
	AudioURL    string  `json:"audio_url"`
	WavURL      string  `json:"wav_url"`
	ImageURL    string  `json:"image_url"`
	Duration    float64 `json:"duration"`
	Lyrics      string  `json:"lyrics"`
	Text        string  `json:"text"`
	HasVocals   *bool   `json:"has_vocals"`
	CreatedAt   string  `json:"created_at"`
	// 兼容字段：非统一规范的第三方上游可能用这些名字。
	Audio string `json:"audio"`
	Data  string `json:"data"`
}

func parseMusicGenerationJSON(data []byte) (*musicPayload, error) {
	var resp struct {
		Text   string          `json:"text"`
		Lyrics string          `json:"lyrics"`
		Audio  string          `json:"audio"`
		B64    string          `json:"b64_json"`
		URL    string          `json:"url"`
		MIME   string          `json:"mime_type"`
		Data   []musicClipJSON `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("解析音乐生成响应失败: %w", err)
	}
	out := &musicPayload{}
	var text strings.Builder
	appendText := func(t string) {
		t = strings.TrimSpace(t)
		if t == "" {
			return
		}
		if text.Len() > 0 {
			text.WriteString("\n")
		}
		text.WriteString(t)
	}
	appendClip := func(b64, urlStr, mime, lyrics string) {
		b64 = strings.TrimSpace(b64)
		urlStr = strings.TrimSpace(urlStr)
		mime = strings.TrimSpace(mime)
		if mime == "" {
			mime = "audio/mpeg"
		}
		if b64 == "" && urlStr == "" {
			return
		}
		clip := engine.MusicClip{
			Index:    len(out.clips),
			B64JSON:  b64,
			URL:      urlStr,
			AudioURL: urlStr,
			MIMEType: mime,
		}
		if l := strings.TrimSpace(lyrics); l != "" {
			clip.Lyrics = l
			clip.Text = l
		}
		out.clips = append(out.clips, clip)
	}
	// fillClip 用统一规范的片段字段补全已解析的片段。
	fillClip := func(clip *engine.MusicClip, item musicClipJSON) {
		if v := strings.TrimSpace(item.Variant); v != "" {
			clip.Variant = v
		}
		if v := strings.TrimSpace(item.ClipID); v != "" {
			clip.ClipID = v
		}
		if v := strings.TrimSpace(item.OperationID); v != "" {
			clip.OperationID = v
		}
		if v := strings.TrimSpace(item.Title); v != "" {
			clip.Title = v
		}
		if v := strings.TrimSpace(item.WavURL); v != "" {
			clip.WavURL = v
		}
		if v := strings.TrimSpace(item.ImageURL); v != "" {
			clip.ImageURL = v
		}
		if item.Duration > 0 {
			clip.Duration = item.Duration
		}
		if v := strings.TrimSpace(item.Lyrics); v != "" {
			clip.Lyrics = v
		}
		if v := strings.TrimSpace(item.Text); v != "" {
			clip.Text = v
		}
		if item.HasVocals != nil {
			clip.HasVocals = item.HasVocals
		}
		if v := strings.TrimSpace(item.CreatedAt); v != "" {
			clip.CreatedAt = v
		}
		if v := strings.TrimSpace(item.AudioURL); v != "" {
			clip.AudioURL = v
		}
	}

	appendText(resp.Text)
	appendText(resp.Lyrics)
	for _, item := range resp.Data {
		appendText(item.Text)
		appendText(item.Lyrics)
		b64 := item.B64JSON
		if b64 == "" {
			b64 = item.Audio
		}
		if b64 == "" {
			b64 = item.Data
		}
		before := len(out.clips)
		appendClip(b64, item.URL, item.MIMEType, item.Lyrics)
		if len(out.clips) > before {
			fillClip(&out.clips[len(out.clips)-1], item)
		}
	}
	topB64 := resp.B64
	if topB64 == "" {
		topB64 = resp.Audio
	}
	if len(resp.Data) == 0 {
		appendClip(topB64, resp.URL, resp.MIME, resp.Lyrics)
	}
	out.text = strings.TrimSpace(text.String())
	if !out.hasContent() {
		return nil, fmt.Errorf("音乐生成响应未包含音频数据")
	}
	return out, nil
}
