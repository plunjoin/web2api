// Package geminiinteractions 把 Gemini Interactions API 的视频生成能力适配成
// web2api 的「提交 → 轮询 → 下载」长任务视频接口。
//
// 官方文档：
//   - https://ai.google.dev/gemini-api/docs/omni
//   - https://ai.google.dev/api/interactions
//
// 协议要点（与 generateContent 不同）：
//
//	POST {base}/v1beta/interactions?key=...  {"model":"gemini-omni-1.2-flash","input":[...],"response_format":{...}}
//	GET  {base}/v1beta/interactions/{id}?key=...  → status=completed 时从 steps[].content[] 取 type=video
//
// 视频以 base64 inline 返回；为避免存储大对象，轮询拿到视频后写入临时文件，
// 后续下载按文件 ID 直接流式输出。密钥只来自 gemini_api 配置，不经过用户 Key。
package geminiinteractions

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"web2api/internal/config"
	"web2api/internal/engine"
	"web2api/internal/model"
)

const (
	// EngineName 是归属表里的引擎标识。
	EngineName = "gemini_interactions"
	// DefaultModel 是默认的 Omni Flash 视频模型；1.1 会被上游自动转到 1.2。
	DefaultModel = "gemini-omni-1.2-flash"
	// LegacyModel 是 1.1 的兼容别名（2026-12-03 起自动路由到 1.2）。
	LegacyModel = "gemini-omni-1.1-flash"
)

// videoModel 描述一个可以被本引擎接的 Omni 视频模型。
type videoModel struct {
	ID       string
	Aliases  []string
	Duration string
}

var videoModels = []videoModel{
	{ID: DefaultModel, Aliases: []string{LegacyModel}},
}

// Engine 只实现视频能力；对话端点不会选到它（ListModels 为空）。
type Engine struct {
	name        string
	base        *url.URL
	key         string
	accessToken string
	client      *http.Client
	dir         string

	mu      sync.Mutex
	pending map[string]pendingVideo // operation ID → 提交参数（供轮询补 model）
}

type pendingVideo struct {
	Model   string
	Seconds string
	Size    string
}

// New 从官方 Gemini API 配置构建引擎。未启用或无凭证时返回 nil（不注册）。
func New(cfg config.GeminiAPIConfig) (*Engine, error) {
	if !cfg.Enabled || (strings.TrimSpace(cfg.APIKey) == "" && strings.TrimSpace(cfg.AccessToken) == "") {
		return nil, nil
	}
	baseRaw := strings.TrimSpace(cfg.BaseURL)
	if baseRaw == "" {
		baseRaw = "https://generativelanguage.googleapis.com"
	}
	base, err := url.Parse(baseRaw)
	if err != nil || base.Host == "" || (base.Scheme != "https" && base.Scheme != "http") {
		return nil, errors.New("gemini_api.base_url 必须是 http(s) API 根地址")
	}
	base.Path = strings.TrimRight(base.Path, "/")
	if strings.HasSuffix(base.Path, "/v1") || strings.HasSuffix(base.Path, "/v1beta") {
		return nil, errors.New("gemini_api.base_url 不应包含 /v1 或 /v1beta")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 5 * time.Minute
	if strings.TrimSpace(cfg.Proxy) != "" {
		proxy, err := url.Parse(strings.TrimSpace(cfg.Proxy))
		if err != nil || proxy.Host == "" {
			return nil, errors.New("gemini_api.proxy 无效")
		}
		transport.Proxy = http.ProxyURL(proxy)
	}
	dir := filepath.Join("data", "gemini_interactions_videos")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("创建 Gemini 视频缓存目录失败: %w", err)
	}
	return &Engine{
		name:        EngineName,
		base:        base,
		key:         strings.TrimSpace(cfg.APIKey),
		accessToken: strings.TrimSpace(cfg.AccessToken),
		client:      &http.Client{Transport: transport, Timeout: 10 * time.Minute},
		dir:         dir,
		pending:     map[string]pendingVideo{},
	}, nil
}

