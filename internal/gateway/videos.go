package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"web2api/internal/engine"
	aistudio "web2api/internal/engine/aistudio"
	"web2api/internal/provider"
	"web2api/internal/store"
)

// videoCreateRequest 是供应商无关的视频创建请求。创建后通过 GET /v1/videos/{id} 轮询。
//
// 生成方式、档位、画幅与时长都是请求参数，不编码进模型 ID：同一个模型配合不同参数
// 对应上游的不同模型键，由承接的引擎自己翻译。size / duration / aspectRatio /
// image_urls 是旧字段，仍接受，但不再出现在文档里。
type videoCreateRequest struct {
	Model           string          `json:"model"`
	Prompt          string          `json:"prompt"`
	Mode            string          `json:"mode"`
	Quality         string          `json:"quality"`
	Seconds         json.RawMessage `json:"seconds"`
	DurationSeconds int             `json:"duration_seconds"`
	Duration        json.RawMessage `json:"duration"`
	AspectRatio     string          `json:"aspect_ratio"`
	AspectRatioAlt  string          `json:"aspectRatio"`
	Resolution      string          `json:"resolution"`
	Size            string          `json:"size"`
	N               int             `json:"n"`
	Seed            int64           `json:"seed"`
	NegativePrompt  string          `json:"negative_prompt"`
	Audio           *bool           `json:"audio"`
	Video           string          `json:"video"`
	Images          []videoImage    `json:"images"`
	Extra           map[string]any  `json:"extra"`

	// ImageURLs 旧的参考图写法，视为 role=reference。新请求用 Images。
	ImageURLs []string `json:"image_urls,omitempty"`
}

// videoImage 是请求里的一张参考素材。
type videoImage struct {
	URL  string `json:"url"`
	Role string `json:"role,omitempty"`
}

type videoResponse struct {
	ID        string      `json:"id"`
	Object    string      `json:"object"`
	Status    string      `json:"status"`
	Model     string      `json:"model,omitempty"`
	CreatedAt int64       `json:"created_at"`
	Seconds   string      `json:"seconds,omitempty"`
	Size      string      `json:"size,omitempty"`
	Progress  int         `json:"progress"`
	Output    *videoFile  `json:"output,omitempty"`
	Error     *videoError `json:"error,omitempty"`
}

// videoError 是任务失败的原因。
type videoError struct {
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

type videoFile struct {
	FileID string `json:"file_id"`
	MIME   string `json:"mime_type,omitempty"`
	URL    string `json:"url,omitempty"`
}

func (s *Server) handleCreateVideo(w http.ResponseWriter, r *http.Request) {
	var req videoCreateRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON body: "+err.Error(), "invalid_request_error", nil)
		return
	}
	if strings.TrimSpace(req.Model) == "" || strings.TrimSpace(req.Prompt) == "" {
		writeError(w, http.StatusBadRequest, "model and prompt are required", "invalid_request_error", nil)
		return
	}
	if !s.modelAllowed(w, r, req.Model) {
		return
	}
	// 未给时长时保持 0，让引擎沿用模型默认值（Flow 别名自带 4/6/8 秒，
	// AI Studio 引擎在内部仍默认 4 秒）。不要在这里强制写成 4，否则
	// 旧的 8 秒别名会被改成 4 秒。
	seconds := videoCreateSeconds(req)
	if seconds < 0 {
		writeError(w, http.StatusBadRequest, "seconds must be a non-negative integer", "invalid_request_error", nil)
		return
	}
	if videoExtendRequested(req) {
		writeError(w, http.StatusBadRequest, "视频续写（mode=extend / video）暂未支持", "invalid_request_error", "unsupported_parameter")
		return
	}
	mode := videoCreateMode(req)
	aspect := videoCreateAspect(req)
	// 用户 Key：视频没有 Token 用量，按「秒 × 每秒金额（微元）」在创建成功后扣费；未配置单价时不开放。
	var videoPriceMicros int64
	if info, ok := keyInfoFrom(r); ok && info.UserID > 0 {
		settings, err := s.st.GetPlatformSettings()
		if err != nil || settings.VideoPriceMicrosPerSecond <= 0 {
			writeError(w, http.StatusForbidden, "Video generation is not enabled for user API keys (视频接口未对用户 Key 开放).",
				"permission_error", "endpoint_not_allowed")
			return
		}
		videoPriceMicros = settings.VideoPriceMicrosPerSecond
	}
	start := time.Now()
	operation, err := s.mgr.GenerateVideo(r.Context(), engine.VideoRequest{
		Model: req.Model, Prompt: req.Prompt, Count: videoCreateCount(req),
		Mode: mode, Quality: strings.TrimSpace(req.Quality),
		AspectRatio: aspect, DurationSeconds: seconds,
		Resolution: req.Resolution, Size: req.Size,
		Images: videoCreateImages(req), ImageURLs: append([]string(nil), req.ImageURLs...),
		Video: strings.TrimSpace(req.Video), NegativePrompt: strings.TrimSpace(req.NegativePrompt),
		Seed: req.Seed, Audio: req.Audio, Extra: req.Extra,
	})
	if err != nil {
		s.logger.Printf("[video] 创建失败 model=%q: %v", req.Model, err)
		writeVideoError(w, err)
		return
	}
	if videoPriceMicros > 0 {
		info, _ := keyInfoFrom(r)
		billSeconds := videoBillSeconds(seconds, operation.Seconds)
		if _, err := s.st.RecordRequest(store.UsageRecord{
			KeyID: info.ID, APIKey: s.currentKey(r), Engine: s.mgr.EngineForModel(req.Model), Model: req.Model, Endpoint: "/v1/videos",
			Success: true, FixedCostMicros: int64(billSeconds) * videoPriceMicros, LatencyMs: time.Since(start).Milliseconds(),
		}); err != nil {
			s.logger.Printf("[video] 记录视频扣费失败 model=%q: %v", req.Model, err)
		}
	}
	writeJSON(w, http.StatusAccepted, newVideoResponse(operation, req.Model, time.Now()))
}

