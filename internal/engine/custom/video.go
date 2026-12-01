// video.go 第三方 Key 引擎的视频长任务适配。
//
// 第三方供应商的视频模型（sora、kling 之类）与 AI Studio / Flow 的原生协议
// 不同，但对网关来说只有三件事：提交、轮询、下载。这里把它们接到 OpenAI
// 生态的视频接口形状上（POST /v1/videos → GET /v1/videos/{id}）。
//
// 关键约束：轮询与下载必须回到当初提交任务的那个账号。号池里同一个模型
// 可能被多个账号声明（不同供应商各自都有 sora-2），提交用哪家、轮询就得
// 回哪家——否则会把 A 家账号的 Key 发给 B 家上游。绑定落库，重启后仍认得。
package custom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"web2api/internal/engine"
	"web2api/internal/engine/upstream"
	"web2api/internal/store"
)

// videoOperation 是视频任务的账号绑定。
type videoOperation struct {
	AccountID string
	ModelID   string
	// BaseURL 提交任务时用的上游地址。同一个模型可能被多个供应商声明，
	// 账号 ID 变了但地址没变时仍要找回同一个上游。
	BaseURL string
}

// videoBindingMeta 是 videoOperation 的落库形式。
type videoBindingMeta struct {
	BaseURL string `json:"base_url,omitempty"`
	ModelID string `json:"model,omitempty"`
}

// SubmitVideo 实现 engine.VideoEngine。
func (e *Engine) SubmitVideo(ctx context.Context, request engine.VideoRequest) (engine.VideoOperation, error) {
	acc, err := e.pickVideoAccount(ctx, request.Model)
	if err != nil {
		return engine.VideoOperation{}, err
	}
	acc.mu.Lock()
	up := acc.up
	base := acc.creds.BaseURL
	acc.mu.Unlock()
	if up == nil {
		return engine.VideoOperation{}, errors.New("custom: 上游客户端未初始化")
	}
	op, err := up.SubmitVideo(ctx, upstream.VideoRequest{
		Model:           request.Model,
		Prompt:          request.Prompt,
		Count:           request.Count,
		AspectRatio:     request.AspectRatio,
		DurationSeconds: request.DurationSeconds,
		Resolution:      request.Resolution,
		Size:            request.Size,
		ImageURLs:       request.ReferenceImages(),
	})
	if err != nil {
		return engine.VideoOperation{}, err
	}
	binding := videoOperation{
		AccountID: acc.id,
		ModelID:   request.Model,
		BaseURL:   upstream.NormalizeBaseURL(base),
	}
	e.videoMu.Lock()
	e.videoOperations[op.ID] = binding
	e.videoMu.Unlock()
	e.persistVideoBinding(op.ID, binding)
	return op, nil
}

// pickVideoAccount 选出能提交这个视频任务的账号。
//
// 沿用对话选号的同一套规则：只有目录里声明了该模型的账号才有资格接单；
// 声明了但当前不可用（停用 / 冷却）时报出真实原因，不换号乱试。
func (e *Engine) pickVideoAccount(ctx context.Context, modelName string) (*customAccount, error) {
	usable, _, _ := e.candidatesCtx(ctx, modelName)
	if len(usable) == 0 {
		if _, err := e.pickCtx(ctx, modelName); err != nil {
			return nil, err
		}
		return nil, errors.New("custom: 没有可用账号")
	}
	return usable[0], nil
}

// PollVideo 实现 engine.VideoEngine。
func (e *Engine) PollVideo(ctx context.Context, operationID string) (engine.VideoOperation, error) {
	binding, up, err := e.videoUpstream(operationID)
	if err != nil {
		return engine.VideoOperation{}, err
	}
	op, err := up.PollVideoForModel(ctx, operationID, binding.ModelID)
	if err != nil {
		return engine.VideoOperation{}, err
	}
	// 成品文件 ID 与任务 ID 不同的话，登记成同一条绑定：
	// 下载阶段手里只有文件 ID，得靠它找回当初那个账号。
	if op.Done && op.File != nil && op.File.ID != operationID {
		if _, exists := e.videoBinding(op.File.ID); !exists {
			e.videoMu.Lock()
			e.videoOperations[op.File.ID] = binding
			e.videoMu.Unlock()
			e.persistVideoFileBinding(op.File.ID, binding)
		}
	}
	return op, nil
}