func (e *Engine) Name() string { return e.name }
func (e *Engine) Describe() string {
	return "Gemini Interactions API（Omni Flash 视频生成，官方 API Key）"
}
func (e *Engine) Ready() bool { return e != nil && (e.key != "" || e.accessToken != "") }
func (e *Engine) ListModels() []model.ModelInfo {
	out := make([]model.ModelInfo, 0, len(videoModels)+1)
	for _, item := range videoModels {
		info := model.ModelInfo{ID: item.ID, DisplayName: item.ID, Object: "model", Available: true, Kind: model.KindVideo}
		out = append(out, info)
		// 1.1 在 2026-12-03 起自动转到 1.2，但要保证旧调用方按原名仍能路由到本引擎。
		for _, alias := range item.Aliases {
			out = append(out, model.ModelInfo{ID: alias, DisplayName: alias, Object: "model", Available: true, Kind: model.KindVideo})
		}
	}
	return out
}
func (e *Engine) Chat(context.Context, model.ChatRequest) (*model.ChatResult, error) {
	return nil, errors.New("gemini_interactions 引擎只提供视频生成能力")
}
func (e *Engine) ChatStream(context.Context, model.ChatRequest, model.ChatStreamFunc) (*model.ChatResult, error) {
	return nil, errors.New("gemini_interactions 引擎只提供视频生成能力")
}
func (e *Engine) Passthrough() bool { return false }
func (e *Engine) ServePassthrough(context.Context, string, string, io.Reader, string, engine.PassthroughWriter) error {
	return errors.New("gemini_interactions 引擎不支持透传")
}
func (e *Engine) Status() map[string]any {
	return map[string]any{"engine": e.name, "ready": e.Ready(), "model": DefaultModel}
}
func (e *Engine) Close() { e.client.CloseIdleConnections() }

// HasModel 让路由认得 1.1 兼容别名与时长后缀。
func (e *Engine) HasModel(name string) bool {
	_, ok := resolveModel(name)
	return ok
}

func resolveModel(name string) (videoModel, bool) {
	name = strings.TrimSpace(strings.TrimPrefix(name, "models/"))
	for _, item := range videoModels {
		if strings.EqualFold(name, item.ID) {
			return item, true
		}
		for _, alias := range item.Aliases {
			if strings.EqualFold(name, alias) {
				return item, true
			}
		}
	}
	return videoModel{}, false
}

// endpoint 生成带认证的完整 URL。API Key 用查询参数，OAuth 用 Bearer。
func (e *Engine) endpoint(path string) string {
	u := *e.base
	u.Path = strings.TrimRight(u.Path, "/") + "/v1beta/" + strings.TrimLeft(path, "/")
	if e.key != "" {
		q := u.Query()
		q.Set("key", e.key)
		u.RawQuery = q.Encode()
	}
	return u.String()
}

func (e *Engine) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, e.endpoint(path), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if e.key == "" && e.accessToken != "" {
		req.Header.Set("Authorization", "Bearer "+e.accessToken)
	}
	return req, nil
}

func (e *Engine) do(ctx context.Context, method, path string, payload any) ([]byte, error) {
	var reader io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		reader = strings.NewReader(string(data))
	}
	req, err := e.newRequest(ctx, method, path, reader)
	if err != nil {
		return nil, err
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Gemini Interactions API 返回 HTTP %d: %s", resp.StatusCode, truncate(string(data)))
	}
	return data, nil
}