func (s *Server) handleGetVideo(w http.ResponseWriter, r *http.Request) {
	operationID := strings.TrimSpace(r.PathValue("id"))
	if operationID == "" {
		writeError(w, http.StatusBadRequest, "video id is required", "invalid_request_error", nil)
		return
	}
	operation, err := s.mgr.GetGenerateVideoOperation(r.Context(), operationID)
	if err != nil {
		writeVideoError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, newVideoResponse(operation, operation.Model, operation.CreatedAt))
}

func (s *Server) handleVideoContent(w http.ResponseWriter, r *http.Request) {
	operationID := strings.TrimSpace(r.PathValue("id"))
	if operationID == "" {
		writeError(w, http.StatusBadRequest, "video id is required", "invalid_request_error", nil)
		return
	}
	operation, err := s.mgr.GetGenerateVideoOperation(r.Context(), operationID)
	if err != nil {
		writeVideoError(w, err)
		return
	}
	if !operation.Done || operation.File == nil {
		writeError(w, http.StatusConflict, "video is not completed yet", "operation_in_progress", nil)
		return
	}
	media, err := s.mgr.DownloadVideoFile(r.Context(), operation.File.ID)
	if err != nil {
		writeVideoError(w, err)
		return
	}
	defer media.Body.Close()
	mime := strings.TrimSpace(media.MIME)
	if mime == "" {
		mime = "video/mp4"
	}
	w.Header().Set("Content-Type", mime)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.mp4"`, operationID))
	if media.Size > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(media.Size, 10))
	}
	_, _ = io.Copy(w, media.Body)
}

// writeVideoError 保留额度错误的公开状态，支持账户池包装或合并的错误。
// 模型不存在 / 已下架 / 端点不匹配与对话入口同一套状态码：这类是请求本身的问题，
// 不能包装成 502 让调用方当临时故障重试。
func writeVideoError(w http.ResponseWriter, err error) {
	var statusError interface{ HTTPStatus() int }
	if errors.As(err, &statusError) && statusError.HTTPStatus() == http.StatusTooManyRequests {
		writeError(w, http.StatusTooManyRequests, err.Error(), "rate_limit_error", "rate_limit_exceeded")
		return
	}
	if errors.Is(err, engine.ErrInvalidRequest) || errors.Is(err, aistudio.ErrInvalidArgument) {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", nil)
		return
	}
	switch {
	case provider.IsModelDisabled(err):
		writeError(w, http.StatusNotFound, err.Error(), "invalid_request_error", "model_unavailable")
	case provider.IsModelNotFound(err):
		writeError(w, http.StatusNotFound, err.Error(), "invalid_request_error", "model_not_found")
	case provider.IsUnsupportedEndpoint(err):
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", "unsupported_endpoint")
	default:
		writeError(w, http.StatusBadGateway, err.Error(), "api_error", nil)
	}
}