// FetchVideoFile 实现 engine.VideoEngine。
func (e *Engine) FetchVideoFile(ctx context.Context, fileID string) (engine.MediaStream, error) {
	binding, up, err := e.videoUpstream(fileID)
	if err != nil {
		return engine.MediaStream{}, err
	}
	return up.FetchVideoFileForModel(ctx, fileID, binding.ModelID)
}

// videoUpstream 按任务/文件 ID 找回当初提交任务的上游客户端。
func (e *Engine) videoUpstream(id string) (videoOperation, *upstream.OpenAI, error) {
	binding, ok := e.videoBinding(id)
	if !ok {
		return videoOperation{}, nil, fmt.Errorf("custom: 未知的视频任务 %q", id)
	}
	acc, err := e.accountByID(binding.AccountID)
	if err != nil {
		return videoOperation{}, nil, err
	}
	acc.mu.Lock()
	up := acc.up
	acc.mu.Unlock()
	if up == nil {
		return videoOperation{}, nil, errors.New("custom: 上游客户端未初始化")
	}
	return binding, up, nil
}

// videoBinding 查任务/文件的账号绑定。
func (e *Engine) videoBinding(id string) (videoOperation, bool) {
	e.videoMu.RLock()
	defer e.videoMu.RUnlock()
	binding, ok := e.videoOperations[id]
	return binding, ok
}

// accountByID 按账号 ID 取账号。
func (e *Engine) accountByID(id string) (*customAccount, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	idx, ok := e.ids[id]
	if !ok || idx >= len(e.accounts) {
		return nil, fmt.Errorf("custom: 账号 %q 不在池中", id)
	}
	return e.accounts[idx], nil
}

// persistVideoBinding 把绑定写进 video_operations。
// 网关也会写同一张表（记 engine 与 model），两边的写入互不覆盖。
func (e *Engine) persistVideoBinding(operationID string, binding videoOperation) {
	if e.st == nil {
		return
	}
	meta, err := json.Marshal(videoBindingMeta{BaseURL: binding.BaseURL, ModelID: binding.ModelID})
	if err != nil {
		return
	}
	_ = e.st.SaveVideoOperation(store.VideoOperationRecord{
		OperationID: operationID,
		Engine:      e.name,
		AccountID:   binding.AccountID,
		Model:       binding.ModelID,
		Meta:        string(meta),
	})
}

// persistVideoFileBinding 把成品文件 ID 也登记成同一条任务。
func (e *Engine) persistVideoFileBinding(fileID string, binding videoOperation) {
	if e.st == nil || strings.TrimSpace(fileID) == "" {
		return
	}
	meta, err := json.Marshal(videoBindingMeta{BaseURL: binding.BaseURL, ModelID: binding.ModelID})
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
		modelID := meta.ModelID
		if modelID == "" {
			modelID = rec.Model
		}
		binding := videoOperation{
			AccountID: rec.AccountID,
			ModelID:   modelID,
			BaseURL:   meta.BaseURL,
		}
		e.videoOperations[rec.OperationID] = binding
		if rec.FileID != "" {
			e.videoOperations[rec.FileID] = binding
		}
	}
}

// VideoCapabilities 实现 engine.VideoEngine。第三方供应商的参数范围
// 各家不同且网关看不到，这里不声明限制，由上游自己校验并回错误。
func (e *Engine) VideoCapabilities(model string) engine.VideoCapabilities {
	return engine.VideoCapabilities{}
}

// videoOperations 绑定表：任务/文件 ID → 当初提交任务的账号。
//
// 键包含成品文件 ID：多数上游的成品文件 ID 与任务 ID 不同，
// 下载阶段手里只有文件 ID。
