package provider

import (
	"context"
	"errors"
	"strings"
	"testing"

	"web2api/internal/engine"
	"web2api/internal/model"
)

// 下游目录只保留一条：models/xxx 与 xxx 是同一个模型，输出裸 ID。
func TestListModelsMergesModelsPrefix(t *testing.T) {
	m := newTestManager(
		&fakeEngine{name: "aistudio", ready: true, models: []string{"gemini-2.5-flash"}},
		&fakeEngine{name: "custom", ready: true, models: []string{"models/gemini-2.5-flash"}},
	)
	models := m.ListModels()
	if len(models) != 1 {
		t.Fatalf("want 1 merged model, got %d: %+v", len(models), models)
	}
	if models[0].ID != "gemini-2.5-flash" {
		t.Fatalf("want bare model id, got %q", models[0].ID)
	}
}

type recordingEngine struct {
	fakeEngine
	calls *[]string
	text  string
}

func (r *recordingEngine) Chat(context.Context, model.ChatRequest) (*model.ChatResult, error) {
	*r.calls = append(*r.calls, r.name)
	if r.chatErr != nil {
		return nil, r.chatErr
	}
	return &model.ChatResult{Engine: r.name, Text: r.text}, nil
}

// 配置了供应商顺序时，请求先走排在前面的供应商；它失败后再换下一个。
func TestChatFailsOverAcrossSuppliersInConfiguredOrder(t *testing.T) {
	var calls []string
	first := &recordingEngine{fakeEngine: fakeEngine{name: "custom", ready: true, models: []string{"gpt-5"}}, calls: &calls}
	first.chatErr = errors.New("上游返回 HTTP 500")
	second := &recordingEngine{fakeEngine: fakeEngine{name: "codex", ready: true, models: []string{"gpt-5"}}, calls: &calls, text: "ok"}
	m := newTestManager(second, first) // 注册顺序故意与配置顺序相反
	m.routeIDs = []string{"1", "2"}
	m.routeSupplier = map[string]int{"custom": 0, "codex": 1}

	res, err := m.Chat(context.Background(), model.ChatRequest{Model: "gpt-5"})
	if err != nil {
		t.Fatalf("chat error: %v", err)
	}
	if res == nil || res.Text != "ok" {
		t.Fatalf("want second supplier response, got %+v", res)
	}
	if len(calls) != 2 || calls[0] != "custom" || calls[1] != "codex" {
		t.Fatalf("want custom then codex, got %v", calls)
	}
}

// 多模态（生图）模型也参与同名模型路由组：首选供应商失败后换下一位。
func TestMultimodalModelFailsOverAcrossRouteGroup(t *testing.T) {
	var calls []string
	first := &recordingEngine{fakeEngine: fakeEngine{name: "aistudio", ready: true, models: []string{"gemini-nano-banana-2.1"}}, calls: &calls}
	first.chatErr = errors.New("AI Studio 账号需要重新登录")
	second := &recordingEngine{fakeEngine: fakeEngine{name: "custom", ready: true, models: []string{"gemini-nano-banana-2.1"}}, calls: &calls, text: "image"}
	m := newTestManager(first, second)
	m.routeIDs = []string{"1", "2"}
	m.routeSupplier = map[string]int{"aistudio": 0, "custom": 1}

	res, err := m.Chat(context.Background(), model.ChatRequest{Model: "gemini-nano-banana-2.1"})
	if err != nil {
		t.Fatalf("chat error: %v", err)
	}
	if res == nil || res.Text != "image" {
		t.Fatalf("want second supplier response, got %+v", res)
	}
	if len(calls) != 2 || calls[0] != "aistudio" || calls[1] != "custom" {
		t.Fatalf("want aistudio then custom, got %v", calls)
	}
}

// 显式配置点名的引擎不跨供应商兜底，失败就是失败。
func TestExplicitRouteDoesNotFailOver(t *testing.T) {
	var calls []string
	first := &recordingEngine{fakeEngine: fakeEngine{name: "custom", ready: true, models: []string{"gpt-5"}}, calls: &calls}
	first.chatErr = errors.New("上游返回 HTTP 500")
	second := &recordingEngine{fakeEngine: fakeEngine{name: "codex", ready: true, models: []string{"gpt-5"}}, calls: &calls, text: "ok"}
	m := newTestManager(first, second)
	m.engineModels = map[string][]string{"custom": {"gpt-5"}}

	if _, err := m.Chat(context.Background(), model.ChatRequest{Model: "gpt-5"}); err == nil {
		t.Fatal("explicit route should return the target engine error")
	}
	if len(calls) != 1 || calls[0] != "custom" {
		t.Fatalf("explicit route must not try other suppliers, got %v", calls)
	}
}

// mediaChatEngine 是能在 chat 响应里直接带回媒体的测试引擎（AI Studio 原生就是这种）。
// 嵌 recordingEngine：调用记录和返回文本在它的 Chat 上，fakeEngine.Chat 不记录、也不返回文本。
type mediaChatEngine struct{ *recordingEngine }

