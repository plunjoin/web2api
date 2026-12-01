// kind.go 把「本次请求的模型用途」在网关层与引擎之间传递。
//
// 用途（chat / image / video / music / speech / embedding）由网关层统一解析：
// 管理员显式声明 > 上游能力标记 > 模型名关键词。引擎内部不再各猜一份——
// 第三方供应商的模型名未必带 veo/video/omni 这类字样（sora、kling 之类），
// 猜不中就会被当成对话模型，视频请求打到 /v1/chat/completions 上，
// 而不是走 /v1/videos。
//
// 用途挂在请求 context 上传递，而不是给每个引擎塞一份声明表：
// 一份声明对所有引擎、所有请求都成立，改声明也不需要重启引擎。
package engine

import (
	"context"

	"web2api/internal/model"
)

// modelKindKey 是「本次请求的模型用途」在 context 里的键。
type modelKindKey struct{}

// WithModelKind 把网关层已解析好的显式用途挂到 context 上。
//
// 用途为空或不是已知取值时原样返回 ctx：没有声明就退回按名字推断，
// 不影响既有的按关键词分类的行为。
func WithModelKind(ctx context.Context, kind string) context.Context {
	if ctx == nil {
		return nil
	}
	kind = model.NormalizeKind(kind)
	if kind == "" {
		return ctx
	}
	return context.WithValue(ctx, modelKindKey{}, kind)
}

// ModelKind 读出 context 上挂着的显式用途。没挂或不是已知取值时返回空串。
func ModelKind(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	kind, _ := ctx.Value(modelKindKey{}).(string)
	return model.NormalizeKind(kind)
}

// KindOf 本次请求的模型用途：context 上挂着的显式声明优先，
// 没有声明就按模型名推断。
//
// 用它替代引擎内部各写一份的 model.ClassifyKind：声明只有一处生效，
// 引擎与网关层的判断口径不会分叉。
func KindOf(ctx context.Context, modelID string) string {
	return model.ClassifyKindWith(modelID, "", nil, ModelKind(ctx))
}