// newVideoResponse 把引擎的任务快照转成对外响应。
func newVideoResponse(operation engine.VideoOperation, model string, created time.Time) videoResponse {
	progress := operation.Progress
	if progress < 0 {
		progress = 0
	} else if progress > 100 {
		progress = 100
	}
	resp := videoResponse{
		ID: operation.ID, Object: "video", Status: videoStatus(operation),
		Model: model, CreatedAt: created.Unix(), Seconds: operation.Seconds, Size: operation.Size,
		Progress: progress,
	}
	if operation.File != nil {
		resp.Output = &videoFile{FileID: operation.File.ID, MIME: operation.File.MIME,
			URL: "/v1/videos/" + operation.ID + "/content"}
	}
	if operation.Error != nil && strings.TrimSpace(operation.Error.Message) != "" {
		resp.Error = &videoError{Code: operation.Error.Code, Message: operation.Error.Message}
	}
	if resp.Status == "failed" && resp.Error == nil {
		resp.Error = &videoError{Message: "视频生成失败，上游未说明原因"}
	}
	return resp
}

// videoExtendRequested 判断请求是否要求续写。当前没有内置引擎真正消费源视频，
// 必须在路由前拒绝，不能静默按文生视频处理。
func videoExtendRequested(req videoCreateRequest) bool {
	return videoCreateMode(req) == engine.VideoModeExtend || strings.TrimSpace(req.Video) != ""
}

// videoCreateCount 解析结果数量，缺省 1。
func videoCreateCount(req videoCreateRequest) int {
	if req.N > 0 {
		return req.N
	}
	return 1
}

// videoCreateMode 规范化生成方式。空值保持空，由引擎按有没有参考素材判断。
func videoCreateMode(req videoCreateRequest) string {
	switch strings.ToLower(strings.TrimSpace(req.Mode)) {
	case "", engine.VideoModeTextToVideo:
		if req.Mode == "" {
			return ""
		}
		return engine.VideoModeTextToVideo
	case engine.VideoModeImageToVideo, "i2v":
		return engine.VideoModeImageToVideo
	case engine.VideoModeFirstLastFrame, "flf":
		return engine.VideoModeFirstLastFrame
	case engine.VideoModeExtend:
		return engine.VideoModeExtend
	default:
		return strings.ToLower(strings.TrimSpace(req.Mode))
	}
}

// videoCreateImages 把请求里的参考素材转成引擎的中立类型。
func videoCreateImages(req videoCreateRequest) []engine.VideoImage {
	if len(req.Images) == 0 {
		return nil
	}
	out := make([]engine.VideoImage, 0, len(req.Images))
	for _, image := range req.Images {
		out = append(out, engine.VideoImage{URL: strings.TrimSpace(image.URL), Role: strings.TrimSpace(image.Role)})
	}
	return out
}

func videoStatus(operation engine.VideoOperation) string {
	if operation.Done && operation.File != nil {
		return "completed"
	}
	if operation.Done {
		return "failed"
	}
	return "in_progress"
}

func rawInt(raw json.RawMessage) int {
	if len(raw) == 0 || string(raw) == "null" {
		return 0
	}
	var n int
	if json.Unmarshal(raw, &n) == nil {
		return n
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return parseSecondsText(text)
	}
	return 0
}

// videoCreateSeconds 解析请求时长：duration_seconds 优先于 seconds，再退到 duration。
// 未给时返回 0，表示沿用模型默认值。接受整数、整数文本，以及 "8s" 这种写法。
func videoCreateSeconds(req videoCreateRequest) int {
	if req.DurationSeconds != 0 {
		return req.DurationSeconds
	}
	if len(req.Seconds) > 0 && string(req.Seconds) != "null" {
		if seconds := rawDurationSeconds(req.Seconds); seconds != 0 {
			return seconds
		}
	}
	return rawDurationSeconds(req.Duration)
}

// videoCreateAspect 兼容 aspect_ratio 与 camelCase 的 aspectRatio。
func videoCreateAspect(req videoCreateRequest) string {
	if aspect := strings.TrimSpace(req.AspectRatio); aspect != "" {
		return aspect
	}
	return strings.TrimSpace(req.AspectRatioAlt)
}

// videoBillSeconds 优先用请求里明确给出的时长；否则用引擎回写的实际时长。
func videoBillSeconds(requested int, resolved string) int {
	if requested > 0 {
		return requested
	}
	if n := parseSecondsText(resolved); n > 0 {
		return n
	}
	return 4
}

func rawDurationSeconds(raw json.RawMessage) int {
	if n := rawInt(raw); n != 0 {
		return n
	}
	if len(raw) == 0 || string(raw) == "null" {
		return 0
	}
	var text string
	if json.Unmarshal(raw, &text) != nil {
		return 0
	}
	return parseSecondsText(text)
}

func parseSecondsText(text string) int {
	text = strings.TrimSpace(strings.ToLower(text))
	text = strings.TrimSuffix(text, "sec")
	text = strings.TrimSuffix(text, "s")
	text = strings.TrimSpace(text)
	n, _ := strconv.Atoi(text)
	return n
}
