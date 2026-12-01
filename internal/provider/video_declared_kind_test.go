package provider

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"web2api/internal/engine"
	"web2api/internal/model"
	"web2api/internal/store"
)

// 声明成视频模型的第三方模型（名字里没有 veo/video/omni）必须走 /v1/videos，
// 而不是被当成对话模型打到 /v1/chat/completions。
//
// 这类模型第三方供应商常常不给 /v1/models 目录（或目录里没这个 ID），
// 只按目录认领的话，声明过的视频模型永远路由不到 /v1/videos。
func TestDeclaredVideoModelRoutesToVideoEndpoint(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.SetModelKind("kling-v2", model.KindVideo); err != nil {
		t.Fatal(err)
	}

	provider := &videoStubEngine{fakeEngine: fakeEngine{name: "custom", ready: true}}
	m := newTestManager(provider)
	m.st = st
	m.ReloadDeclaredKinds()

	op, err := m.GenerateVideo(context.Background(), engine.VideoRequest{Model: "kling-v2", Prompt: "a cat"})
	if err != nil {
		t.Fatalf("声明成视频的模型应能提交视频任务: %v", err)
	}
	if op.ID != "op-custom" {
		t.Fatalf("want op-custom, got %+v", op)
	}
	if len(provider.submitted) != 1 || provider.submitted[0] != "kling-v2" {
		t.Fatalf("video engine should receive the model, got %v", provider.submitted)
	}
}

// 没声明时，同名的第三方模型仍按普通对话模型处理（不劫持对话路由）。
func TestUndeclaredThirdPartyModelStaysChat(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	provider := &videoStubEngine{fakeEngine: fakeEngine{name: "custom", ready: true, models: []string{"kling-v2"}}}
	m := newTestManager(provider)
	m.st = st
	m.ReloadDeclaredKinds()

	// 目录认领了它，但没声明用途：对话仍按目录走。
	eng, _, err := m.resolveChatEngine(model.ChatRequest{Model: "kling-v2"})
	if err != nil {
		t.Fatalf("chat should still resolve: %v", err)
	}
	if eng == nil || eng.Name() != "custom" {
		t.Fatalf("chat should route to custom, got %v", eng)
	}
}

// 声明成视频模型后，chat 端点不能再接它：视频是异步长任务，
// 必须让调用方改走 POST /v1/videos。
func TestDeclaredVideoModelRejectedOnChatEndpoint(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.SetModelKind("kling-v2", model.KindVideo); err != nil {
		t.Fatal(err)
	}

	m := newTestManager(&fakeEngine{name: "aistudio", ready: true, models: []string{"gemini-flash"}})
	m.st = st
	m.ReloadDeclaredKinds()

	_, err = m.Chat(context.Background(), model.ChatRequest{Model: "kling-v2"})
	if !engine.IsUnsupportedEndpoint(err) {
		t.Fatalf("want unsupported_endpoint, got %v", err)
	}
	if !strings.Contains(err.Error(), "/v1/videos") {
		t.Fatalf("error should point at the video endpoint: %v", err)
	}
}

// 声明成视频模型、但号池里没有任何能提交视频的供应商时，
// 要说清楚是「没有能接视频的供应商」，而不是「模型不存在」。
func TestDeclaredVideoModelWithoutVideoSupplier(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.SetModelKind("kling-v2", model.KindVideo); err != nil {
		t.Fatal(err)
	}

	m := newTestManager(&fakeEngine{name: "aistudio", ready: true, models: []string{"gemini-flash"}})
	m.st = st
	m.ReloadDeclaredKinds()

	_, err = m.GenerateVideo(context.Background(), engine.VideoRequest{Model: "kling-v2", Prompt: "a cat"})
	if !engine.IsUnsupportedEndpoint(err) {
		t.Fatalf("want unsupported_endpoint, got %v", err)
	}
	if !strings.Contains(err.Error(), "/v1/videos") {
		t.Fatalf("error should point at the video endpoint: %v", err)
	}
}

// 配置文件里的 routing.model_kinds 与管理台声明同效：
// 第三方视频模型（名字里没有 veo/video/omni）照样走 /v1/videos。
func TestConfiguredModelKindRoutesToVideoEndpoint(t *testing.T) {
	provider := &videoStubEngine{fakeEngine: fakeEngine{name: "custom", ready: true}}
	m := newTestManager(provider)
	m.modelKinds = map[string]string{"sora-2": model.KindVideo}

	op, err := m.GenerateVideo(context.Background(), engine.VideoRequest{Model: "sora-2", Prompt: "a cat"})
	if err != nil {
		t.Fatalf("配置声明的视频模型应能提交视频任务: %v", err)
	}
	if op.ID != "op-custom" {
		t.Fatalf("want op-custom, got %+v", op)
	}
}

// 目录认领方接不了视频任务时（第三方 Key 只会 chat），声明成视频模型
// 仍要能换到另一家能提交视频的供应商。
func TestDeclaredVideoModelFallsBackToOtherVideoSupplier(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.SetModelKind("kling-v2", model.KindVideo); err != nil {
		t.Fatal(err)
	}

	// custom 只有 chat 能力（不实现 engine.VideoEngine），flow 能提交视频。
	chatOnly := &fakeEngine{name: "custom", ready: true, models: []string{"kling-v2"}}
	video := &videoStubEngine{fakeEngine: fakeEngine{name: "flow", ready: true}}
	m := newTestManager(chatOnly, video)
	m.st = st
	m.ReloadDeclaredKinds()

	op, err := m.GenerateVideo(context.Background(), engine.VideoRequest{Model: "kling-v2", Prompt: "a cat"})
	if err != nil {
		t.Fatalf("应换到能提交视频的供应商: %v", err)
	}
	if op.ID != "op-flow" {
		t.Fatalf("want op-flow, got %+v", op)
	}
}
