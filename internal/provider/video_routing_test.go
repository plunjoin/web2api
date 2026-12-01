package provider

import (
	"context"
	"errors"
	"strings"
	"testing"

	"web2api/internal/engine"
)

// videoStubEngine 是实现了 engine.VideoEngine 的测试引擎，记录提交时用的模型。
type videoStubEngine struct {
	fakeEngine
	submitted []string
	submitErr error
}

func (v *videoStubEngine) SubmitVideo(_ context.Context, request engine.VideoRequest) (engine.VideoOperation, error) {
	v.submitted = append(v.submitted, request.Model)
	if v.submitErr != nil {
		return engine.VideoOperation{}, v.submitErr
	}
	return engine.VideoOperation{ID: "op-" + v.name, Model: request.Model}, nil
}

func (v *videoStubEngine) PollVideo(context.Context, string) (engine.VideoOperation, error) {
	return engine.VideoOperation{}, nil
}

func (v *videoStubEngine) FetchVideoFile(context.Context, string) (engine.MediaStream, error) {
	return engine.MediaStream{}, nil
}

// VideoCapabilities 测试桩没有参数约束，返回零值。
func (v *videoStubEngine) VideoCapabilities(string) engine.VideoCapabilities {
	return engine.VideoCapabilities{}
}

// /v1/videos 和对话同一套选路：目录里有这个 ID、并且真能提交视频的供应商先试，
// 提交失败再换下一家。零账号的 AI Studio 不参与。
func TestGenerateVideoFollowsCatalogOrderAndFailovers(t *testing.T) {
	first := &videoStubEngine{fakeEngine: fakeEngine{name: "flow", ready: true, models: []string{"omni-1.2-flash"}}}
	first.submitErr = errors.New("上游返回 HTTP 500")
	second := &videoStubEngine{fakeEngine: fakeEngine{name: "flowb", ready: true, models: []string{"omni-1.2-flash"}}}
	aistudio := &fakeEngine{name: "aistudio", ready: false}
	m := newTestManager(aistudio, second, first)
	m.routeIDs = []string{"1", "2"}
	m.routeSupplier = map[string]int{"flow": 0, "flowb": 1}

	op, err := m.GenerateVideo(context.Background(), engine.VideoRequest{Model: "omni-1.2-flash", Prompt: "a cat"})
	if err != nil {
		t.Fatalf("second video supplier should succeed: %v", err)
	}
	if op.ID != "op-flowb" {
		t.Fatalf("want flowb operation, got %+v", op)
	}
	if len(first.submitted) != 1 || len(second.submitted) != 1 {
		t.Fatalf("want both suppliers tried in order, flow=%v flowb=%v", first.submitted, second.submitted)
	}
}

// 模型只在不能提交视频的供应商（第三方 Key）目录里：明确说不走 /v1/videos，
// 不报 AI Studio 的账号错误。
func TestGenerateVideoCatalogOwnerWithoutVideoSubmit(t *testing.T) {
	google := &fakeEngine{name: "custom", ready: true, models: []string{"omni1.2"}}
	aistudio := &fakeEngine{name: "aistudio", ready: false}
	m := newTestManager(aistudio, google)

	_, err := m.GenerateVideo(context.Background(), engine.VideoRequest{Model: "omni1.2", Prompt: "a cat"})
	if !engine.IsUnsupportedEndpoint(err) {
		t.Fatalf("want unsupported_endpoint, got %v", err)
	}
	if !strings.Contains(err.Error(), "custom") || !strings.Contains(err.Error(), "/v1/chat/completions") {
		t.Fatalf("error should name the catalog owner and the chat endpoint: %v", err)
	}
	if strings.Contains(err.Error(), "AI Studio") || strings.Contains(err.Error(), "没有符合条件") {
		t.Fatalf("must not blame AI Studio accounts: %v", err)
	}
}
