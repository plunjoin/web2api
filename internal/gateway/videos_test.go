package gateway

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"web2api/internal/engine"
)

func TestVideoCreateSecondsOmitsDefault(t *testing.T) {
	if got := videoCreateSeconds(videoCreateRequest{}); got != 0 {
		t.Fatalf("未给时长时应为 0（沿用模型默认）, got %d", got)
	}
}

func TestVideoCreateSecondsAliases(t *testing.T) {
	cases := []struct {
		name string
		req  videoCreateRequest
		want int
	}{
		{name: "duration_seconds", req: videoCreateRequest{DurationSeconds: 8}, want: 8},
		{name: "seconds int", req: videoCreateRequest{Seconds: json.RawMessage(`8`)}, want: 8},
		{name: "seconds string", req: videoCreateRequest{Seconds: json.RawMessage(`"6"`)}, want: 6},
		{name: "seconds 8s", req: videoCreateRequest{Seconds: json.RawMessage(`"8s"`)}, want: 8},
		{name: "duration 8s", req: videoCreateRequest{Duration: json.RawMessage(`"8s"`)}, want: 8},
		{name: "duration_seconds wins", req: videoCreateRequest{DurationSeconds: 4, Seconds: json.RawMessage(`8`)}, want: 4},
	}
	for _, tc := range cases {
		if got := videoCreateSeconds(tc.req); got != tc.want {
			t.Errorf("%s = %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestVideoCreateAspectCamelCase(t *testing.T) {
	req := videoCreateRequest{AspectRatioAlt: "9:16"}
	if got := videoCreateAspect(req); got != "9:16" {
		t.Fatalf("aspectRatio = %q, want 9:16", got)
	}
	req.AspectRatio = "16:9"
	if got := videoCreateAspect(req); got != "16:9" {
		t.Fatalf("aspect_ratio should win, got %q", got)
	}
}

func TestVideoBillSecondsPrefersResolved(t *testing.T) {
	if got := videoBillSeconds(0, "8"); got != 8 {
		t.Fatalf("resolved seconds = %d, want 8", got)
	}
	if got := videoBillSeconds(4, "8"); got != 4 {
		t.Fatalf("explicit request should win, got %d", got)
	}
	if got := videoBillSeconds(0, ""); got != 4 {
		t.Fatalf("last-resort default = %d, want 4", got)
	}
}

func TestVideoResponseProgressAndFailure(t *testing.T) {
	created := time.Unix(1760000000, 0)
	raw, err := json.Marshal(newVideoResponse(engine.VideoOperation{
		ID: "video_abc123", Model: "veo-3.1",
	}, "veo-3.1", created))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"progress":0`) {
		t.Fatalf("创建响应应固定返回 progress:0: %s", raw)
	}

	raw, err = json.Marshal(newVideoResponse(engine.VideoOperation{
		ID: "video_abc123", Model: "veo-3.1", Done: true,
	}, "veo-3.1", created))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"status":"failed"`) || !strings.Contains(string(raw), `"error"`) {
		t.Fatalf("失败任务应带默认 error: %s", raw)
	}

	raw, err = json.Marshal(newVideoResponse(engine.VideoOperation{
		ID: "video_abc123", Model: "veo-3.1", Progress: 142,
	}, "veo-3.1", created))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"progress":100`) {
		t.Fatalf("进度应限制在 0 到 100: %s", raw)
	}
}

func TestVideoExtendRequested(t *testing.T) {
	if !videoExtendRequested(videoCreateRequest{Mode: "extend"}) {
		t.Fatal("mode=extend 应识别为续写")
	}
	if !videoExtendRequested(videoCreateRequest{Video: "https://example.com/a.mp4"}) {
		t.Fatal("video 应识别为续写")
	}
	if videoExtendRequested(videoCreateRequest{Mode: "text_to_video"}) {
		t.Fatal("普通文生视频不应被当成续写")
	}
}