// SubmitVideo 提交文生视频 / 图生视频 / 首尾帧插值任务。
func (e *Engine) SubmitVideo(ctx context.Context, request engine.VideoRequest) (engine.VideoOperation, error) {
	item, ok := resolveModel(request.Model)
	if !ok {
		return engine.VideoOperation{}, engine.InvalidRequest(fmt.Sprintf("模型 %q 不是 Gemini Omni 视频模型", request.Model))
	}
	payload, err := buildInteractionRequest(item, request)
	if err != nil {
		return engine.VideoOperation{}, err
	}
	data, err := e.do(ctx, http.MethodPost, "interactions", payload)
	if err != nil {
		return engine.VideoOperation{}, err
	}
	var response struct {
		ID      string `json:"id"`
		Status  string `json:"status"`
		Model   string `json:"model"`
		Created string `json:"created"`
		Errors  []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return engine.VideoOperation{}, fmt.Errorf("解析 Gemini Interactions 响应失败: %w", err)
	}
	if response.ID == "" {
		msg := "Gemini Interactions 响应没有任务 ID"
		if len(response.Errors) > 0 && response.Errors[0].Message != "" {
			msg += ": " + response.Errors[0].Message
		}
		return engine.VideoOperation{}, errors.New(msg)
	}
	seconds, size := responseFormatText(payload)
	op := engine.VideoOperation{
		ID:        response.ID,
		Model:     firstNonEmpty(response.Model, item.ID),
		Seconds:   seconds,
		Size:      size,
		CreatedAt: time.Now().UTC(),
	}
	e.mu.Lock()
	e.pending[response.ID] = pendingVideo{Model: op.Model, Seconds: seconds, Size: size}
	e.mu.Unlock()
	// 失败时 forget 绑定，避免残留；成功提交后归属由 manager 落库。
	if strings.EqualFold(response.Status, "failed") {
		e.mu.Lock()
		delete(e.pending, response.ID)
		e.mu.Unlock()
		msg := "Gemini 视频任务提交失败"
		if len(response.Errors) > 0 {
			msg += ": " + response.Errors[0].Message
		}
		op.Done = true
		op.Error = &engine.VideoError{Message: msg}
		return op, nil
	}
	return op, nil
}

// buildInteractionRequest 把中立视频请求翻译成 Interactions API 的 input / response_format。
func buildInteractionRequest(item videoModel, request engine.VideoRequest) (map[string]any, error) {
	inputs := []map[string]any{}
	first := request.ImagesByRole(engine.VideoRoleFirstFrame)
	last := request.ImagesByRole(engine.VideoRoleLastFrame)
	refs := request.ImagesByRole(engine.VideoRoleReference)
	// 旧的 ImageURLs 视为参考图。
	for _, url := range request.ImageURLs {
		if strings.TrimSpace(url) != "" {
			refs = append(refs, strings.TrimSpace(url))
		}
	}
	// 校验并编码图片；Interactions 只接受 data（base64）或 uri。
	for _, u := range first {
		part, err := imagePart(u)
		if err != nil {
			return nil, err
		}
		inputs = append(inputs, part)
	}
	for _, u := range last {
		part, err := imagePart(u)
		if err != nil {
			return nil, err
		}
		inputs = append(inputs, part)
	}
	for _, u := range refs {
		part, err := imagePart(u)
		if err != nil {
			return nil, err
		}
		inputs = append(inputs, part)
	}
	if strings.TrimSpace(request.Video) != "" {
		part, err := videoInputPart(request.Video)
		if err != nil {
			return nil, err
		}
		inputs = append(inputs, part)
	}
	if strings.TrimSpace(request.Prompt) == "" {
		return nil, engine.InvalidRequest("Gemini Omni 视频生成需要 prompt")
	}
	inputs = append(inputs, map[string]any{"type": "text", "text": request.Prompt})

	format := map[string]any{"type": "video"}
	if ratio := normalizeAspectRatio(request.AspectRatio); ratio != "" {
		format["aspect_ratio"] = ratio
	}
	resolution := request.Resolution
	if strings.TrimSpace(resolution) == "" {
		// olai 的 /v1/videos 请求把分辨率档位放在旧字段 size 里。
		resolution = request.Size
	}
	if res := normalizeResolution(resolution); res != "" {
		format["resolution"] = res
	}
	duration := item.Duration
	if request.DurationSeconds > 0 {
		duration = fmt.Sprintf("%ds", request.DurationSeconds)
	}
	if duration != "" {
		format["duration"] = duration
	}
	payload := map[string]any{
		"model":           item.ID,
		"input":           inputs,
		"response_format": format,
		"background":      true,
		"store":           true,
	}
	// 提示词已经描述了动作时就不要强加 task；只有 mode 明确时才作为 fallback 下发。
	switch request.Mode {
	case engine.VideoModeTextToVideo:
		payload["video_config"] = map[string]any{"task": "text_to_video"}
	case engine.VideoModeImageToVideo:
		payload["video_config"] = map[string]any{"task": "image_to_video"}
	case engine.VideoModeFirstLastFrame:
		payload["video_config"] = map[string]any{"task": "image_to_video"}
	case engine.VideoModeExtend:
		payload["video_config"] = map[string]any{"task": "extend"}
	}
	return payload, nil
}

