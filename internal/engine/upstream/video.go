// video.go 第三方 OpenAI 兼容上游的视频长任务适配。
//
// 第三方视频供应商（sora、kling 之类）与 AI Studio / Flow 的原生协议不同，
// 但对网关来说只有三件事：提交任务、轮询状态、下载成品。OpenAI 生态的
// 视频接口已经形成事实标准（POST /v1/videos → GET /v1/videos/{id}），
// 这里按这个形状适配，各家供应商的字段名差异用「多种写法都认」的方式兜住。
//
// 协议形状（OpenAI 视频接口 v1）：
//
//	POST /v1/videos            {"model":"sora-2","prompt":"...","seconds":8,"size":"1280x720"}
//	→ {"id":"video_123","status":"queued","created_at":1700000000}
//	GET  /v1/videos/video_123  → {"id":"video_123","status":"completed","progress":100}
//	GET  /v1/videos/video_123/content → 二进制成品
//
// 状态取值各家略有出入：queued / in_progress / running / processing 是进行中，
// completed / succeeded / success 是完成，failed / error / cancelled 是失败。
package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"web2api/internal/engine"
)

// VideoRequest 是第三方视频提交参数（上游协议的输入）。
//
// 与 engine.VideoRequest 分开：引擎层的中立类型是网关内部约定，
// 这里的是「发给上游的形状」，两者不同时改时不会互相牵连。
type VideoRequest struct {
	Model           string
	Prompt          string
	Count           int
	AspectRatio     string
	DurationSeconds int
	Resolution      string
	Size            string
	ImageURLs       []string
}

// SubmitVideo 提交视频长任务，返回上游的任务 ID。
func (o *OpenAI) SubmitVideo(ctx context.Context, request VideoRequest) (engine.VideoOperation, error) {
	// MiniMax H3 视频已迁移到自有 /v2 协议，OpenAI 风格 /v1/videos 会被上游拒收。
	if isMiniMaxNativeVideo(o.baseURL, request.Model) {
		return o.submitMiniMaxVideo(ctx, request)
	}
	payload := map[string]any{
		"model":  request.Model,
		"prompt": request.Prompt,
	}
	if request.Count > 0 {
		payload["n"] = request.Count
	}
	// 时长：秒数写 seconds，同时写 duration（部分上游认 duration）。
	if request.DurationSeconds > 0 {
		payload["seconds"] = request.DurationSeconds
		payload["duration"] = request.DurationSeconds
	}
	// 画幅与尺寸：尺寸优先（各家认的字段不同，两个都带上更保险）。
	if size := videoSize(request); size != "" {
		payload["size"] = size
	}
	if ratio := strings.TrimSpace(request.AspectRatio); ratio != "" {
		payload["aspect_ratio"] = ratio
	}
	if res := strings.TrimSpace(request.Resolution); res != "" {
		payload["resolution"] = res
	}
	// 参考图：OpenAI 生态用 input_reference（URL 或 data URI）。
	if refs := videoInputReferences(request.ImageURLs); len(refs) > 0 {
		payload["input_reference"] = refs[0]
		payload["input_references"] = refs
	}

	data, status, err := o.do(ctx, http.MethodPost, "/v1/videos", payload)
	if err != nil {
		o.MarkDown(err)
		return engine.VideoOperation{}, err
	}
	if status != http.StatusOK && status != http.StatusCreated && status != http.StatusAccepted {
		o.MarkDown(fmt.Errorf("上游 /v1/videos 返回 HTTP %d", status))
		return engine.VideoOperation{}, fmt.Errorf("上游返回 HTTP %d: %s", status, truncate(data))
	}
	op, err := parseVideoOperation(data)
	if err != nil {
		return engine.VideoOperation{}, err
	}
	if op.ID == "" {
		return engine.VideoOperation{}, errors.New("上游 /v1/videos 响应没有任务 ID")
	}
	op.Model = request.Model
	o.MarkReady()
	return op, nil
}

// PollVideo 查询任务状态。
func (o *OpenAI) PollVideo(ctx context.Context, operationID string) (engine.VideoOperation, error) {
	return o.PollVideoForModel(ctx, operationID, "")
}

