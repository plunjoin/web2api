package gateway

import (
	"encoding/json"
	"testing"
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
