package flowmusic

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"web2api/internal/engine"
	"web2api/internal/model"
)

const testModel = "flowmusic-lyria-3.5"

func readyEngine(t *testing.T) (*mockFlow, *Engine, *fakeStore) {
	t.Helper()
	m := newMockFlow(t)
	e, fs := newTestEngine(t, m)
	addReady(t, e, Credentials{RefreshToken: "rt-initial"})
	return m, e, fs
}

func TestGenerateReturnsBothVersions(t *testing.T) {
	m, e, _ := readyEngine(t)
	req := mustParse(t, `{"model":"`+testModel+`","prompt":"short lofi piano loop","bpm":90,"seed":12345,"duration":90}`)
	res, err := e.Generate(context.Background(), req)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if len(res.Clips) != 2 {
		t.Fatalf("应返回两首, got %d: %+v", len(res.Clips), res.Clips)
	}
	a, b := res.Clips[0], res.Clips[1]
	if a.Index != 0 || a.Variant != "a" || a.ClipID != "clip-a-1" || b.Index != 1 || b.Variant != "b" || b.ClipID != "clip-b-1" {
		t.Fatalf("A/B 不对: %+v / %+v", a, b)
	}
	if a.AudioURL != "https://storage.example.test/clips/clip-a-1.m4a" || a.URL != a.AudioURL || a.MIMEType != "audio/mp4" || a.Duration != 61.5 || a.WavURL == "" {
		t.Fatalf("clip 字段不对: %+v", a)
	}
	if res.Meta.ABTestID != "ab-1" || res.Meta.SelectedModel != "Lyria 3.5" || res.Meta.SoundPrompt != "short lofi piano loop, 90 bpm" || len(res.Warnings) != 0 {
		t.Fatalf("result 元数据不对: %+v", res.Meta)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.toolCalls) != 1 {
		t.Fatalf("tool-call 次数 = %d", len(m.toolCalls))
	}
	tc := m.toolCalls[0]
	if tc["conversation_id"] != "conv-test" {
		t.Fatalf("应使用新建的会话: %v", tc["conversation_id"])
	}
	cc := tc["client_context"].(map[string]any)
	if cc["selected_model"] != "Lyria 3.5" {
		t.Fatalf("selected_model = %v", cc["selected_model"])
	}
	args := tc["part"].(map[string]any)["args"].(map[string]any)
	if args["seed"] != float64(12345) || args["sound_prompt"] != "short lofi piano loop, 90 bpm" {
		t.Fatalf("args = %+v", args)
	}
	if m.statusCalls["op-a-1"] < 2 || m.statusCalls["op-b-1"] < 2 {
		t.Fatalf("应轮询到 complete（首个 404 视为未就绪）: %+v", m.statusCalls)
	}
}

func TestFixedConversationID(t *testing.T) {
	m := newMockFlow(t)
	e, _ := newTestEngine(t, m)
	addReady(t, e, Credentials{RefreshToken: "rt-initial", ConversationID: "conv-fixed"})
	if _, err := e.Generate(context.Background(), mustParse(t, `{"model":"`+testModel+`","prompt":"x"}`)); err != nil {
		t.Fatal(err)
	}
	if got := m.toolCalls[0]["conversation_id"]; got != "conv-fixed" {
		t.Fatalf("conversation_id = %v", got)
	}
}

