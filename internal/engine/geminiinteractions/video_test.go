package geminiinteractions

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"web2api/internal/config"
	"web2api/internal/engine"
)

func newTestEngine(t *testing.T, handler http.Handler) *Engine {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	cfg := config.GeminiAPIConfig{Enabled: true, BaseURL: server.URL, APIKey: "test-key"}
	e, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	e.dir = t.TempDir()
	return e
}

func TestSubmitVideoTranslatesRequest(t *testing.T) {
	var got map[string]any
	e := newTestEngine(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1beta/interactions" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		if r.URL.Query().Get("key") != "test-key" {
			t.Errorf("missing api key: %s", r.URL.RawQuery)
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &got)
		_, _ = io.WriteString(w, `{"id":"v1_test","status":"queued","model":"gemini-omni-1.2-flash"}`)
	}))
	image := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("png"))
	op, err := e.SubmitVideo(context.Background(), engine.VideoRequest{
		Model:           DefaultModel,
		Prompt:          "a cat playing piano",
		AspectRatio:     "9:16",
		Resolution:      "1080p",
		DurationSeconds: 8,
		Images:          []engine.VideoImage{{URL: image, Role: engine.VideoRoleFirstFrame}},
	})
	if err != nil {
		t.Fatalf("SubmitVideo: %v", err)
	}
	if op.ID != "v1_test" || op.Model != DefaultModel {
		t.Fatalf("unexpected op: %+v", op)
	}
	if got["model"] != DefaultModel || got["background"] != true || got["store"] != true {
		t.Fatalf("bad request envelope: %v", got)
	}
	inputs, _ := got["input"].([]any)
	if len(inputs) != 2 || inputs[0].(map[string]any)["type"] != "image" || inputs[1].(map[string]any)["type"] != "text" {
		t.Fatalf("bad input parts: %v", inputs)
	}
	format, _ := got["response_format"].(map[string]any)
	if format["duration"] != "8s" || format["aspect_ratio"] != "9:16" || format["resolution"] != "1080p" {
		t.Fatalf("bad response_format: %v", format)
	}
}

func TestSubmitVideoRejectsUnsupportedModel(t *testing.T) {
	e := newTestEngine(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("upstream should not be called")
	}))
	_, err := e.SubmitVideo(context.Background(), engine.VideoRequest{Model: "sora-2", Prompt: "x"})
	if !errors.Is(err, engine.ErrInvalidRequest) {
		t.Fatalf("expected invalid request, got %v", err)
	}
}

func TestPollAndFetchInlineVideo(t *testing.T) {
	videoBytes := []byte("fake mp4 payload")
	data64 := base64.StdEncoding.EncodeToString(videoBytes)
	response := `{"id":"v1_test","status":"completed","model":"gemini-omni-1.2-flash","steps":[{"type":"model_output","content":[{"type":"video","mime_type":"video/mp4","data":"` + data64 + `"}]}]}`
	e := newTestEngine(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1beta/interactions/v1_test" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		_, _ = io.WriteString(w, response)
	}))
	e.mu.Lock()
	e.pending["v1_test"] = pendingVideo{Model: DefaultModel, Seconds: "8s", Size: "16:9 720p"}
	e.mu.Unlock()
	op, err := e.PollVideo(context.Background(), "v1_test")
	if err != nil {
		t.Fatalf("PollVideo: %v", err)
	}
	if !op.Done || op.File == nil || op.File.ID != "v1_test" {
		t.Fatalf("unexpected op: %+v", op)
	}
	if op.Seconds != "8s" || op.Size != "16:9 720p" {
		t.Fatalf("pending metadata lost: %+v", op)
	}
	stream, err := e.FetchVideoFile(context.Background(), op.File.ID)
	if err != nil {
		t.Fatalf("FetchVideoFile: %v", err)
	}
	defer stream.Body.Close()
	got, _ := io.ReadAll(stream.Body)
	if string(got) != string(videoBytes) {
		t.Fatalf("video bytes mismatch: %q", got)
	}
}

func TestParseInteractionFailure(t *testing.T) {
	op, _, err := parseInteraction([]byte(`{"id":"v1_x","status":"failed","errors":[{"code":"safety","message":"blocked"}]}`), "v1_x")
	if err != nil {
		t.Fatal(err)
	}
	if !op.Done || op.Error == nil || op.Error.Code != "safety" || op.Error.Message != "blocked" {
		t.Fatalf("unexpected op: %+v", op)
	}
}

func TestModelAliases(t *testing.T) {
	for _, name := range []string{DefaultModel, LegacyModel, "models/" + DefaultModel} {
		if _, ok := resolveModel(name); !ok {
			t.Errorf("model %q not recognized", name)
		}
	}
	if _, ok := resolveModel("gemini-2.5-pro"); ok {
		t.Error("chat model should not be recognized as video")
	}
}

func TestBuildInteractionRequestRejectsBadImage(t *testing.T) {
	item, _ := resolveModel(DefaultModel)
	_, err := buildInteractionRequest(item, engine.VideoRequest{
		Prompt: "x", Images: []engine.VideoImage{{URL: "ftp://example.com/a.png"}},
	})
	if !errors.Is(err, engine.ErrInvalidRequest) || !strings.Contains(err.Error(), "data URI") {
		t.Fatalf("expected invalid image error, got %v", err)
	}
}

func TestBuildInteractionRequestFallsBackToSize(t *testing.T) {
	item, _ := resolveModel(DefaultModel)
	payload, err := buildInteractionRequest(item, engine.VideoRequest{
		Prompt: "x", Size: "1080p", AspectRatio: "9:16", DurationSeconds: 4,
	})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	format, _ := payload["response_format"].(map[string]any)
	if format["resolution"] != "1080p" || format["duration"] != "4s" || format["aspect_ratio"] != "9:16" {
		t.Fatalf("size should be used as resolution tier, got %v", format)
	}
	payload, err = buildInteractionRequest(item, engine.VideoRequest{
		Prompt: "x", Resolution: "720p", Size: "1080p",
	})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	format, _ = payload["response_format"].(map[string]any)
	if format["resolution"] != "720p" {
		t.Fatalf("explicit resolution should win over size, got %v", format)
	}
}
