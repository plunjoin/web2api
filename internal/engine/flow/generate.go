package flow

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"web2api/internal/engine"
	"web2api/internal/model"
)

// generationImage 是一次图片生成的中间结果。
type generationImage struct {
	ID  string
	URL string
}

// generateImage 完成一次 Flow 文生图（含可选的 2K/4K 放大）。
func (e *Engine) generateImage(ctx context.Context, account *flowAccount, item imageModel, req model.ChatRequest) (*model.ChatResult, error) {
	prompt := chatPrompt(req)
	if prompt == "" {
		return nil, errors.New("flow: 缺少用户提示词")
	}
	aspect, err := imageAspectFromModel(item)
	if err != nil {
		return nil, err
	}
	if err := applyImageRequest(&req, &item, &aspect); err != nil {
		return nil, err
	}

	boot, cookies, err := e.withSession(ctx, account, actionImageGeneration)
	if err != nil {
		return nil, err
	}
	payload, err := account.client.Call(ctx, boot, rpcImageGenerate,
		imageGenerationArgument(boot.ProjectID, prompt, item.ModelName, aspect, recaptchaToken(account), boot.SessionID, nil),
		cookies, "/project/"+boot.ProjectID)
	if err != nil {
		return nil, e.handleGenerationError(account, err)
	}
	images := parseImagePayload(payload)
	if len(images) == 0 {
		return nil, errors.New("flow: 图片生成响应没有可下载的图片")
	}

	// reCAPTCHA token 一次请求只能用一次。4K/2K 会先出图再走 SPrCad 放大，
	// 若复用出图时的 token，上游会返回 PUBLIC_ERROR_UNUSUAL_ACTIVITY。
	if item.Upsample != "" {
		if err := e.applyCaptcha(ctx, account, actionImageGeneration); err != nil {
			return nil, err
		}
		token := recaptchaToken(account)
		upsampled, upErr := account.client.Call(ctx, boot, rpcImageUpsample,
			[]any{strings.TrimRight(images[0].ID, "/"), upsampleResolution(item.Upsample), projectContext(boot.ProjectID, token)},
			cookies, "/project/"+boot.ProjectID)
		if upErr != nil {
			return nil, e.handleGenerationError(account, upErr)
		}
		if next := parseImagePayload(upsampled); len(next) > 0 {
			images = next
		} else if mediaURL := findContentURL(upsampled, "image"); mediaURL != "" {
			images[0] = generationImage{URL: mediaURL}
		} else if encoded := findBase64Payload(upsampled); encoded != "" {
			data, decodeErr := base64.StdEncoding.DecodeString(encoded)
			if decodeErr != nil {
				return nil, fmt.Errorf("flow: 图片放大结果解码失败: %w", decodeErr)
			}
			return &model.ChatResult{Text: "data:image/png;base64," + base64.StdEncoding.EncodeToString(data), Engine: e.name, Model: req.Model, ActualModel: item.ID}, nil
		}
	}

	image := images[0]
	if image.URL == "" && image.ID != "" {
		mediaPayload, mediaErr := account.client.Call(ctx, boot, rpcGetMedia,
			[]any{image.ID}, cookies, "/project/"+boot.ProjectID+"/edit/"+image.ID)
		if mediaErr != nil {
			return nil, e.handleGenerationError(account, mediaErr)
		}
		image.URL = findContentURL(mediaPayload, "image")
	}
	if image.URL == "" {
		return nil, errors.New("flow: 图片响应没有下载地址")
	}
	data, mimeType, err := e.fetchMediaBytes(ctx, account, image.URL)
	if err != nil {
		return nil, err
	}
	encoded := base64.StdEncoding.EncodeToString(data)
	if mimeType == "" {
		mimeType = "image/png"
	}
	return &model.ChatResult{
		Text:        "data:" + mimeType + ";base64," + encoded,
		Engine:      e.name,
		Model:       req.Model,
		ActualModel: item.ID,
		Usage:       imageUsage(prompt),
	}, nil
}

// imageUsage 返回图片生成这次请求的用量。
//
// 产出是图片不是文本：上游不返回 Token 数，完成数记 0，否则网关会拿
// base64 图片的长度当文本估算（一张 1MB 的图能估出几十万 Token，按文本
// 单价扣费）。提示词 Token 用粗略估算并标记 Estimated。
func imageUsage(prompt string) *model.TokenUsage {
	runes := 0
	for range prompt {
		runes++
	}
	return &model.TokenUsage{
		PromptTokens: int64((runes + 3) / 4),
		TotalTokens:  int64((runes + 3) / 4),
		Estimated:    true,
	}
}

