package upstream

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestMiniMaxVideoNativeProtocol(t *testing.T) {
	var submitBody map[string]any
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v2/video_generation":
			if err := json.NewDecoder(r.Body).Decode(&submitBody); err != nil {
				t.Errorf("decode submit: %v", err)
			}
			_, _ = w.Write([]byte(`{"task_id":"task-123"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v2/query/video_generation/task-123":
			_, _ = w.Write([]byte(`{"task":{"id":"task-123","model":"MiniMax-H3","status":"succeeded","duration":5,"resolution":"768P","content":{"url":"` + srv.URL + `/out.mp4"}}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/out.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write([]byte("mp4-bytes"))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// 生产代码按 base_url 里的 MiniMax 域名识别原生协议；下面把域名替换为
	// 生产值，同时用自定义 transport 把真实 HTTP 请求重定位到本地服务器。
	up := New("test", srv.URL, "key", false, 0)
	up.baseURL = "https://api.minimax.io"
	// 真实 HTTP 请求仍打到上面的 httptest 服务器，只是域名标记按生产口径识别。
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{}).DialContext
	up.http = &http.Client{Transport: &minimaxTestTransport{base: srv.URL, baseTransport: transport}}
	op, err := up.SubmitVideo(context.Background(), VideoRequest{
		Model:           "MiniMax-H3",
		Prompt:          "hello",
		DurationSeconds: 5,
		ImageURLs:       []string{"https://example.com/first.png", "https://example.com/reference.png"},
	})
	if err != nil {
		t.Fatalf("SubmitVideo: %v", err)
	}
	if op.ID != "minimax:task-123" {
		t.Fatalf("operation ID = %q", op.ID)
	}
	if submitBody["model"] != "MiniMax-H3" || submitBody["ratio"] != "16:9" || submitBody["resolution"] != "768P" {
		t.Fatalf("submit body = %#v", submitBody)
	}
	if submitBody["first_frame_image"] != "https://example.com/first.png" {
		t.Fatalf("first_frame_image = %#v, want first reference image", submitBody["first_frame_image"])
	}
	content, ok := submitBody["content"].([]any)
	if !ok || len(content) != 1 {
		t.Fatalf("submit content = %#v", submitBody["content"])
	}
	item, ok := content[0].(map[string]any)
	if !ok || item["type"] != "text" || item["text"] != "hello" {
		t.Fatalf("submit content[0] = %#v", content[0])
	}

	polled, err := up.PollVideoForModel(context.Background(), op.ID, "MiniMax-H3")
	if err != nil {
		t.Fatalf("PollVideoForModel: %v", err)
	}
	if !polled.Done || polled.File == nil || polled.File.ID != srv.URL+"/out.mp4" {
		t.Fatalf("poll result = %+v", polled)
	}

	// 直接下载任务 ID 时，先查原生状态再取回真实文件 URL。
	stream, err := up.FetchVideoFileForModel(context.Background(), op.ID, "MiniMax-H3")
	if err != nil {
		t.Fatalf("FetchVideoFileForModel: %v", err)
	}
	defer stream.Body.Close()
	data, err := io.ReadAll(stream.Body)
	if err != nil {
		t.Fatalf("read stream: %v", err)
	}
	if string(data) != "mp4-bytes" {
		t.Fatalf("stream body = %q", data)
	}
}

func TestMiniMaxVideoDetection(t *testing.T) {
	cases := []struct {
		base, model string
		want        bool
	}{
		{"https://api.minimax.io/v1", "MiniMax-H3", true},
		{"https://api.minimax.io", "MiniMax-H3-Max", true},
		{"https://api.minimaxi.com", "MiniMax-H3-Lite", true},
		{"https://api.minimax.io/v1", "MiniMax-H3-Image", false},
		{"https://openrouter.ai/api", "MiniMax-H3", false},
		{"https://notminimax.io", "MiniMax-H3", false},
		{"https://api.minimax.io.evil.example", "MiniMax-H3", false},
		{"https://minimax.io@evil.example", "MiniMax-H3", false},
		{"https://api.minimax.io:443/v1", "MiniMax-H3", true},
		{"https://api.minimax.io./v1", "MiniMax-H3", true},
		{"https://evil.example/minimax.io/v1", "MiniMax-H3", false},
	}
	for _, tc := range cases {
		if got := isMiniMaxNativeVideo(tc.base, tc.model); got != tc.want {
			t.Errorf("isMiniMaxNativeVideo(%q,%q) = %v, want %v", tc.base, tc.model, got, tc.want)
		}
	}
}

func TestMiniMaxVideoBaseRespErrors(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v2/video_generation":
			_, _ = w.Write([]byte(`{"task_id":"task-err","base_resp":{"status_code":1004,"status_msg":"invalid api key"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v2/query/video_generation/task-404":
			_, _ = w.Write([]byte(`{"task":{"id":"task-404","status":"succeeded","content":{"url":"https://example.com/out.mp4"}},"base_resp":{"status_code":1002,"status_msg":"task not found"}}`))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	up := New("test", srv.URL, "key", false, 0)
	up.baseURL = "https://api.minimax.io"
	transport := http.DefaultTransport.(*http.Transport).Clone()
	up.http = &http.Client{Transport: &minimaxTestTransport{base: srv.URL, baseTransport: transport}}

	_, err := up.SubmitVideo(context.Background(), VideoRequest{
		Model: "MiniMax-H3", Prompt: "hello",
	})
	if err == nil || !strings.Contains(err.Error(), "1004") || !strings.Contains(err.Error(), "invalid api key") {
		t.Fatalf("SubmitVideo error = %v, want base_resp error", err)
	}

	_, err = up.PollVideoForModel(context.Background(), "minimax:task-404", "MiniMax-H3")
	if err == nil || !strings.Contains(err.Error(), "1002") || !strings.Contains(err.Error(), "task not found") {
		t.Fatalf("PollVideoForModel error = %v, want base_resp error", err)
	}
}

func TestMiniMaxVideoSucceededWithoutURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"task":{"id":"task-empty","model":"MiniMax-H3","status":"succeeded","duration":5,"resolution":"768P","content":{"url":""}}}`))
	}))
	defer srv.Close()

	up := New("test", srv.URL, "key", false, 0)
	up.baseURL = "https://api.minimax.io"
	transport := http.DefaultTransport.(*http.Transport).Clone()
	up.http = &http.Client{Transport: &minimaxTestTransport{base: srv.URL, baseTransport: transport}}

	op, err := up.PollVideoForModel(context.Background(), "minimax:task-empty", "MiniMax-H3")
	if err != nil {
		t.Fatalf("PollVideoForModel: %v", err)
	}
	if !op.Done || op.File != nil {
		t.Fatalf("operation = %+v, want done without file", op)
	}
	if op.Error == nil || !strings.Contains(op.Error.Message, "未返回视频地址") {
		t.Fatalf("operation error = %+v, want missing output error", op.Error)
	}
}

