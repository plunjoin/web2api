package gateway

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"web2api/internal/config"
	"web2api/internal/engine"
	"web2api/internal/engine/custom"
	"web2api/internal/logging"
	"web2api/internal/model"
	"web2api/internal/provider"
	"web2api/internal/store"
)

// musicUpstream 是「按统一规范接音乐」的第三方上游。
//
// 它只认中立请求字段（prompt / lyrics / bpm / duration / seed…），
// 返回统一规范要求的 data[] 结构——这就是统一规范对供应商的约束。
type musicUpstream struct {
	// gotBody 收到的请求体（用于断言网关原样转发）。
	gotBody map[string]any
	// clips   返回的片段。
	clips []map[string]any
	// status  非 0 时直接返回该状态码。
	status int
	// raw     非空时原样返回这段响应体（覆盖非 JSON 的情况）。
	raw string
}

func (u *musicUpstream) models() []map[string]any {
	return []map[string]any{{"id": "lyria-test"}}
}

func (u *musicUpstream) handler(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": u.models()})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/music/generations":
		_ = json.NewDecoder(r.Body).Decode(&u.gotBody)
		if u.status != 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(u.status)
			_, _ = w.Write([]byte(`{"error":{"message":"upstream says no","type":"invalid_request_error"}}`))
			return
		}
		if u.raw != "" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(u.raw))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": u.clips})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// newMusicGateway 装一个「custom 第三方 Key」的音乐网关。
func newMusicGateway(t *testing.T, up *musicUpstream) *Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(up.handler))
	t.Cleanup(srv.Close)

	st, err := store.Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	// 先关库再删临时目录，否则 Windows 上文件仍被占用，清理会失败。
	t.Cleanup(func() { _ = st.Close() })
	cfg := &config.Config{}
	cfg.Engines.Custom.Enabled = true
	mgr, err := provider.NewManager(cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	eng, ok := mgr.Engines()["custom"].(*custom.Engine)
	if !ok {
		t.Fatal("custom 引擎未装配")
	}
	if err := eng.AddAccount("test", "test", custom.Credentials{
		BaseURL: srv.URL, APIKey: "test", Models: []string{"lyria-test"},
	}); err != nil {
		t.Fatal(err)
	}
	return &Server{mgr: mgr, st: st, logger: logging.Default()}
}