func TestRefreshRotationPersisted(t *testing.T) {
	m, e, fs := readyEngine(t)
	if got := fs.last(); got.RefreshToken != "rt-rotated-1" || got.AccessToken != "at-1" || got.ExpiresAt == 0 {
		t.Fatalf("首刷后应回写轮换后的 refresh_token: %+v", got)
	}
	// 让 access_token 过期，下一次请求必须用 rt-rotated-1（而不是已作废的 rt-initial）去换。
	acc := e.accounts[0]
	acc.mu.Lock()
	acc.expiresAt = time.Now().Add(-time.Minute)
	acc.mu.Unlock()
	if _, err := e.Generate(context.Background(), mustParse(t, `{"model":"`+testModel+`","prompt":"x"}`)); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if got := fs.last(); got.RefreshToken != "rt-rotated-2" {
		t.Fatalf("第二次轮换未回写: %+v", got)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.refreshCalls != 2 {
		t.Fatalf("refresh 次数 = %d（旧 token 不应被重放）", m.refreshCalls)
	}
	for _, w := range fs.writes {
		if strings.Contains(w, "cookie") || strings.Contains(w, "session") {
			t.Fatalf("回写内容含导入字段: %s", w)
		}
	}
}

func TestConcurrentRefreshSingleFlight(t *testing.T) {
	m, e, _ := readyEngine(t)
	acc := e.accounts[0]
	acc.mu.Lock()
	acc.expiresAt = time.Now().Add(-time.Minute)
	acc.mu.Unlock()
	m.mu.Lock()
	before := m.refreshCalls
	m.mu.Unlock()

	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := e.token(context.Background(), acc); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("并发取 token 失败: %v", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.refreshCalls-before != 1 {
		t.Fatalf("并发刷新应单飞, 实际刷新 %d 次", m.refreshCalls-before)
	}
}

func TestRetryOn401(t *testing.T) {
	m, e, fs := readyEngine(t)
	m.mu.Lock()
	m.unauthorized = 1
	m.mu.Unlock()
	res, err := e.Generate(context.Background(), mustParse(t, `{"model":"`+testModel+`","prompt":"x"}`))
	if err != nil || len(res.Clips) != 2 {
		t.Fatalf("401 后应强制刷新并重试成功: %v %+v", err, res)
	}
	if fs.last().RefreshToken != "rt-rotated-2" {
		t.Fatalf("401 触发的刷新未回写: %+v", fs.last())
	}
}

func TestRefreshRejectedNeedsReimport(t *testing.T) {
	m := newMockFlow(t)
	e, _ := newTestEngine(t, m)
	if err := e.AddAccount("1", "test", Credentials{RefreshToken: "rt-already-used"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st := e.AccountStates()
		if len(st) == 1 && st[0].Status == "error" {
			if !strings.Contains(st[0].Detail, "重新导入") {
				t.Fatalf("应提示重新导入: %q", st[0].Detail)
			}
			if e.Ready() {
				t.Fatalf("刷新失败的账号不应就绪")
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("未记录刷新失败: %+v", e.AccountStates())
}

func TestToolCallFailureRetriedOnce(t *testing.T) {
	m, e, _ := readyEngine(t)
	m.streamFor = func(n int) string {
		if n == 1 {
			return failureStream()
		}
		return m.successStream(n)
	}
	res, err := e.Generate(context.Background(), mustParse(t, `{"model":"`+testModel+`","prompt":"x"}`))
	if err != nil || len(res.Clips) != 2 {
		t.Fatalf("应自动重试成功: %v %+v", err, res)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "tool_call_failure") {
		t.Fatalf("warnings = %v", res.Warnings)
	}
	id := func(i int) any { return m.toolCalls[i]["part"].(map[string]any)["tool_call_id"] }
	if len(m.toolCalls) != 2 || id(0) == id(1) {
		t.Fatalf("重试应换新的 tool_call_id: %d calls", len(m.toolCalls))
	}
}

func TestToolCallFailureTwiceNoFailover(t *testing.T) {
	m := newMockFlow(t)
	m.streamFor = func(int) string { return failureStream() }
	e, _ := newTestEngine(t, m)
	addReady(t, e, Credentials{RefreshToken: "rt-initial"})
	_, err := e.Generate(context.Background(), mustParse(t, `{"model":"`+testModel+`","prompt":"x"}`))
	var fe *Error
	if !errors.As(err, &fe) || fe.Kind != kindToolCallFailure || fe.HTTPStatus() != http.StatusBadGateway {
		t.Fatalf("err = %v", err)
	}
	if code, ok := engine.StatusOf(err); !ok || code != http.StatusBadGateway {
		t.Fatalf("StatusOf = %d %v", code, ok)
	}
	if len(m.toolCalls) != 2 {
		t.Fatalf("最多 2 次 tool-call, got %d", len(m.toolCalls))
	}
}

func TestSingleVersionWarns(t *testing.T) {
	m, e, _ := readyEngine(t)
	m.omitB = true
	res, err := e.Generate(context.Background(), mustParse(t, `{"model":"`+testModel+`","prompt":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Clips) != 1 || res.Clips[0].Variant != "a" {
		t.Fatalf("clips = %+v", res.Clips)
	}
	if len(res.Warnings) == 0 || !strings.Contains(strings.Join(res.Warnings, "|"), "一个版本") {
		t.Fatalf("应带 warning: %v", res.Warnings)
	}
}

func TestUnknownModelAndNotReady(t *testing.T) {
	m := newMockFlow(t)
	e, _ := newTestEngine(t, m)
	if _, err := e.Generate(context.Background(), mustParse(t, `{"model":"`+testModel+`","prompt":"x"}`)); err == nil {
		t.Fatalf("无账号时应报不可用")
	}
	_, e2, _ := readyEngine(t)
	if _, err := e2.Generate(context.Background(), mustParse(t, `{"model":"flowmusic-nope","prompt":"x"}`)); !engine.IsModelNotFound(err) {
		t.Fatalf("未知模型应 ModelNotFound: %v", err)
	}
}

func TestServeMusicGenerationJSON(t *testing.T) {
	_, e, _ := readyEngine(t)
	rec := httptest.NewRecorder()
	body := `{"model":"` + testModel + `","prompt":"short lofi piano loop","bpm":90,"seed":12345,"duration":30}`
	if err := e.ServeMusicGeneration(context.Background(), "/v1/music/generations", []byte(body), rec); err != nil {
		t.Fatalf("ServeMusicGeneration: %v", err)
	}
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("status=%d ct=%q", rec.Code, rec.Header().Get("Content-Type"))
	}
	var out struct {
		Created  int64    `json:"created"`
		Model    string   `json:"model"`
		Data     []Clip   `json:"data"`
		Warnings []string `json:"warnings"`
		Music    struct {
			SelectedModel   string `json:"selected_model"`
			SoundPrompt     string `json:"sound_prompt"`
			LyricsText      string `json:"lyrics_text"`
			DurationSeconds any    `json:"duration_seconds"`
			BPM             int    `json:"bpm"`
			Seed            int64  `json:"seed"`
			ABTestID        string `json:"a_b_test_id"`
		} `json:"music"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应不是 JSON: %v %s", err, rec.Body.String())
	}
	if out.Model != testModel || len(out.Data) != 2 || out.Data[1].Variant != "B" || out.Created == 0 {
		t.Fatalf("out = %+v", out)
	}
	// 统一规范：index 由网关按顺序重排、variant 大写。
	if out.Data[0].Index != 0 || out.Data[1].Index != 1 {
		t.Fatalf("index 未重新编号: %+v", out.Data)
	}
	if len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "60") {
		t.Fatalf("时长被夹紧应有 warning: %v", out.Warnings)
	}
	if out.Music.SelectedModel != "Lyria 3.5" || out.Music.LyricsText != "[Instrumental]\n[End - 1:00]" || out.Music.DurationSeconds != float64(60) || out.Music.BPM != 90 || out.Music.Seed != 12345 || out.Music.ABTestID != "ab-1" {
		t.Fatalf("music 元数据 = %+v", out.Music)
	}

	// 参数错误 → InvalidRequest，不打上游。
	err := e.ServeMusicGeneration(context.Background(), "/v1/music/generations", []byte(`{"model":"`+testModel+`","prompt":"x","seed":-1}`), httptest.NewRecorder())
	if !errors.Is(err, engine.ErrInvalidRequest) {
		t.Fatalf("err = %v", err)
	}
}

func TestChatReturnsBothLinks(t *testing.T) {
	_, e, _ := readyEngine(t)
	res, err := e.Chat(context.Background(), model.ChatRequest{Model: testModel, Messages: []model.ChatMessage{{Role: "user", Content: "calm ambient pad"}}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(res.Text, "https://storage.example.test/clips/") != 2 {
		t.Fatalf("Chat 应给两个音频链接: %s", res.Text)
	}
}

func TestModelsCatalog(t *testing.T) {
	_, e, _ := readyEngine(t)
	ms, err := e.RefreshCatalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, mi := range ms {
		ids[mi.ID] = true
		if mi.Kind != "music" {
			t.Fatalf("kind = %q", mi.Kind)
		}
	}
	if !ids["flowmusic-lyria-3.5"] || !ids["flowmusic-lyria-3-pro"] {
		t.Fatalf("models = %+v", ms)
	}
	if got, _ := e.selectedModel("flowmusic-lyria-3-pro"); got != "Lyria 3 Pro" {
		t.Fatalf("selectedModel = %q", got)
	}
	if ModelIDFor("Lyria 4 Ultra") != "flowmusic-lyria-4-ultra" {
		t.Fatalf("ModelIDFor = %q", ModelIDFor("Lyria 4 Ultra"))
	}
}

func TestClassifyHTTP(t *testing.T) {
	h := http.Header{}
	h.Set("cf-mitigated", "challenge")
	cases := []struct {
		status int
		header http.Header
		body   string
		kind   string
		code   int
	}{
		{403, h, "", kindCloudflare, 503},
		{403, http.Header{}, "<html><title>Just a moment...</title>", kindCloudflare, 503},
		{429, http.Header{}, "", kindRateLimit, 429},
		{401, http.Header{}, "", kindAuth, 502},
		{402, http.Header{}, `{"detail":"insufficient credits"}`, kindQuota, 402},
		{500, http.Header{}, "boom", kindUpstream, 502},
	}
	for _, c := range cases {
		err := classifyHTTP(&http.Response{StatusCode: c.status, Header: c.header}, []byte(c.body))
		if err.Kind != c.kind || err.HTTPStatus() != c.code {
			t.Fatalf("classifyHTTP(%d, %q) = %s/%d, want %s/%d", c.status, c.body, err.Kind, err.HTTPStatus(), c.kind, c.code)
		}
	}
}

func TestServeMusicGenerationBinary(t *testing.T) {
	m, e, _ := readyEngine(t)
	m.audioBase = m.srv.URL + "/audio/"
	for format, want := range map[string]string{"wav": "RIFF-fake-wav", "m4a": "fake-m4a"} {
		rec := httptest.NewRecorder()
		body := `{"model":"` + testModel + `","prompt":"x","response_format":"` + format + `"}`
		if err := e.ServeMusicGeneration(context.Background(), "/v1/music/generations", []byte(body), rec); err != nil {
			t.Fatalf("%s: %v", format, err)
		}
		if rec.Body.String() != want || rec.Header().Get("X-Web2api-Music-Clip-Count") != "2" {
			t.Fatalf("%s: body=%q headers=%v", format, rec.Body.String(), rec.Header())
		}
	}
}

func TestDurationValueShapes(t *testing.T) {
	cases := []struct {
		raw  string
		want float64
	}{
		{"62.5", 62.5},
		{"\"90\"", 90},
		{"\"1:30\"", 90},
		{"\"0:45.5\"", 45.5},
		{`{"status":"complete","value":61.5}`, 61.5},
		{`{"status":"complete","value":{"seconds":61.5}}`, 61.5},
		{`{"status":"pending"}`, 0},
		{"null", 0},
		{"", 0},
	}
	for _, c := range cases {
		var raw json.RawMessage
		if c.raw != "" {
			raw = json.RawMessage(c.raw)
		}
		if got := durationValue(raw); got != c.want {
			t.Fatalf("durationValue(%s)=%v want %v", c.raw, got, c.want)
		}
	}
}

func TestCoverArrivesAfterAudio(t *testing.T) {
	m, e, _ := readyEngine(t)
	m.imageAfter = 3
	res, err := e.Generate(context.Background(), mustParse(t, `{"model":"`+testModel+`","prompt":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Clips) == 0 || res.Clips[0].ImageURL == "" {
		t.Fatalf("等几轮后应拿到封面: %+v", res.Clips)
	}
	if want := "https://storage.example.test/assets/clip-a-1.jpg"; res.Clips[0].ImageURL != want {
		t.Fatalf("image_url = %q", res.Clips[0].ImageURL)
	}
	m.mu.Lock()
	n := m.clipsCalls
	m.mu.Unlock()
	if n < 3 {
		t.Fatalf("应至少轮询 3 次 /clips, got %d", n)
	}
}

func TestCoverTimeoutStillReturnsAudio(t *testing.T) {
	m, e, _ := readyEngine(t)
	m.omitImage = true
	e.imageWait = 20 * time.Millisecond
	// 不改 publicAssetBase，兜底会打到默认 GCS（测试环境应 404 / 失败），于是走告警。
	res, err := e.Generate(context.Background(), mustParse(t, `{"model":"`+testModel+`","prompt":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Clips) == 0 || res.Clips[0].AudioURL == "" {
		t.Fatalf("没有封面也应返回音频: %+v", res.Clips)
	}
	if res.Clips[0].ImageURL != "" {
		t.Fatalf("不应填入封面: %q", res.Clips[0].ImageURL)
	}
	if !strings.Contains(strings.Join(res.Warnings, "|"), "封面尚未生成") {
		t.Fatalf("应提示封面未就绪: %v", res.Warnings)
	}
}

func TestCoverPublicAssetFallback(t *testing.T) {
	m, e, _ := readyEngine(t)
	m.omitImage = true
	e.imageWait = 20 * time.Millisecond
	e.publicAssetBase = m.srv.URL + "/assets/"
	res, err := e.Generate(context.Background(), mustParse(t, `{"model":"`+testModel+`","prompt":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	want := m.srv.URL + "/assets/op-a-1.jpg"
	if len(res.Clips) == 0 || res.Clips[0].ImageURL != want {
		t.Fatalf("应从 operation_id 公开地址兜底: %+v", res.Clips)
	}
	if strings.Contains(strings.Join(res.Warnings, "|"), "封面尚未生成") {
		t.Fatalf("兜底成功时不应再告警封面缺失: %v", res.Warnings)
	}
}

func TestGenerateIncludesImageWhenReady(t *testing.T) {
	_, e, _ := readyEngine(t)
	res, err := e.Generate(context.Background(), mustParse(t, `{"model":"`+testModel+`","prompt":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	if res.Clips[0].ImageURL != "https://storage.example.test/assets/clip-a-1.jpg" {
		t.Fatalf("第一次 /clips 就有封面时应直接返回: %q", res.Clips[0].ImageURL)
	}
	if markdown := engine.MusicMarkdownWithWarnings(res.Clips, res.Warnings); !strings.Contains(markdown, "封面") {
		t.Fatalf("Chat markdown 应包含封面: %s", markdown)
	}
}