// recaptchaToken 读取当前账号会话里的 token；导出给视频路径共用。
func recaptchaToken(account *flowAccount) string {
	account.mu.Lock()
	defer account.mu.Unlock()
	return account.recaptcha
}

// handleGenerationError 把上游风控错误转成账号冷却。
func (e *Engine) handleGenerationError(account *flowAccount, err error) error {
	code := ""
	var rpcErr *RPCError
	if errors.As(err, &rpcErr) {
		code = rpcErr.ErrorCode()
	}
	switch {
	case strings.Contains(code, "UNUSUAL_ACTIVITY"), strings.Contains(err.Error(), "UNUSUAL_ACTIVITY"):
		e.markCooldown(account, "Flow 风控：reCAPTCHA 环境不一致", 5*time.Minute)
	case strings.Contains(code, "MODEL_ACCESS_DENIED"):
		e.markCooldown(account, "Flow 账号无该模型权限", time.Hour)
	case strings.Contains(code, "RATE"), strings.Contains(code, "QUOTA"):
		e.markCooldown(account, "Flow 额度或限流", 15*time.Minute)
	}
	e.setErr(err)
	return err
}

// imageAspectFromModel 从目录条目取宽高比（模型 ID 与上游枚举解耦）。
func imageAspectFromModel(item imageModel) (int, error) {
	return imageAspectRatio(item.AspectRatio)
}

// applyImageRequest 用请求参数覆盖模型的默认宽高比和分辨率。
//
// 画幅与分辨率是彼此独立的参数，不再靠切换目录条目实现。
// 显式的 1K/2K/4K（大小写均可）优先生效：1K 表示不放大（基础输出），
// 即使请求的是带 -2k/-4k 后缀的旧别名（olai 常在这类 ID 上仍传 imageSize=1K）。
// 未给分辨率时，沿用别名 ID 自带的默认放大设置。
func applyImageRequest(req *model.ChatRequest, item *imageModel, aspect *int) error {
	if item == nil {
		return errors.New("flow: 缺少图片模型")
	}
	size, ratio := imageRequestParams(req)
	if ratio != "" {
		mapped, err := imageAspectRatio(ratio)
		if err != nil {
			return err
		}
		*aspect = mapped
	}
	switch size {
	case "":
		return nil
	case "auto":
		return nil
	case "512", "1k":
		item.Upsample = ""
		return nil
	case "2k":
		item.Upsample = "UPSAMPLE_IMAGE_RESOLUTION_2K"
		return nil
	case "4k":
		item.Upsample = "UPSAMPLE_IMAGE_RESOLUTION_4K"
		return nil
	default:
		// 有人把画幅写进 image_size（如 "16:9"）。未单独给 aspect_ratio 时按画幅解析。
		mapped, err := imageAspectRatio(size)
		if err != nil {
			return fmt.Errorf("flow: 模型 %s 不支持分辨率 %s", item.ID, size)
		}
		if ratio == "" {
			*aspect = mapped
		}
		return nil
	}
}

// imageRequestParams 从 ChatRequest.ImageSize 与 Extra 取出分辨率和画幅。
// 兼容 snake_case 与 olai 的 camelCase（imageSize / aspectRatio），以及 images
// 接口里的 size（可能是 1k/2k/4k，也可能是 16:9 或 1792x1024）。
func imageRequestParams(req *model.ChatRequest) (size, ratio string) {
	if req == nil {
		return "", ""
	}
	size = strings.TrimSpace(req.ImageSize)
	if len(req.Extra) > 0 {
		var extra struct {
			ImageSize    string `json:"image_size"`
			ImageSizeAlt string `json:"imageSize"`
			AspectRatio  string `json:"aspect_ratio"`
			AspectAlt    string `json:"aspectRatio"`
			Size         string `json:"size"`
		}
		if json.Unmarshal(req.Extra, &extra) == nil {
			if size == "" {
				size = firstNonEmpty(extra.ImageSize, extra.ImageSizeAlt)
			}
			ratio = firstNonEmpty(extra.AspectRatio, extra.AspectAlt)
			if leftover := strings.TrimSpace(extra.Size); leftover != "" {
				if size == "" && isImageSizeToken(leftover) {
					size = leftover
				} else if ratio == "" {
					ratio = leftover
				}
			}
		}
	}
	return strings.ToLower(strings.TrimSpace(size)), strings.TrimSpace(ratio)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if text := strings.TrimSpace(value); text != "" {
			return text
		}
	}
	return ""
}

