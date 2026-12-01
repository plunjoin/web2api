package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// fakeVideoSupplier 模拟一个尚未接入的第三方视频供应商（可灵、Seedance 这类）。
// 它只实现 VideoEngine：不改网关、不改路由、不认识任何现有供应商的类型。
// 这个测试钉住的就是「新增供应商的全部工作量」。
type fakeVideoSupplier struct {
	models map[string]VideoCapabilities
	got    VideoRequest
}

func (f *fakeVideoSupplier) SubmitVideo(_ context.Context, request VideoRequest) (VideoOperation, error) {
	f.got = request
	caps, ok := f.models[request.Model]
	if !ok {
		return VideoOperation{}, InvalidRequest("未知模型 " + request.Model)
	}
	if request.Mode != "" && !containsString(caps.Modes, request.Mode) {
		return VideoOperation{}, InvalidRequest("不支持的生成方式 " + request.Mode)
	}
	if request.Quality != "" && !containsString(caps.Qualities, request.Quality) {
		return VideoOperation{}, InvalidRequest("不支持的档位 " + request.Quality)
	}
	return VideoOperation{ID: "op-new", Model: request.Model, Progress: 10}, nil
}

func (f *fakeVideoSupplier) PollVideo(context.Context, string) (VideoOperation, error) {
	return VideoOperation{ID: "op-new", Done: true, Progress: 100,
		File: &VideoFile{ID: "file-new", MIME: "video/mp4"}}, nil
}

func (f *fakeVideoSupplier) FetchVideoFile(context.Context, string) (MediaStream, error) {
	return MediaStream{Body: ioNopCloser("mp4"), MIME: "video/mp4"}, nil
}

func (f *fakeVideoSupplier) VideoCapabilities(model string) VideoCapabilities {
	return f.models[model]
}

func containsString(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

type nopReadCloser struct{ *strings.Reader }

func (nopReadCloser) Close() error { return nil }

func ioNopCloser(text string) nopReadCloser { return nopReadCloser{strings.NewReader(text)} }

// 新供应商的请求走中立的 VideoRequest：生成方式、档位、参考素材都是参数，
// 不需要为它单独加字段或端点。
func TestNewSupplierUsesNeutralVideoRequest(t *testing.T) {
	supplier := &fakeVideoSupplier{models: map[string]VideoCapabilities{
		"kling-v3": {
			Modes:     []string{VideoModeTextToVideo, VideoModeImageToVideo},
			Qualities: []string{"fast", "quality"}, Seconds: []int{5, 10},
			AspectRatios: []string{"16:9", "9:16"}, MaxImages: 1,
		},
	}}
	var video VideoEngine = supplier

	caps := video.VideoCapabilities("kling-v3")
	if len(caps.Modes) != 2 || caps.MaxImages != 1 {
		t.Fatalf("能力声明没有透传出来: %+v", caps)
	}
	if got := video.VideoCapabilities("unknown"); len(got.Modes) != 0 {
		t.Fatalf("不认识的模型应返回零值能力, got %+v", got)
	}

	op, err := video.SubmitVideo(context.Background(), VideoRequest{
		Model: "kling-v3", Prompt: "a cat", Mode: VideoModeImageToVideo, Quality: "fast",
		DurationSeconds: 5, AspectRatio: "16:9",
		Images: []VideoImage{{URL: "https://example.com/cat.png", Role: VideoRoleFirstFrame}},
	})
	if err != nil {
		t.Fatalf("提交失败: %v", err)
	}
	if op.ID != "op-new" || op.Progress != 10 {
		t.Fatalf("operation = %+v", op)
	}
	if supplier.got.Mode != VideoModeImageToVideo || supplier.got.Quality != "fast" {
		t.Fatalf("供应商没收到中立参数: %+v", supplier.got)
	}
	if refs := supplier.got.ImagesByRole(VideoRoleFirstFrame); len(refs) != 1 {
		t.Fatalf("首帧素材 = %v", refs)
	}
}

// 参数不被模型接受时，错误必须能 errors.Is 回中立的 ErrInvalidRequest，
// 这样网关返回 400 时不需要认识这个供应商。
func TestNewSupplierRejectsUnsupportedModeAsInvalidRequest(t *testing.T) {
	supplier := &fakeVideoSupplier{models: map[string]VideoCapabilities{
		"kling-v3": {Modes: []string{VideoModeTextToVideo}},
	}}
	var video VideoEngine = supplier
	_, err := video.SubmitVideo(context.Background(), VideoRequest{
		Model: "kling-v3", Prompt: "a cat", Mode: VideoModeExtend,
	})
	if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("不支持的生成方式应报 ErrInvalidRequest, got %v", err)
	}
}
