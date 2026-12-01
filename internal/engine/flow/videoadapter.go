// videoadapter.go 把网关使用的中立视频接口适配到 Flow 原生协议。
package flow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"web2api/internal/engine"
	"web2api/internal/store"
)

var errFlowVideo = errors.New("flow video")

// videoOperation 是 Flow 的 operation → 账号绑定。
type videoOperation struct {
	AccountID string
	ProjectID string
	ModelID   string
}

// videoBindingMeta 是 videoOperation 的落库形式。
//
// 绑定只存在内存里时，网关一重启就认不出在跑的任务（轮询报「未知的视频任务」，
// 下载也找不到账号）。写进 video_operations.meta 后，重启能按 operation ID
// 或成品文件 ID 找回绑定。
type videoBindingMeta struct {
	ProjectID string `json:"project_id,omitempty"`
	ModelID   string `json:"model_id,omitempty"`
}

// SubmitVideo 实现 engine.VideoEngine。
func (e *Engine) SubmitVideo(ctx context.Context, request engine.VideoRequest) (engine.VideoOperation, error) {
	item, ok := findVideoModel(request.Model)
	if !ok {
		return engine.VideoOperation{}, fmt.Errorf("%w: 模型 %q 不是 Flow 视频模型", errFlowVideo, request.Model)
	}
	seconds, err := applyVideoRequest(&item, request)
	if err != nil {
		return engine.VideoOperation{}, err
	}
	account, err := e.pickAccount(request.Model, engine.PolicyKindVideo)
	if err != nil {
		return engine.VideoOperation{}, err
	}
	if !e.acquirePolicySlot(account, engine.PolicyKindVideo) {
		return engine.VideoOperation{}, engine.UnavailableError(e)
	}
	defer e.releasePolicySlot(account, engine.PolicyKindVideo)

	// reCAPTCHA token 必须和提交流量的 User-Agent / Accept-Language 一致；
	// 这里先完成 bootstrap 并把浏览器指纹写回 RPC 客户端。
	boot, cookies, token, err := e.withVideoSession(ctx, account)
	if err != nil {
		return engine.VideoOperation{}, err
	}

	operationID, err := e.submitVideo(ctx, account, boot, cookies, token, item, request)
	if err != nil {
		return engine.VideoOperation{}, err
	}
	operationID = strings.TrimSpace(operationID)
	if operationID == "" {
		return engine.VideoOperation{}, errors.New("flow: 视频提交响应没有 operation ID")
	}

	binding := videoOperation{
		AccountID: account.id,
		ProjectID: boot.ProjectID,
		ModelID:   item.ID,
	}
	e.videoMu.Lock()
	e.videoOperations[operationID] = binding
	e.videoMu.Unlock()
	// 绑定同时落库：网关记归属，Flow 记自己那部分（project / model）。
	// 落库失败不影响提交——任务已经在上游跑起来了，只是重启后认不回来。
	e.persistVideoBinding(operationID, binding)
	defer func() {
		if err != nil {
			e.forgetVideoOperation(operationID)
		}
	}()

	return engine.VideoOperation{
		ID:        operationID,
		Done:      false,
		Model:     item.ID,
		Seconds:   strconv.Itoa(seconds),
		CreatedAt: time.Now().UTC(),
	}, nil
}

// persistVideoBinding 把 Flow 侧的绑定细节写进 video_operations。
// 网关也会写同一张表（记 engine 与 model），两边的写入互不覆盖。
func (e *Engine) persistVideoBinding(operationID string, binding videoOperation) {
	if e.st == nil {
		return
	}
	meta, err := json.Marshal(videoBindingMeta{ProjectID: binding.ProjectID, ModelID: binding.ModelID})
	if err != nil {
		return
	}
	_ = e.st.SaveVideoOperation(store.VideoOperationRecord{
		OperationID: operationID,
		AccountID:   binding.AccountID,
		Model:       binding.ModelID,
		Meta:        string(meta),
	})
}

// persistVideoFileBinding 把成品文件 ID 也登记成同一条任务。
// 多数引擎的文件 ID 与任务 ID 不同，下载阶段手里只有文件 ID。
func (e *Engine) persistVideoFileBinding(fileID string, binding videoOperation) {
	if e.st == nil || strings.TrimSpace(fileID) == "" {
		return
	}
	meta, err := json.Marshal(videoBindingMeta{ProjectID: binding.ProjectID, ModelID: binding.ModelID})
	if err != nil {
		return
	}
	_ = e.st.SaveVideoOperation(store.VideoOperationRecord{
		OperationID: fileID,
		Engine:      e.name,
		AccountID:   binding.AccountID,
		Model:       binding.ModelID,
		FileID:      fileID,
		Meta:        string(meta),
	})
}