func TestMiniMaxVideoRatio(t *testing.T) {
	cases := map[string]string{
		"":          "16:9",
		"landscape": "16:9",
		"portrait":  "9:16",
		"square":    "1:1",
		"4:3":       "4:3",
		"3:4":       "3:4",
		"9:16":      "9:16",
		"21:9":      "21:9",
		"16:9":      "16:9",
		"weird":     "16:9",
	}
	for in, want := range cases {
		if got := minimaxVideoRatio(in); got != want {
			t.Errorf("minimaxVideoRatio(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMiniMaxVideoResolution(t *testing.T) {
	cases := []struct {
		resolution, size, want string
	}{
		{"", "", "768P"},
		{"1080p", "", "1080P"},
		{"2K", "", "2K"},
		{"4k", "", "4K"},
		{"1920x1080", "", "1080P"},
		{"3840×2160", "", "4K"},
		{"bogus", "1920x1080", "1080P"},
		{"", "1280x720", "768P"},
		{"", "1920x1080", "1080P"},
		{"", "2560x1440", "2K"},
		{"", "3840x2160", "4K"},
		{"", "1080P", "1080P"},
		{"", "bogus", "768P"},
		{"-1920x1080", "", "768P"},
		{"0x1080", "", "768P"},
		{"1920x-1080", "", "768P"},
		{"1920x0", "", "768P"},
	}
	for _, tc := range cases {
		if got := minimaxVideoResolution(tc.resolution, tc.size); got != tc.want {
			t.Errorf("minimaxVideoResolution(%q,%q) = %q, want %q",
				tc.resolution, tc.size, got, tc.want)
		}
	}
}

// minimaxTestTransport 把发给 api.minimax.io 的请求重定位到本地 httptest 服务器，
// 让测试既能保留真实 base_url 的判断逻辑，又不访问外网。
type minimaxTestTransport struct {
	base          string
	baseTransport http.RoundTripper
}

func (t *minimaxTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	target, err := url.Parse(t.base)
	if err != nil {
		return nil, err
	}
	clone.URL.Scheme = target.Scheme
	clone.URL.Host = target.Host
	clone.Host = target.Host
	return t.baseTransport.RoundTrip(clone)
}