func imagePart(location string) (map[string]any, error) {
	location = strings.TrimSpace(location)
	if location == "" {
		return nil, engine.InvalidRequest("图片地址为空")
	}
	if strings.HasPrefix(location, "data:image/") {
		meta, data, ok := strings.Cut(location, ",")
		if !ok {
			return nil, engine.InvalidRequest("图片 data URI 格式无效")
		}
		mime := strings.TrimPrefix(meta, "data:")
		if idx := strings.IndexByte(mime, ';'); idx >= 0 {
			mime = mime[:idx]
		}
		decoded, err := base64.StdEncoding.DecodeString(data)
		if err != nil {
			return nil, engine.InvalidRequest("图片 data URI 的 base64 数据无效")
		}
		return map[string]any{"type": "image", "mime_type": mime, "data": base64.StdEncoding.EncodeToString(decoded)}, nil
	}
	if strings.HasPrefix(location, "http://") || strings.HasPrefix(location, "https://") {
		return map[string]any{"type": "image", "uri": location}, nil
	}
	return nil, engine.InvalidRequest(fmt.Sprintf("图片地址 %q 必须是 http(s) URL 或 data URI", location))
}

func videoInputPart(location string) (map[string]any, error) {
	location = strings.TrimSpace(location)
	if strings.HasPrefix(location, "data:video/") {
		meta, data, ok := strings.Cut(location, ",")
		if !ok {
			return nil, engine.InvalidRequest("视频 data URI 格式无效")
		}
		mime := strings.TrimPrefix(meta, "data:")
		if idx := strings.IndexByte(mime, ';'); idx >= 0 {
			mime = mime[:idx]
		}
		return map[string]any{"type": "video", "mime_type": mime, "data": data}, nil
	}
	if strings.HasPrefix(location, "http://") || strings.HasPrefix(location, "https://") {
		return map[string]any{"type": "video", "uri": location}, nil
	}
	return nil, engine.InvalidRequest("源视频必须是 http(s) URL 或 video data URI")
}

func normalizeAspectRatio(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "16:9", "landscape":
		return "16:9"
	case "9:16", "portrait":
		return "9:16"
	}
	return ""
}

func normalizeResolution(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "360p", "720p", "1080p", "4k":
		return strings.ToLower(strings.TrimSpace(value))
	}
	return ""
}

func responseFormatText(payload map[string]any) (seconds, size string) {
	format, _ := payload["response_format"].(map[string]any)
	seconds, _ = format["duration"].(string)
	var ratio, resolution string
	ratio, _ = format["aspect_ratio"].(string)
	resolution, _ = format["resolution"].(string)
	if ratio != "" && resolution != "" {
		size = ratio + " " + resolution
	} else {
		size = firstNonEmpty(ratio, resolution)
	}
	return
}