// RestoreVideoBindings 在引擎装好账号后，把上次留下的视频绑定读回内存。
// 重启后第一个轮询请求就能找到当初提交任务的账号。
func (e *Engine) RestoreVideoBindings() {
	if e.st == nil {
		return
	}
	records, err := e.st.VideoOperations()
	if err != nil {
		return
	}
	e.videoMu.Lock()
	defer e.videoMu.Unlock()
	for _, rec := range records {
		if rec.Engine != e.name || rec.AccountID == "" {
			continue
		}
		var meta videoBindingMeta
		if strings.TrimSpace(rec.Meta) != "" {
			if err := json.Unmarshal([]byte(rec.Meta), &meta); err != nil {
				continue
			}
		}
		binding := videoOperation{
			AccountID: rec.AccountID,
			ProjectID: meta.ProjectID,
			ModelID:   firstNonEmpty(meta.ModelID, rec.Model),
		}
		e.videoOperations[rec.OperationID] = binding
		if rec.FileID != "" {
			e.videoOperations[rec.FileID] = binding
		}
	}
}

// PollVideo 实现 engine.VideoEngine。
func (e *Engine) PollVideo(ctx context.Context, operationID string) (engine.VideoOperation, error) {
	binding, ok := e.videoBinding(operationID)
	if !ok {
		return engine.VideoOperation{}, fmt.Errorf("%w: 未知的视频任务 %q", errFlowVideo, operationID)
	}
	account, err := e.accountByID(binding.AccountID)
	if err != nil {
		return engine.VideoOperation{}, err
	}

	boot, cookies, _, err := e.withVideoSession(ctx, account)
	if err != nil {
		return engine.VideoOperation{}, err
	}
	if boot.ProjectID == "" {
		boot.ProjectID = binding.ProjectID
	}
	payload, err := account.client.Call(ctx, boot, rpcVideoStatus,
		videoStatusArgument([]string{operationID}), cookies, "/project/"+boot.ProjectID)
	if err != nil {
		return engine.VideoOperation{}, e.handleGenerationError(account, err)
	}

	status, err := parseVideoStatus(payload, operationID)
	if err != nil {
		return engine.VideoOperation{}, err
	}
	// 任务完成后把 file ID 也登记成同一个账号的绑定，网关下载时会用它查账号。
	if status.Done && status.MediaID != "" && status.MediaID != operationID {
		e.videoMu.Lock()
		e.videoOperations[status.MediaID] = binding
		e.videoMu.Unlock()
		// 文件 ID 与任务 ID 不同，落库时单独记一列，下载阶段按它查归属。
		e.persistVideoFileBinding(status.MediaID, binding)
	}
	result := engine.VideoOperation{
		ID:        operationID,
		Model:     binding.ModelID,
		CreatedAt: time.Now().UTC(),
	}
	if !status.Done {
		return result, nil
	}
	result.Done = true
	if status.MediaID != "" {
		result.File = &engine.VideoFile{
			ID:   status.MediaID,
			Name: status.MediaID,
			MIME: "video/mp4",
		}
	}
	return result, nil
}

// FetchVideoFile 实现 engine.VideoEngine。
func (e *Engine) FetchVideoFile(ctx context.Context, fileID string) (engine.MediaStream, error) {
	// 文件名就是媒体 ID：查一次所属任务，拿到当初提交任务的账号。
	binding, ok := e.videoBinding(fileID)
	if !ok {
		return engine.MediaStream{}, fmt.Errorf("%w: 未知的视频文件 %q", errFlowVideo, fileID)
	}
	account, err := e.accountByID(binding.AccountID)
	if err != nil {
		return engine.MediaStream{}, err
	}

	boot, cookies, _, err := e.withVideoSession(ctx, account)
	if err != nil {
		return engine.MediaStream{}, err
	}
	if boot.ProjectID == "" {
		boot.ProjectID = binding.ProjectID
	}
	payload, err := account.client.Call(ctx, boot, rpcGetMedia,
		[]any{fileID}, cookies, "/project/"+boot.ProjectID)
	if err != nil {
		return engine.MediaStream{}, e.handleGenerationError(account, err)
	}
	mediaURL := findContentURL(payload, "video")
	if mediaURL == "" {
		return engine.MediaStream{}, errors.New("flow: 视频响应没有下载地址")
	}
	body, mimeType, err := e.fetchMedia(ctx, account, mediaURL)
	if err != nil {
		return engine.MediaStream{}, err
	}
	if mimeType == "" {
		mimeType = "video/mp4"
	}
	return engine.MediaStream{Body: body, MIME: mimeType, Name: mediaIDFilename(fileID)}, nil
}

func (e *Engine) videoBinding(id string) (videoOperation, bool) {
	e.videoMu.RLock()
	binding, ok := e.videoOperations[id]
	e.videoMu.RUnlock()
	return binding, ok
}

func (e *Engine) forgetVideoOperation(id string) {
	e.videoMu.Lock()
	delete(e.videoOperations, id)
	e.videoMu.Unlock()
}