// PollVideoForModel 查询任务状态；model 仅用于识别需要原生协议的上游。
func (o *OpenAI) PollVideoForModel(ctx context.Context, operationID, model string) (engine.VideoOperation, error) {
	if isMiniMaxNativeVideo(o.baseURL, model) && strings.HasPrefix(operationID, minimaxTaskPrefix) {
		return o.pollMiniMaxVideo(ctx, strings.TrimPrefix(operationID, minimaxTaskPrefix))
	}
	data, status, err := o.do(ctx, http.MethodGet, "/v1/videos/"+operationID, nil)
	if err != nil {
		o.MarkDown(err)
		return engine.VideoOperation{}, err
	}
	if status != http.StatusOK {
		return engine.VideoOperation{}, fmt.Errorf("上游返回 HTTP %d: %s", status, truncate(data))
	}
	op, err := parseVideoOperation(data)
	if err != nil {
		return engine.VideoOperation{}, err
	}
	op.ID = firstNonEmpty(op.ID, operationID)
	return op, nil
}

// FetchVideoFile 下载成品文件。
//
// 上游的下载地址有两种写法：响应里给绝对 URL，或只给文件 ID、由
// /v1/videos/{id}/content 决定内容。两种都支持：给了 URL 就直接下，
// 只给 ID 就走 content 端点。
func (o *OpenAI) FetchVideoFile(ctx context.Context, fileID string) (engine.MediaStream, error) {
	return o.FetchVideoFileForModel(ctx, fileID, "")
}

// FetchVideoFileForModel 下载成品文件；model 仅用于识别需要原生协议的上游。
func (o *OpenAI) FetchVideoFileForModel(ctx context.Context, fileID, model string) (engine.MediaStream, error) {
	fileID = strings.TrimSpace(fileID)
	if fileID == "" {
		return engine.MediaStream{}, errors.New("视频文件 ID 为空")
	}
	if strings.HasPrefix(fileID, "http://") || strings.HasPrefix(fileID, "https://") {
		return o.download(ctx, fileID)
	}
	if isMiniMaxNativeVideo(o.baseURL, model) && strings.HasPrefix(fileID, minimaxTaskPrefix) {
		op, err := o.pollMiniMaxVideo(ctx, strings.TrimPrefix(fileID, minimaxTaskPrefix))
		if err != nil {
			return engine.MediaStream{}, err
		}
		if !op.Done || op.File == nil {
			return engine.MediaStream{}, errors.New("MiniMax 视频任务尚未生成成品")
		}
		return o.download(ctx, op.File.ID)
	}
	return o.download(ctx, o.endpoint("/v1/videos/"+fileID+"/content"))
}

// download 取回二进制内容。
func (o *OpenAI) download(ctx context.Context, url string) (engine.MediaStream, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return engine.MediaStream{}, err
	}
	if o.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+o.apiKey)
	}
	resp, err := o.http.Do(req)
	if err != nil {
		o.MarkDown(err)
		return engine.MediaStream{}, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return engine.MediaStream{}, fmt.Errorf("上游返回 HTTP %d: %s", resp.StatusCode, truncate(data))
	}
	mime := resp.Header.Get("Content-Type")
	if mime == "" {
		mime = "video/mp4"
	}
	return engine.MediaStream{
		Body: resp.Body, // 调用方负责关闭；不能在 defer 里提前关掉。
		MIME: mime,
		Name: fileNameFromURL(url),
		Size: resp.ContentLength,
	}, nil
}