// TestMusicGenerationUnifiedResponse 确认音乐生成返回统一规范的响应结构。
//
// 这是统一规范的核心断言：无论底层供应商是谁，调用方拿到的都是
// created / model / data[] / usage / music 这一个结构。
func TestMusicGenerationUnifiedResponse(t *testing.T) {
	up := &musicUpstream{clips: []map[string]any{
		{"index": 0, "variant": "A", "clip_id": "clip-a", "title": "第一首", "url": "https://example.com/a.m4a", "duration": 61.5},
		{"index": 1, "variant": "B", "clip_id": "clip-b", "title": "第二首", "url": "https://example.com/b.m4a", "duration": 59},
	}}
	s := newMusicGateway(t, up)

	req := httptest.NewRequest(http.MethodPost, "/v1/music/generations",
		bytes.NewBufferString(`{"model":"lyria-test","prompt":"lofi piano","lyrics":"la la","bpm":90,"duration":90,"seed":7}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.handleMusicGeneration(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	var got engine.MusicResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("响应不是合法 JSON: %v; body=%s", err, rec.Body.String())
	}
	if got.Model != "lyria-test" {
		t.Fatalf("model = %q", got.Model)
	}
	if got.Created == 0 {
		t.Fatal("created 不应为空")
	}
	if len(got.Data) != 2 {
		t.Fatalf("data 长度 = %d, want 2; body=%s", len(got.Data), rec.Body.String())
	}
	if got.Data[0].Variant != "A" || got.Data[1].Variant != "B" {
		t.Fatalf("片段没原样返回: %+v", got.Data)
	}
	// index 由网关按顺序重排，引擎不负责。
	if got.Data[0].Index != 0 || got.Data[1].Index != 1 {
		t.Fatalf("index 不对: %+v", got.Data)
	}
	// 元信息按请求回填：调用方能从响应里看到自己传了什么。
	if got.Music.BPM != 90 || got.Music.DurationSeconds != 90 || got.Music.Seed == nil || *got.Music.Seed != 7 {
		t.Fatalf("music 元信息没回填: %+v", got.Music)
	}
	if got.Music.SoundPrompt != "lofi piano, 90 bpm" {
		t.Fatalf("sound_prompt = %q", got.Music.SoundPrompt)
	}
	if got.Music.LyricsText == "" || !strings.Contains(got.Music.LyricsText, "la la") {
		t.Fatalf("lyrics_text = %q", got.Music.LyricsText)
	}
	if got.Music.SelectedModel != "lyria-test" {
		t.Fatalf("selected_model = %q", got.Music.SelectedModel)
	}
	if got.Music.Instrumental {
		t.Fatal("给了歌词时 instrumental 不应为 true")
	}

	// 上游拿到的是中立请求字段：网关原样转发，不替供应商改字段。
	if up.gotBody["prompt"] != "lofi piano, 90 bpm" {
		t.Fatalf("上游收到的 prompt = %v", up.gotBody["prompt"])
	}
	if up.gotBody["lyrics"] != "la la" {
		t.Fatalf("上游收到的 lyrics = %v", up.gotBody["lyrics"])
	}
	if up.gotBody["bpm"] != float64(90) {
		t.Fatalf("上游收到的 bpm = %v", up.gotBody["bpm"])
	}
	if up.gotBody["duration"] != float64(90) {
		t.Fatalf("上游收到的 duration = %v", up.gotBody["duration"])
	}
	if up.gotBody["seed"] != float64(7) {
		t.Fatalf("上游收到的 seed = %v", up.gotBody["seed"])
	}
}

// TestMusicGenerationUnifiedResponseOnAudioPath 确认 /v1/audio/generations
// 与 /v1/music/generations 返回完全一致的结构（同一个处理器）。
func TestMusicGenerationUnifiedResponseOnAudioPath(t *testing.T) {
	up := &musicUpstream{clips: []map[string]any{
		{"index": 0, "url": "https://example.com/a.m4a"},
	}}
	s := newMusicGateway(t, up)

	req := httptest.NewRequest(http.MethodPost, "/v1/audio/generations",
		bytes.NewBufferString(`{"model":"lyria-test","prompt":"jazz"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.handleMusicGeneration(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var got engine.MusicResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Model != "lyria-test" || len(got.Data) != 1 {
		t.Fatalf("响应结构不对: %+v", got)
	}
	if got.Music.SoundPrompt != "jazz" {
		t.Fatalf("sound_prompt = %q", got.Music.SoundPrompt)
	}
}

// TestMusicGenerationInlineBinaryResponse 确认 response_format 要字节时直接给音频。
//
// 网关没有 http.Client：引擎取不到时退回片段里的内联音频。
func TestMusicGenerationInlineBinaryResponse(t *testing.T) {
	inline := base64.StdEncoding.EncodeToString([]byte("ID3-inlined"))
	up := &musicUpstream{clips: []map[string]any{
		{"index": 0, "b64_json": inline, "mime_type": "audio/mpeg"},
	}}
	s := newMusicGateway(t, up)

	req := httptest.NewRequest(http.MethodPost, "/v1/music/generations",
		bytes.NewBufferString(`{"model":"lyria-test","prompt":"jazz","response_format":"mp3"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.handleMusicGeneration(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "audio/mpeg" {
		t.Fatalf("content-type = %q", got)
	}
	if got := string(rec.Body.Bytes()); got != "ID3-inlined" {
		t.Fatalf("body = %q", got)
	}
}

// TestMusicGenerationUpstreamErrorIsPropagated 确认上游明确报错时原样返回状态码，
// 而不是把它说成「网关生成失败」。
func TestMusicGenerationUpstreamErrorIsPropagated(t *testing.T) {
	up := &musicUpstream{status: http.StatusBadRequest}
	s := newMusicGateway(t, up)

	req := httptest.NewRequest(http.MethodPost, "/v1/music/generations",
		bytes.NewBufferString(`{"model":"lyria-test","prompt":"jazz"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.handleMusicGeneration(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "upstream says no") {
		t.Fatalf("上游错误体未原样返回: %s", rec.Body.String())
	}
}

// TestMusicGenerationInvalidRequestIs400 确认参数错误返回 400 而不是 502。
func TestMusicGenerationInvalidRequestIs400(t *testing.T) {
	s := newMusicGateway(t, &musicUpstream{clips: []map[string]any{{"index": 0, "url": "https://example.com/a.m4a"}}})

	// bpm 超出范围：解析阶段就拒。
	req := httptest.NewRequest(http.MethodPost, "/v1/music/generations",
		bytes.NewBufferString(`{"model":"lyria-test","prompt":"jazz","bpm":1000}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.handleMusicGeneration(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	var got model.ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Error.Type != "invalid_request_error" {
		t.Fatalf("error.type = %q", got.Error.Type)
	}
}