// PollVideo 查询任务状态。同步提交的任务可能一次就完成；后台任务从 steps 取成品。
func (e *Engine) PollVideo(ctx context.Context, operationID string) (engine.VideoOperation, error) {
	data, err := e.do(ctx, http.MethodGet, "interactions/"+url.PathEscape(operationID), nil)
	if err != nil {
		return engine.VideoOperation{}, err
	}
	op, inlineData, err := parseInteraction(data, operationID)
	if err != nil {
		return engine.VideoOperation{}, err
	}
	e.mu.Lock()
	pending, ok := e.pending[operationID]
	e.mu.Unlock()
	if ok {
		if op.Model == "" {
			op.Model = pending.Model
		}
		if op.Seconds == "" {
			op.Seconds = pending.Seconds
		}
		if op.Size == "" {
			op.Size = pending.Size
		}
	}
	if !op.Done || op.File == nil {
		return op, nil
	}
	// 内嵌视频在轮询时立刻落盘：下载阶段只有文件 ID，不能依赖内存缓存
	// （网关重启后内存就没了）。
	if inlineData != "" {
		if err := e.saveVideo(op.File, inlineData); err != nil {
			return engine.VideoOperation{}, err
		}
	}
	return op, nil
}

// interactionResponse 是 REST 返回的精简结构；具体字段按官方 schema 解析。
type interactionResponse struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	Model   string `json:"model"`
	Created string `json:"created"`
	Steps   []struct {
		Type    string `json:"type"`
		Content []struct {
			Type string `json:"type"`
			MIME string `json:"mime_type"`
			Data string `json:"data"`
			URI  string `json:"uri"`
		} `json:"content"`
	} `json:"steps"`
	Errors []struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"errors"`
}

func parseInteraction(data []byte, operationID string) (engine.VideoOperation, string, error) {
	var resp interactionResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return engine.VideoOperation{}, "", fmt.Errorf("解析 Gemini Interaction 失败: %w", err)
	}
	op := engine.VideoOperation{
		ID:        firstNonEmpty(resp.ID, operationID),
		Model:     resp.Model,
		CreatedAt: time.Now().UTC(),
	}
	if created, err := time.Parse(time.RFC3339, resp.Created); err == nil {
		op.CreatedAt = created
	}
	status := strings.ToLower(strings.TrimSpace(resp.Status))
	switch status {
	case "completed":
		op.Done = true
	case "failed", "cancelled", "incomplete", "requires_action":
		op.Done = true
		msg := "Gemini 视频任务失败"
		if len(resp.Errors) > 0 && resp.Errors[0].Message != "" {
			msg = resp.Errors[0].Message
		}
		op.Error = &engine.VideoError{Code: errorCode(resp.Errors), Message: msg}
		return op, "", nil
	}
	if !op.Done {
		return op, "", nil // in_progress / requires_continuation 等
	}
	for _, step := range resp.Steps {
		if step.Type != "model_output" && step.Type != "" {
			continue
		}
		for _, part := range step.Content {
			if !strings.EqualFold(part.Type, "video") {
				continue
			}
			if strings.TrimSpace(part.Data) != "" {
				op.File = &engine.VideoFile{ID: operationID, Name: operationID + ".mp4", MIME: firstNonEmpty(part.MIME, "video/mp4")}
				return op, part.Data, nil
			}
			if strings.TrimSpace(part.URI) != "" {
				op.File = &engine.VideoFile{ID: part.URI, Name: fileNameFromURL(part.URI), MIME: firstNonEmpty(part.MIME, "video/mp4")}
				return op, "", nil
			}
		}
	}
	op.Done = true
	op.Error = &engine.VideoError{Code: "missing_output", Message: "Gemini 视频任务已完成但没有返回视频内容"}
	return op, "", nil
}

// saveVideo 把 base64 视频写入本地缓存，下载时按 ID 流式读取。
func (e *Engine) saveVideo(file *engine.VideoFile, data64 string) error {
	data, err := base64.StdEncoding.DecodeString(data64)
	if err != nil {
		return fmt.Errorf("解码 Gemini 视频数据失败: %w", err)
	}
	name := safeFileName(file.ID) + ".mp4"
	path := filepath.Join(e.dir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("写入 Gemini 视频缓存失败: %w", err)
	}
	return nil
}

func safeFileName(id string) string {
	replacer := strings.NewReplacer("/", "_", "\\", "_", ":", "_", "?", "_", "*", "_", "\"", "_", "<", "_", ">", "_", "|", "_")
	name := replacer.Replace(strings.TrimSpace(id))
	if name == "" {
		return "video"
	}
	return name
}

func errorCode(errors []struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}) string {
	if len(errors) > 0 {
		return errors[0].Code
	}
	return ""
}

// FetchVideoFile 下载成品：URI 型直接代理下载，inline 型读本地缓存。
func (e *Engine) FetchVideoFile(ctx context.Context, fileID string) (engine.MediaStream, error) {
	fileID = strings.TrimSpace(fileID)
	if fileID == "" {
		return engine.MediaStream{}, errors.New("视频文件 ID 为空")
	}
	if strings.HasPrefix(fileID, "http://") || strings.HasPrefix(fileID, "https://") {
		return e.downloadURI(ctx, fileID)
	}
	path := filepath.Join(e.dir, safeFileName(fileID)+".mp4")
	f, err := os.Open(path)
	if err != nil {
		return engine.MediaStream{}, fmt.Errorf("Gemini 视频缓存不存在（任务可能已过期）: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return engine.MediaStream{}, err
	}
	return engine.MediaStream{Body: f, MIME: "video/mp4", Name: safeFileName(fileID) + ".mp4", Size: info.Size()}, nil
}

func (e *Engine) downloadURI(ctx context.Context, rawURL string) (engine.MediaStream, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return engine.MediaStream{}, err
	}
	if e.key != "" {
		req.Header.Set("X-Goog-Api-Key", e.key)
	} else if e.accessToken != "" {
		req.Header.Set("Authorization", "Bearer "+e.accessToken)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return engine.MediaStream{}, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return engine.MediaStream{}, fmt.Errorf("下载 Gemini 视频失败 HTTP %d", resp.StatusCode)
	}
	mime := resp.Header.Get("Content-Type")
	if mime == "" {
		mime = "video/mp4"
	}
	return engine.MediaStream{Body: resp.Body, MIME: mime, Name: fileNameFromURL(rawURL), Size: resp.ContentLength}, nil
}

// VideoCapabilities 声明 Omni 视频的参数范围。
func (e *Engine) VideoCapabilities(model string) engine.VideoCapabilities {
	if model != "" {
		if _, ok := resolveModel(model); !ok {
			return engine.VideoCapabilities{}
		}
	}
	seconds := make([]int, 0, 13)
	for i := 3; i <= 15; i++ {
		seconds = append(seconds, i)
	}
	return engine.VideoCapabilities{
		Modes:         []string{engine.VideoModeTextToVideo, engine.VideoModeImageToVideo, engine.VideoModeFirstLastFrame, engine.VideoModeExtend},
		Seconds:       seconds,
		AspectRatios:  []string{"16:9", "9:16"},
		Resolutions:   []string{"360p", "720p", "1080p", "4k"},
		MaxImages:     6,
		SupportsAudio: true,
	}
}

func truncate(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 500 {
		return s[:500] + "…"
	}
	return s
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

func fileNameFromURL(rawURL string) string {
	trimmed := rawURL
	if idx := strings.IndexAny(trimmed, "?#"); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	if idx := strings.LastIndex(trimmed, "/"); idx >= 0 {
		trimmed = trimmed[idx+1:]
	}
	if trimmed == "" {
		return "video.mp4"
	}
	return trimmed
}

var _ engine.VideoEngine = (*Engine)(nil)