// parseVideoOperation 解析任务状态响应。
//
// 各家字段名不一：id / task_id / video_id，status / state，
// error_message / failure_reason。逐个认，认不出就按「有成品 URL 即完成」判断。
func parseVideoOperation(data []byte) (engine.VideoOperation, error) {
	var resp struct {
		ID       string `json:"id"`
		TaskID   string `json:"task_id"`
		VideoID  string `json:"video_id"`
		Object   string `json:"object"`
		Status   string `json:"status"`
		State    string `json:"state"`
		Model    string `json:"model"`
		Progress int    `json:"progress"`
		Seconds  any    `json:"seconds"`
		Size     string `json:"size"`
		Created  int64  `json:"created_at"`
		// 成品：有的上游在状态里直接给 URL。
		URL       string `json:"url"`
		VideoURL  string `json:"video_url"`
		OutputURL string `json:"output_url"`
		// 错误信息。
		Error        any    `json:"error"`
		ErrorMessage string `json:"error_message"`
		Failure      string `json:"failure_reason"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return engine.VideoOperation{}, fmt.Errorf("解析上游视频响应失败: %w", err)
	}
	op := engine.VideoOperation{
		ID:        firstNonEmpty(resp.ID, resp.TaskID, resp.VideoID),
		Model:     resp.Model,
		Size:      resp.Size,
		Progress:  resp.Progress,
		CreatedAt: time.Unix(resp.Created, 0).UTC(),
	}
	if op.CreatedAt.Unix() <= 0 {
		op.CreatedAt = time.Now().UTC()
	}
	op.Seconds = videoSecondsText(resp.Seconds)
	state := strings.ToLower(firstNonEmpty(resp.Status, resp.State))
	switch {
	// 任务失败是状态，不是轮询出错：返回的 Go error 会被网关
	// 写成 502，调用方就看不到 status=failed 与失败原因。
	case videoStateFailed(state):
		op.Done = true
		msg := firstNonEmpty(resp.ErrorMessage, resp.Failure)
		if msg == "" {
			msg = videoErrorText(resp.Error)
		}
		if msg == "" {
			msg = "上游未说明失败原因"
		}
		op.Error = &engine.VideoError{Code: videoErrorCode(resp.Error), Message: msg}
	case videoStateCompleted(state):
		op.Done = true
	default:
		// 状态缺失或未知：只认「明确带成品 URL」为完成，避免把在跑的任务
		// 误报成完成（调用方会立刻去下载，拿到 404）。
		if firstNonEmpty(resp.URL, resp.VideoURL, resp.OutputURL) != "" {
			op.Done = true
		}
	}
	if op.Done {
		if url := firstNonEmpty(resp.URL, resp.VideoURL, resp.OutputURL); url != "" {
			op.File = &engine.VideoFile{ID: url, Name: fileNameFromURL(url), MIME: "video/mp4"}
		}
	}
	return op, nil
}

// videoStateCompleted 判断状态是否表示完成。
func videoStateCompleted(state string) bool {
	switch state {
	case "completed", "complete", "succeeded", "success", "succeed", "done":
		return true
	}
	return false
}

// videoStateFailed 判断状态是否表示失败。
func videoStateFailed(state string) bool {
	switch state {
	case "failed", "fail", "error", "cancelled", "canceled", "rejected", "expired":
		return true
	}
	return false
}

// videoErrorText 从上游的 error 字段里取出文字说明。
func videoErrorText(raw any) string {
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v)
	case map[string]any:
		if msg, ok := v["message"].(string); ok {
			return strings.TrimSpace(msg)
		}
	}
	return ""
}

// videoErrorCode 从上游的 error 对象里取机器可读的错误码（如 content_policy）。
// 上游没有给（字符串、或没有 code 键）时返回空，响应里就不出现这个字段。
func videoErrorCode(raw any) string {
	object, ok := raw.(map[string]any)
	if !ok {
		return ""
	}
	code, _ := object["code"].(string)
	return strings.TrimSpace(code)
}

// videoSecondsText 把上游的时长字段统一成文案。
func videoSecondsText(raw any) string {
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		return fmt.Sprintf("%g", v)
	case int:
		return fmt.Sprintf("%d", v)
	}
	return ""
}

// videoSize 算出发给上游的尺寸字段。
//
// 优先用调用方给的尺寸（1280x720 这类）；只给了画幅时按画幅推出常见尺寸：
// 上游多半只认固定的几档尺寸，直接给比例十有八九被拒。
func videoSize(request VideoRequest) string {
	if size := strings.TrimSpace(request.Size); size != "" {
		return size
	}
	switch strings.TrimSpace(request.AspectRatio) {
	case "16:9":
		return "1280x720"
	case "9:16":
		return "720x1280"
	case "1:1":
		return "1024x1024"
	}
	return ""
}

// MiniMax H3 视频走自有 /v2 协议。MiniMax 的 API Key 属于 api.minimax.io，
// 其他 OpenAI 兼容上游即使模型名撞车也不能误判成 MiniMax。
const minimaxTaskPrefix = "minimax:"

var minimaxVideoModels = map[string]bool{
	"MiniMax-H3":           true,
	"MiniMax-H3-Highspeed": true,
	"MiniMax-H3-Lite":      true,
	"MiniMax-H3-Max":       true,
}

func isMiniMaxNativeVideo(baseURL, model string) bool {
	parsed, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
	if host != "minimax.io" && !strings.HasSuffix(host, ".minimax.io") &&
		host != "minimaxi.com" && !strings.HasSuffix(host, ".minimaxi.com") {
		return false
	}
	model = strings.TrimSpace(model)
	for id := range minimaxVideoModels {
		if strings.EqualFold(id, model) {
			return true
		}
	}
	return false
}

// minimaxVideoRatio 把网关的画幅字段归一到 MiniMax 允许的取值。
// 未指定时按 MiniMax 文生视频默认 16:9；4:3/3:4/21:9 原样保留。
func minimaxVideoRatio(ratio string) string {
	switch strings.ToLower(strings.TrimSpace(ratio)) {
	case "landscape":
		return "16:9"
	case "portrait":
		return "9:16"
	case "square":
		return "1:1"
	case "4:3", "1:1", "3:4", "9:16", "21:9":
		return strings.ToLower(strings.TrimSpace(ratio))
	default:
		return "16:9"
	}
}

// minimaxVideoResolution 把 OpenAI 风格分辨率归一到 MiniMax 档位。
// MiniMax 接受 768P/1080P/2K/4K（大小写不敏感）。
func minimaxVideoResolution(resolution, size string) string {
	if r := minimaxResolutionValue(resolution); r != "" {
		return r
	}
	if r := minimaxResolutionValue(size); r != "" {
		return r
	}
	return "768P"
}

// minimaxResolutionValue 解析 MiniMax 的分辨率档位或宽x高文本。
func minimaxResolutionValue(value string) string {
	r := strings.ToUpper(strings.TrimSpace(value))
	switch r {
	case "768P", "1080P", "2K", "4K":
		return r
	}
	normalized := strings.NewReplacer("×", "x", "Ｘ", "x").Replace(value)
	if idx := strings.LastIndexAny(normalized, "xX"); idx >= 0 {
		width, widthErr := strconv.Atoi(strings.TrimSpace(normalized[:idx]))
		height, heightErr := strconv.Atoi(strings.TrimSpace(normalized[idx+1:]))
		if widthErr == nil && heightErr == nil && width > 0 && height > 0 {
			switch {
			case height > 1600:
				return "4K"
			case height > 1200:
				return "2K"
			case height > 900:
				return "1080P"
			default:
				return "768P"
			}
		}
	}
	return ""
}

// submitMiniMaxVideo 提交 MiniMax 原生视频任务。
func (o *OpenAI) submitMiniMaxVideo(ctx context.Context, request VideoRequest) (engine.VideoOperation, error) {
	duration := request.DurationSeconds
	if duration <= 0 {
		duration = 5 // MiniMax H3 各型号最小 5 秒。
	}
	payload := map[string]any{
		"model": request.Model,
		"content": []map[string]any{
			{"type": "text", "text": request.Prompt},
		},
		"duration":   duration,
		"resolution": minimaxVideoResolution(request.Resolution, request.Size),
		"ratio":      minimaxVideoRatio(request.AspectRatio),
	}
	if refs := videoInputReferences(request.ImageURLs); len(refs) > 0 {
		payload["first_frame_image"] = refs[0]
	}

	data, status, err := o.do(ctx, http.MethodPost, "/v2/video_generation", payload)
	if err != nil {
		o.MarkDown(err)
		return engine.VideoOperation{}, err
	}
	if status != http.StatusOK && status != http.StatusCreated && status != http.StatusAccepted {
		o.MarkDown(fmt.Errorf("MiniMax /v2/video_generation 返回 HTTP %d", status))
		return engine.VideoOperation{}, fmt.Errorf("MiniMax 视频提交失败 HTTP %d: %s", status, truncate(data))
	}
	// 正常响应：{"task_id":"..."}；错误响应则在 base_resp / error 里。
	var submit struct {
		TaskID   string `json:"task_id"`
		BaseResp struct {
			StatusCode int    `json:"status_code"`
			StatusMsg  string `json:"status_msg"`
		} `json:"base_resp"`
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &submit); err != nil {
		return engine.VideoOperation{}, fmt.Errorf("解析 MiniMax 视频提交响应失败: %w", err)
	}
	if submit.BaseResp.StatusCode != 0 {
		msg := firstNonEmpty(submit.BaseResp.StatusMsg, submit.Error.Message, truncate(data))
		return engine.VideoOperation{}, fmt.Errorf(
			"MiniMax 视频提交失败（base_resp.status_code=%d）: %s",
			submit.BaseResp.StatusCode, msg)
	}
	if submit.TaskID == "" {
		msg := firstNonEmpty(submit.BaseResp.StatusMsg, submit.Error.Message)
		if msg == "" {
			msg = truncate(data)
		}
		return engine.VideoOperation{}, fmt.Errorf("MiniMax 视频提交失败: %s", msg)
	}
	o.MarkReady()
	return engine.VideoOperation{
		ID:        minimaxTaskPrefix + submit.TaskID,
		Model:     request.Model,
		Seconds:   fmt.Sprintf("%d", duration),
		Size:      minimaxVideoResolution(request.Resolution, request.Size),
		CreatedAt: time.Now().UTC(),
	}, nil
}

// pollMiniMaxVideo 查询 MiniMax 原生视频任务状态。
func (o *OpenAI) pollMiniMaxVideo(ctx context.Context, taskID string) (engine.VideoOperation, error) {
	data, status, err := o.do(ctx, http.MethodGet, "/v2/query/video_generation/"+taskID, nil)
	if err != nil {
		o.MarkDown(err)
		return engine.VideoOperation{}, err
	}
	if status != http.StatusOK {
		return engine.VideoOperation{}, fmt.Errorf("MiniMax 查询任务失败 HTTP %d: %s", status, truncate(data))
	}
	// 响应形如：
	// {"task":{"id":"...", "status":"succeeded", "content":{"url":"https://...mp4"},
	//          "resolution":"768P", "duration":5, "created_at":...}}
	var resp struct {
		Task struct {
			ID         string `json:"id"`
			Model      string `json:"model"`
			Status     string `json:"status"`
			CreatedAt  int64  `json:"created_at"`
			Resolution string `json:"resolution"`
			Duration   any    `json:"duration"`
			Content    struct {
				URL string `json:"url"`
			} `json:"content"`
		} `json:"task"`
		BaseResp struct {
			StatusCode int    `json:"status_code"`
			StatusMsg  string `json:"status_msg"`
		} `json:"base_resp"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return engine.VideoOperation{}, fmt.Errorf("解析 MiniMax 视频任务失败: %w", err)
	}
	if resp.BaseResp.StatusCode != 0 {
		msg := firstNonEmpty(resp.BaseResp.StatusMsg, truncate(data))
		return engine.VideoOperation{}, fmt.Errorf(
			"MiniMax 查询任务失败（base_resp.status_code=%d）: %s",
			resp.BaseResp.StatusCode, msg)
	}
	op := engine.VideoOperation{
		ID:        minimaxTaskPrefix + firstNonEmpty(resp.Task.ID, taskID),
		Model:     resp.Task.Model,
		Seconds:   videoSecondsText(resp.Task.Duration),
		Size:      resp.Task.Resolution,
		CreatedAt: time.Unix(resp.Task.CreatedAt, 0).UTC(),
	}
	if op.CreatedAt.Unix() <= 0 {
		op.CreatedAt = time.Now().UTC()
	}
	state := strings.ToLower(resp.Task.Status)
	switch state {
	case "succeeded", "success", "completed", "complete", "done":
		op.Done = true
		if url := strings.TrimSpace(resp.Task.Content.URL); url != "" {
			op.File = &engine.VideoFile{ID: url, Name: fileNameFromURL(url), MIME: "video/mp4"}
		} else {
			op.Error = &engine.VideoError{
				Code:    "missing_output",
				Message: "MiniMax 视频任务成功但未返回视频地址",
			}
		}
	case "failed", "fail", "error", "cancelled", "canceled", "rejected", "expired":
		// 同 parseVideoOperation：失败写进任务对象，不当成轮询错误返回。
		op.Done = true
		msg := firstNonEmpty(resp.BaseResp.StatusMsg, state)
		op.Error = &engine.VideoError{Message: msg}
	}
	return op, nil
}

// videoInputReferences 收集参考图：上游多半只认 data URI 或公开 URL，
// 网关这边原样透传，不做下载（避免网关替上游拉图）。
func videoInputReferences(urls []string) []string {
	out := make([]string, 0, len(urls))
	for _, u := range urls {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		out = append(out, u)
	}
	return out
}

// fileNameFromURL 从下载 URL 里取文件名。
func fileNameFromURL(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	trimmed := rawURL
	if idx := strings.IndexAny(trimmed, "?#"); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	if idx := strings.LastIndex(trimmed, "/"); idx >= 0 {
		trimmed = trimmed[idx+1:]
	}
	return trimmed
}

// firstNonEmpty 返回第一个非空字符串。
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
