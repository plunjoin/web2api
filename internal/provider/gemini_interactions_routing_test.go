package provider

import (
	"context"
	"testing"

	"web2api/internal/engine"
)

// geminiInteractionsStub 模拟官方 Interactions 视频引擎：只有 Omni 模型可被
// 认领，且它确实能提交视频任务。
type geminiInteractionsStub struct {
	fakeEngine
	submitted []string
}

func (v *geminiInteractionsStub) HasModel(name string) bool {
	return name == "gemini-omni-1.2-flash" || name == "gemini-omni-1.1-flash"
}
func (v *geminiInteractionsStub) SubmitVideo(_ context.Context, request engine.VideoRequest) (engine.VideoOperation, error) {
	v.submitted = append(v.submitted, request.Model)
	return engine.VideoOperation{ID: "interaction-1", Model: request.Model}, nil
}
func (v *geminiInteractionsStub) PollVideo(context.Context, string) (engine.VideoOperation, error) {
	return engine.VideoOperation{}, nil
}
func (v *geminiInteractionsStub) FetchVideoFile(context.Context, string) (engine.MediaStream, error) {
	return engine.MediaStream{}, nil
}
func (v *geminiInteractionsStub) VideoCapabilities(string) engine.VideoCapabilities {
	return engine.VideoCapabilities{Modes: []string{engine.VideoModeTextToVideo}}
}

// 官方 Gemini Interactions 引擎通过目录认领 Omni 模型，视频请求不应误路由到
// chat 引擎或报「没有符合条件的 AI Studio 账户」。
func TestGenerateVideoRoutesToGeminiInteractions(t *testing.T) {
	gemini := &geminiInteractionsStub{fakeEngine: fakeEngine{
		name: "gemini_interactions", ready: true,
		models: []string{"gemini-omni-1.2-flash"},
	}}
	aistudio := &fakeEngine{name: "aistudio", ready: false}
	m := newTestManager(aistudio, gemini)

	op, err := m.GenerateVideo(context.Background(), engine.VideoRequest{
		Model: "gemini-omni-1.2-flash", Prompt: "a marble rolling on a track",
	})
	if err != nil {
		t.Fatalf("GenerateVideo: %v", err)
	}
	if op.ID != "interaction-1" || len(gemini.submitted) != 1 {
		t.Fatalf("want Gemini Interactions submission, got op=%+v submitted=%v", op, gemini.submitted)
	}
}

// 1.1 兼容别名同样认领（上游会自动转到 1.2）。
func TestGenerateVideoRoutesLegacyOmniAlias(t *testing.T) {
	gemini := &geminiInteractionsStub{fakeEngine: fakeEngine{
		name: "gemini_interactions", ready: true,
		models: []string{"gemini-omni-1.2-flash", "gemini-omni-1.1-flash"},
	}}
	aistudio := &fakeEngine{name: "aistudio", ready: false}
	m := newTestManager(aistudio, gemini)

	if _, err := m.GenerateVideo(context.Background(), engine.VideoRequest{
		Model: "gemini-omni-1.1-flash", Prompt: "a cat",
	}); err != nil {
		t.Fatalf("legacy alias should route: %v", err)
	}
}