func isImageSizeToken(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "auto", "512", "1k", "2k", "4k":
		return true
	default:
		return false
	}
}

// upsampleResolution 放大目标转上游整数。
func upsampleResolution(target string) int {
	if strings.Contains(strings.ToUpper(target), "4K") {
		return 2
	}
	return 1
}

// parseImagePayload 解析 ogiZ0b / SPrCad 的图片负载。
func parseImagePayload(payload json.RawMessage) []generationImage {
	var outer []json.RawMessage
	if json.Unmarshal(payload, &outer) != nil || len(outer) == 0 {
		return nil
	}
	var items []json.RawMessage
	if json.Unmarshal(outer[0], &items) != nil {
		return nil
	}
	out := make([]generationImage, 0, len(items))
	for _, raw := range items {
		var fields []json.RawMessage
		if json.Unmarshal(raw, &fields) != nil || len(fields) == 0 {
			continue
		}
		var id string
		_ = json.Unmarshal(fields[0], &id)
		url := findContentURL(raw, "image")
		out = append(out, generationImage{ID: strings.TrimSpace(id), URL: url})
	}
	return out
}

// findBase64Payload 在负载里找长 base64 字符串（SPrCad 可能直接返回图片字节）。
func findBase64Payload(payload json.RawMessage) string {
	var walk func(json.RawMessage) string
	walk = func(raw json.RawMessage) string {
		var text string
		if json.Unmarshal(raw, &text) == nil {
			if len(text) >= 512 && !strings.HasPrefix(text, "http") {
				return text
			}
			return ""
		}
		var list []json.RawMessage
		if json.Unmarshal(raw, &list) == nil {
			for _, item := range list {
				if found := walk(item); found != "" {
					return found
				}
			}
			return ""
		}
		var object map[string]json.RawMessage
		if json.Unmarshal(raw, &object) == nil {
			for _, item := range object {
				if found := walk(item); found != "" {
					return found
				}
			}
		}
		return ""
	}
	return walk(payload)
}

// fetchMediaBytes 下载 flow-content.google 的签名媒体地址并缓存到内存。
func (e *Engine) fetchMediaBytes(ctx context.Context, account *flowAccount, mediaURL string) ([]byte, string, error) {
	body, mimeType, err := e.fetchMedia(ctx, account, mediaURL)
	if err != nil {
		return nil, "", err
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, 128<<20))
	if err != nil {
		return nil, "", err
	}
	return data, mimeType, nil
}

// fetchMedia 下载 flow-content.google 的签名媒体地址，返回需要调用方关闭的流。
func (e *Engine) fetchMedia(ctx context.Context, account *flowAccount, mediaURL string) (io.ReadCloser, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, mediaURL, nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := account.client.HTTPClient().Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("下载 Flow 媒体失败: %w", err)
	}
	if resp.StatusCode >= 400 {
		resp.Body.Close()
		return nil, "", fmt.Errorf("下载 Flow 媒体失败: HTTP %d", resp.StatusCode)
	}
	mimeType := resp.Header.Get("Content-Type")
	if parsed, _, err := mime.ParseMediaType(mimeType); err == nil {
		mimeType = parsed
	}
	if mimeType == "" {
		if ext := strings.ToLower(path.Ext(safeURLPath(mediaURL))); ext != "" {
			mimeType = mime.TypeByExtension(ext)
		}
	}
	return resp.Body, mimeType, nil
}

// safeURLPath 取 URL 路径，失败时返回空串。
func safeURLPath(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return parsed.Path
}

// mediaName 生成下载文件名。
func mediaName(mediaURL, fallback, mimeType string) string {
	name := path.Base(safeURLPath(mediaURL))
	if name != "" && name != "." && name != "/" {
		return name
	}
	ext := ".bin"
	if extensions, _ := mime.ExtensionsByType(mimeType); len(extensions) > 0 {
		ext = extensions[0]
	}
	return fallback + ext
}

// Unused guard: keep engine import used if future helpers move around.
var _ = engine.PolicyKindImage
