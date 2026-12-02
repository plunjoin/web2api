package flowmusic

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"web2api/internal/config"
)

// 测试只用明显的假值；不出现任何真实 token / anon key / 会话 ID。
const testAnonKey = "test-anon-key"

// fakeJWT 构造一个未签名的假 JWT（只为了带 exp）。
func fakeJWT(exp int64) string {
	h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	p := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d,"sub":"user-test"}`, exp)))
	return h + "." + p + ".sig"
}

// mockFlow 模拟 Supabase 刷新端点与 /__api/*。
type mockFlow struct {
	t   *testing.T
	srv *httptest.Server

	mu            sync.Mutex
	validRefresh  map[string]bool
	validAccess   map[string]bool
	refreshCalls  int
	refreshSeq    int
	toolCalls     []map[string]any
	jobSeq        int
	statusCalls   map[string]int
	clipsRequests [][]string
	unauthorized  int // 接下来几次 /__api 请求强制 401

	// streamFor 按第几次 tool-call（从 1 开始）返回 SSE 正文。
	streamFor func(n int) string
	// omitB 为 true 时成功事件只带 A 版。
	omitB bool
	// audioBase 成品音频地址前缀；为空时用不可达的示例域名。
	audioBase string
	// imageAfter 第几次 /clips 才带 image_url（0 或 1 = 第一次就给）。
	imageAfter int
	// omitImage 为 true 时始终不返回 image_url。
	omitImage  bool
	clipsCalls int
}

func newMockFlow(t *testing.T) *mockFlow {
	m := &mockFlow{
		t:            t,
		validRefresh: map[string]bool{"rt-initial": true},
		validAccess:  map[string]bool{},
		statusCalls:  map[string]int{},
	}
	m.streamFor = func(n int) string { return m.successStream(n) }
	m.srv = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockFlow) successStream(n int) string {
	content := map[string]any{"status": "success", "operation_id": fmt.Sprintf("op-a-%d", n), "a_b_test_id": fmt.Sprintf("ab-%d", n)}
	if !m.omitB {
		content["operation_id_b"] = fmt.Sprintf("op-b-%d", n)
	}
	echo, _ := json.Marshal(map[string]any{"kind": "request", "parts": []any{map[string]any{"part_kind": "tool-call", "tool_name": "audio__create_song", "args": map[string]any{"sound_prompt": "x"}}}})
	ret, _ := json.Marshal(map[string]any{"kind": "request", "parts": []any{map[string]any{"part_kind": "tool-return", "tool_name": "audio__create_song", "tool_call_id": "tc", "content": content}}})
	return "event: begin\ndata: {}\n\n" +
		"id: 1\nevent: message\ndata: " + string(echo) + "\n\n" +
		": ping\n\n" +
		"id: 2\nevent: message\ndata: " + string(ret) + "\n\n" +
		"event: final\ndata: {}\n\n"
}

func failureStream() string {
	return "event: begin\ndata: {}\n\n: ping\n\nevent: error\ndata: {\"type\":\"tool_call_failure\",\"message\":\"Error while streaming parts\"}\n\n"
}

func (m *mockFlow) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if r.URL.Path == "/auth/v1/token" {
		m.handleRefresh(w, r, body)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/assets/") {
		if r.Method != http.MethodHead && r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte{0xff, 0xd8, 0xff, 0xd9}) // 最小 JPEG 标记
		}
		return
	}
	if strings.HasPrefix(r.URL.Path, "/audio/") {
		if strings.HasSuffix(r.URL.Path, ".wav") {
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write([]byte("RIFF-fake-wav"))
			return
		}
		w.Header().Set("Content-Type", "audio/mp4")
		_, _ = w.Write([]byte("fake-m4a"))
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/__api/") {
		http.NotFound(w, r)
		return
	}
	m.mu.Lock()
	auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if m.unauthorized > 0 {
		m.unauthorized--
		m.mu.Unlock()
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"detail":"jwt expired"}`))
		return
	}
	if !m.validAccess[auth] {
		m.mu.Unlock()
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"detail":"invalid token"}`))
		return
	}
	m.mu.Unlock()

	path := strings.TrimPrefix(r.URL.Path, "/__api")
	switch {
	case path == "/models":
		writeJSONResp(w, map[string]any{"models": []any{
			map[string]any{"public_name": "Lyria 3.5", "description": "flagship", "is_default": true},
			map[string]any{"public_name": "Lyria 3 Pro", "description": "legacy"},
		}})
	case path == "/billing/credits":
		writeJSONResp(w, map[string]any{"data": map[string]any{"credits_remaining": 100, "tokens_remaining": 5}})
	case path == "/conversation/create":
		writeJSONResp(w, map[string]any{"conversation_id": "conv-test"})
	case path == "/producer/tool-call":
		var parsed map[string]any
		_ = json.Unmarshal(body, &parsed)
		m.mu.Lock()
		m.toolCalls = append(m.toolCalls, parsed)
		m.jobSeq++
		n := m.jobSeq
		m.mu.Unlock()
		writeJSONResp(w, map[string]any{"job_id": fmt.Sprintf("job-%d", n)})
	case strings.HasPrefix(path, "/messages/") && strings.HasSuffix(path, "/stream"):
		job := strings.TrimSuffix(strings.TrimPrefix(path, "/messages/"), "/stream")
		var n int
		fmt.Sscanf(job, "job-%d", &n)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, m.streamFor(n))
	case strings.HasPrefix(path, "/audio-create-song-status/"):
		op := strings.TrimPrefix(path, "/audio-create-song-status/")
		m.mu.Lock()
		m.statusCalls[op]++
		calls := m.statusCalls[op]
		m.mu.Unlock()
		if calls == 1 {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"detail":"not found"}`))
			return
		}
		clip := "clip-" + strings.TrimPrefix(op, "op-")
		writeJSONResp(w, map[string]any{"operation_id": op, "status": "complete", "progress": nil, "clip_id": clip, "error_type": nil, "error_message": nil})
	case path == "/clips" && r.Method == http.MethodPost:
		var req struct {
			ClipIDs []string `json:"clip_ids"`
		}
		_ = json.Unmarshal(body, &req)
		m.mu.Lock()
		m.clipsRequests = append(m.clipsRequests, req.ClipIDs)
		m.clipsCalls++
		calls := m.clipsCalls
		imageAfter := m.imageAfter
		omitImage := m.omitImage
		m.mu.Unlock()
		base := m.audioBase
		if base == "" {
			base = "https://storage.example.test/clips/"
		}
		readyImage := !omitImage && (imageAfter <= 1 || calls >= imageAfter)
		clips := map[string]any{}
		for _, id := range req.ClipIDs {
			item := map[string]any{
				"id":         id,
				"op_id":      "op-" + strings.TrimPrefix(id, "clip-"),
				"title":      "Test Song " + id,
				"duration":   map[string]any{"status": "complete", "value": 61.5},
				"lyrics":     map[string]any{"status": "complete", "value": map[string]any{"id": "ly-1", "text": "[Instrumental]"}},
				"has_vocals": false,
				"audio_url":  base + id + ".m4a",
				"wav_url":    base + id + ".wav",
				"video_url":  nil,
			}
			if readyImage {
				item["image_url"] = "https://storage.example.test/assets/" + id + ".jpg"
			}
			clips[id] = item
		}
		writeJSONResp(w, map[string]any{"clips": clips})
	default:
		http.NotFound(w, r)
	}
}