func (mediaChatEngine) ChatSupportsMedia() bool { return true }

// Google API Key 的实时目录里有完整 ID omni1.2 时，对话打到这把 Key，
// 不因为名字带 omni 被零账号的 AI Studio 拦下。
func TestChatVideoNamedModelHitsCatalogBeforeKeyword(t *testing.T) {
	var calls []string
	aistudio := &recordingEngine{fakeEngine: fakeEngine{name: "aistudio", ready: false}, calls: &calls}
	google := &recordingEngine{fakeEngine: fakeEngine{name: "custom", ready: true, models: []string{"omni1.2"}}, calls: &calls, text: "from-google"}
	m := newTestManager(aistudio, google)

	res, err := m.Chat(context.Background(), model.ChatRequest{Model: "omni1.2"})
	if err != nil {
		t.Fatalf("catalog hit should reach the Google key: %v", err)
	}
	if res == nil || res.Text != "from-google" {
		t.Fatalf("want Google key response, got %+v", res)
	}
	if len(calls) != 1 || calls[0] != "custom" {
		t.Fatalf("want only custom, got %v", calls)
	}
}

// 没有任何目录认领的视频名字，AI Studio 又不就绪：返回端点不匹配，
// 而不是「没有符合条件的 AI Studio 账户」。
func TestChatUnclaimedVideoReturnsUnsupportedEndpoint(t *testing.T) {
	var calls []string
	aistudio := &recordingEngine{fakeEngine: fakeEngine{name: "aistudio", ready: false}, calls: &calls}
	google := &recordingEngine{fakeEngine: fakeEngine{name: "custom", ready: true, models: []string{"gemini-2.5-flash"}}, calls: &calls}
	m := newTestManager(aistudio, google)

	_, err := m.Chat(context.Background(), model.ChatRequest{Model: "veo-3.1"})
	if !engine.IsUnsupportedEndpoint(err) {
		t.Fatalf("want unsupported_endpoint, got %v", err)
	}
	// 提示改走 /v1/videos 时可以提到 AI Studio 原生模式（那是替代方案），
	// 但不能说「没有符合条件的 AI Studio 账户」——责任不在某个引擎的账号上。
	if strings.Contains(err.Error(), "AI Studio 账户") || strings.Contains(err.Error(), "没有符合条件") {
		t.Fatalf("unclaimed video must not blame AI Studio accounts: %v", err)
	}
	if len(calls) != 0 {
		t.Fatalf("unclaimed video must not be forwarded, got %v", calls)
	}
}

// 没人认领、但能在 chat 里出媒体的引擎就绪时，视频名字仍走它。
func TestChatUnclaimedVideoUsesReadyMediaEngine(t *testing.T) {
	var calls []string
	aistudio := &recordingEngine{fakeEngine: fakeEngine{name: "aistudio", ready: true}, calls: &calls, text: "media"}
	m := newTestManager(&mediaChatEngine{aistudio})

	res, err := m.Chat(context.Background(), model.ChatRequest{Model: "veo-3.1"})
	if err != nil {
		t.Fatalf("ready media engine should serve unclaimed video: %v", err)
	}
	if res == nil || res.Text != "media" {
		t.Fatalf("want media engine response, got %+v", res)
	}
	if len(calls) != 1 || calls[0] != "aistudio" {
		t.Fatalf("want aistudio, got %v", calls)
	}
}

// 目录里的相近 ID 不算命中：omni1.2 不能被 omni-1.2-flash 认领。
func TestChatNearModelIDDoesNotCountAsCatalogHit(t *testing.T) {
	var calls []string
	google := &recordingEngine{fakeEngine: fakeEngine{name: "custom", ready: true, models: []string{"omni-1.2-flash"}}, calls: &calls}
	m := newTestManager(google)

	_, err := m.Chat(context.Background(), model.ChatRequest{Model: "omni1.2"})
	if !engine.IsUnsupportedEndpoint(err) {
		t.Fatalf("near id must not claim the model, got %v", err)
	}
	if len(calls) != 0 {
		t.Fatalf("near id must not receive the request, got %v", calls)
	}
}

type orderCaptureEngine struct {
	fakeEngine
	order []string
}

func (o *orderCaptureEngine) SetAccountOrder(ids []string) { o.order = append([]string(nil), ids...) }

// 保存的顺序会下发到每个支持排序的引擎，新增/未知账号不丢。
func TestApplyRoutingOrderPushesToEngines(t *testing.T) {
	a := &orderCaptureEngine{fakeEngine: fakeEngine{name: "custom", ready: true}}
	b := &orderCaptureEngine{fakeEngine: fakeEngine{name: "codex", ready: true}}
	m := newTestManager(a, b)
	m.applyRoutingOrder([]string{"3", "1", "3", ""})
	for _, eng := range []*orderCaptureEngine{a, b} {
		if len(eng.order) != 2 || eng.order[0] != "3" || eng.order[1] != "1" {
			t.Fatalf("%s order = %v, want [3 1]", eng.name, eng.order)
		}
	}
}