func (e *Engine) accountByID(id string) (*flowAccount, error) {
	e.mu.RLock()
	index, ok := e.ids[id]
	var account *flowAccount
	if ok {
		account = e.accounts[index]
	}
	e.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: 账号 %q 已不在号池中", errFlowVideo, id)
	}
	return account, nil
}

func mediaIDFilename(mediaID string) string {
	base := strings.TrimRight(strings.TrimSpace(mediaID), "/")
	if index := strings.LastIndex(base, "/"); index >= 0 {
		base = base[index+1:]
	}
	if base == "" {
		return "video"
	}
	return base
}

// VideoCapabilities 实现 engine.VideoEngine。
// 参数范围从目录推导：veo-3.1 有三个档位和三种生成方式，omni 没有档位、
// 时长能到 15 秒。model 为空时返回引擎的整体能力。
func (e *Engine) VideoCapabilities(model string) engine.VideoCapabilities {
	model = strings.TrimSpace(model)
	if model != "" {
		if _, ok := findVideoModel(model); !ok {
			return engine.VideoCapabilities{}
		}
	}
	caps := engine.VideoCapabilities{
		AspectRatios: []string{"16:9", "9:16"},
		Resolutions:  []string{"720p", "1080p"},
	}
	for _, id := range listedVideoModelIDs {
		if model != "" && videoFamilyID(id) != videoFamilyID(model) {
			continue
		}
		mergeVideoCapabilities(&caps, videoFamilyCapabilities(id))
	}
	return caps
}

// videoFamilyCapabilities 汇总一个家族在目录里实际声明过的参数。
func videoFamilyCapabilities(family string) engine.VideoCapabilities {
	caps := engine.VideoCapabilities{}
	seenSeconds := map[int]bool{}
	seenModes := map[string]bool{}
	seenQualities := map[string]bool{}
	for _, item := range videoModels {
		if videoFamilyID(item.ID) != family {
			continue
		}
		if seconds, ok := videoDurationFromID(item.ID); ok && !seenSeconds[seconds] {
			seenSeconds[seconds] = true
			caps.Seconds = append(caps.Seconds, seconds)
		}
		if item.ReferenceDuration > 0 && !seenSeconds[item.ReferenceDuration] {
			seenSeconds[item.ReferenceDuration] = true
			caps.Seconds = append(caps.Seconds, item.ReferenceDuration)
		}
		mode := videoModeForType(item.VideoType)
		if mode != "" {
			if !seenModes[mode] {
				seenModes[mode] = true
				caps.Modes = append(caps.Modes, mode)
			}
			if item.VideoType == "i2v" && !seenModes[engine.VideoModeFirstLastFrame] {
				seenModes[engine.VideoModeFirstLastFrame] = true
				caps.Modes = append(caps.Modes, engine.VideoModeFirstLastFrame)
			}
		}
		if tier := videoTierFromID(item.ID); tier != "" && !seenQualities[tier] {
			seenQualities[tier] = true
			caps.Qualities = append(caps.Qualities, tier)
		}
		// r2v 只通过旧 ID 可达，公开 mode 里没有对应项；它的 3 张上限不能
		// 算进图生视频能力，否则会对外宣称支持 3 张首尾帧。
		if mode != "" && item.MaxImages > caps.MaxImages {
			caps.MaxImages = item.MaxImages
		}
	}
	return caps
}

// videoModeForType 把目录里的生成模式翻译成对外的 mode。
// r2v 没有对应的通用 mode，只通过旧 ID 可达，不对外声明。
func videoModeForType(videoType string) string {
	switch videoType {
	case "t2v", "omni", "":
		return engine.VideoModeTextToVideo
	case "i2v":
		return engine.VideoModeImageToVideo
	}
	return ""
}

// mergeVideoCapabilities 把 src 里有而 dst 没有的取值补进去。
func mergeVideoCapabilities(dst *engine.VideoCapabilities, src engine.VideoCapabilities) {
	dst.Modes = appendUnique(dst.Modes, src.Modes)
	dst.Qualities = appendUnique(dst.Qualities, src.Qualities)
	dst.Seconds = appendUniqueInts(dst.Seconds, src.Seconds)
	if src.MaxImages > dst.MaxImages {
		dst.MaxImages = src.MaxImages
	}
}

func appendUnique(dst, src []string) []string {
	seen := map[string]bool{}
	for _, item := range dst {
		seen[item] = true
	}
	for _, item := range src {
		if !seen[item] {
			seen[item] = true
			dst = append(dst, item)
		}
	}
	return dst
}

func appendUniqueInts(dst, src []int) []int {
	seen := map[int]bool{}
	for _, item := range dst {
		seen[item] = true
	}
	for _, item := range src {
		if !seen[item] {
			seen[item] = true
			dst = append(dst, item)
		}
	}
	return dst
}

var _ engine.VideoEngine = (*Engine)(nil)