func (m *mockFlow) handleRefresh(w http.ResponseWriter, r *http.Request, body []byte) {
	if r.URL.Query().Get("grant_type") != "refresh_token" || r.Header.Get("apikey") != testAnonKey {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"Invalid API key"}`))
		return
	}
	var req struct {
		RefreshToken string `json:"refresh_token"`
	}
	_ = json.Unmarshal(body, &req)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refreshCalls++
	if !m.validRefresh[req.RefreshToken] {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":400,"error_code":"refresh_token_already_used","msg":"Invalid Refresh Token: Already Used"}`))
		return
	}
	// 轮换：旧值作废，发新值。
	delete(m.validRefresh, req.RefreshToken)
	m.refreshSeq++
	newRT := fmt.Sprintf("rt-rotated-%d", m.refreshSeq)
	m.validRefresh[newRT] = true
	at := fmt.Sprintf("at-%d", m.refreshSeq)
	m.validAccess[at] = true
	writeJSONResp(w, map[string]any{
		"access_token": at, "token_type": "bearer", "expires_in": 3600,
		"expires_at": time.Now().Add(time.Hour).Unix(), "refresh_token": newRT,
		"user": map[string]any{"id": "user-test"},
	})
}

func writeJSONResp(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// fakeStore 记录凭据回写。
type fakeStore struct {
	mu     sync.Mutex
	writes []string
}

func (f *fakeStore) UpdateAccountRawCredentials(id int64, credentials string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, credentials)
	return nil
}

func (f *fakeStore) last() Credentials {
	f.mu.Lock()
	defer f.mu.Unlock()
	var c Credentials
	if len(f.writes) > 0 {
		_ = json.Unmarshal([]byte(f.writes[len(f.writes)-1]), &c)
	}
	return c
}

func newTestEngine(t *testing.T, m *mockFlow) (*Engine, *fakeStore) {
	e := New(config.FlowMusicConfig{BaseURL: m.srv.URL, AuthURL: m.srv.URL, AnonKey: testAnonKey}, nil)
	e.pollInterval = 5 * time.Millisecond
	fs := &fakeStore{}
	e.st = fs
	return e, fs
}

// addReady 入池并等到异步首刷完成。
func addReady(t *testing.T, e *Engine, creds Credentials) {
	t.Helper()
	if err := e.AddAccount("1", "test", creds); err != nil {
		t.Fatalf("AddAccount: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if e.Ready() {
			// 等异步的 credits 读取结束，避免与后续断言抢请求计数。
			time.Sleep(20 * time.Millisecond)
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("账号未就绪: %+v", e.AccountStates())
}
