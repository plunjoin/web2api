package flowmusic

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"web2api/internal/engine"
)

func mustParse(t *testing.T, body string) MusicRequest {
	t.Helper()
	r, err := ParseMusicRequest([]byte(body))
	if err != nil {
		t.Fatalf("ParseMusicRequest(%s): %v", body, err)
	}
	return r
}

func TestBPMAppendedToSoundPrompt(t *testing.T) {
	r := mustParse(t, `{"model":"flowmusic-lyria-3.5","prompt":"short lofi piano loop","bpm":90}`)
	if got := r.soundPrompt(); got != "short lofi piano loop, 90 bpm" {
		t.Fatalf("soundPrompt = %q", got)
	}
	r = mustParse(t, `{"model":"m","prompt":"x","bpm":"120"}`)
	if r.BPM != 120 {
		t.Fatalf("字符串 bpm 未解析: %d", r.BPM)
	}
	for _, bad := range []string{`0`, `1000`, `"fast"`, `1.5`} {
		if _, err := ParseMusicRequest([]byte(`{"model":"m","prompt":"x","bpm":` + bad + `}`)); !errors.Is(err, engine.ErrInvalidRequest) {
			t.Fatalf("bpm=%s 应返回 InvalidRequest, got %v", bad, err)
		}
	}
}

func TestSeedEncoding(t *testing.T) {
	r := mustParse(t, `{"model":"m","prompt":"x","seed":12345}`)
	body := r.toolCallBody("conv", "tc", "Lyria 3.5")
	raw, _ := json.Marshal(body)
	if !strings.Contains(string(raw), `"seed":12345`) {
		t.Fatalf("seed 应是 JSON 数字: %s", raw)
	}
	r = mustParse(t, `{"model":"m","prompt":"x"}`)
	raw, _ = json.Marshal(r.toolCallBody("conv", "tc", "Lyria 3.5"))
	if !strings.Contains(string(raw), `"seed":null`) {
		t.Fatalf("未给 seed 应为 null: %s", raw)
	}
	if r := mustParse(t, `{"model":"m","prompt":"x","seed":9007199254740991}`); *r.Seed != maxSafeSeed {
		t.Fatalf("2^53-1 应允许")
	}
	for _, bad := range []string{`9007199254740992`, `-1`, `1.5`, `"abc"`} {
		if _, err := ParseMusicRequest([]byte(`{"model":"m","prompt":"x","seed":` + bad + `}`)); !errors.Is(err, engine.ErrInvalidRequest) {
			t.Fatalf("seed=%s 应拒绝, got %v", bad, err)
		}
	}
}

func TestDurationClampAndLyricsText(t *testing.T) {
	cases := []struct {
		body     string
		seconds  int
		text     string
		warnings int
	}{
		{`{"model":"m","prompt":"x"}`, 60, "[Instrumental]\n[End - 1:00]", 0},
		{`{"model":"m","prompt":"x","duration":90}`, 90, "[Instrumental]\n[End - 1:30]", 0},
		{`{"model":"m","prompt":"x","seconds":"1:30"}`, 90, "[Instrumental]\n[End - 1:30]", 0},
		{`{"model":"m","prompt":"x","duration":30}`, 60, "[Instrumental]\n[End - 1:00]", 1},
		{`{"model":"m","prompt":"x","duration":240}`, 180, "[Instrumental]\n[End - 3:00]", 1},
		{`{"model":"m","prompt":"x","duration":"auto"}`, 0, "[Instrumental]", 0},
		{`{"model":"m","prompt":"x","duration":0}`, 0, "[Instrumental]", 0},
		{`{"model":"m","prompt":"x","lyrics":"la la la","duration":75}`, 75, "la la la\n[End - 1:15]", 0},
		{`{"model":"m","prompt":"x","instrumental":false,"duration":"auto"}`, 0, "", 0},
		{`{"model":"m","prompt":"x","instrumental":true,"lyrics":"ignored"}`, 60, "[Instrumental]\n[End - 1:00]", 1},
	}
	for _, c := range cases {
		r := mustParse(t, c.body)
		if r.DurationSeconds != c.seconds || r.lyricsText() != c.text || len(r.Warnings) != c.warnings {
			t.Fatalf("%s → seconds=%d text=%q warnings=%v", c.body, r.DurationSeconds, r.lyricsText(), r.Warnings)
		}
	}
	if _, err := ParseMusicRequest([]byte(`{"model":"m","prompt":"x","duration":"1:75"}`)); !errors.Is(err, engine.ErrInvalidRequest) {
		t.Fatalf("非法 m:ss 应拒绝")
	}
}

func TestToolCallBodyLyricsMap(t *testing.T) {
	r := mustParse(t, `{"model":"flowmusic-lyria-3.5","prompt":"short lofi piano loop","bpm":90,"seed":12345,"duration":90,"ghostwriter":"pro","title":"Demo"}`)
	body := r.toolCallBody("conv-test", "tc-1", "Lyria 3.5")
	part := body["part"].(map[string]any)
	args := part["args"].(map[string]any)
	ctx := body["client_context"].(map[string]any)
	if part["tool_name"] != "audio__create_song" || part["part_kind"] != "tool-call" || part["tool_call_id"] != "tc-1" {
		t.Fatalf("part = %+v", part)
	}
	if args["sound_prompt"] != "short lofi piano loop, 90 bpm" || args["title"] != "Demo" {
		t.Fatalf("args = %+v", args)
	}
	text := "[Instrumental]\n[End - 1:30]"
	wantID := uuid.NewSHA1(lyricsNamespace, []byte(text)).String()
	if args["lyrics_id"] != wantID {
		t.Fatalf("lyrics_id = %v, want %s", args["lyrics_id"], wantID)
	}
	m := ctx["lyrics_id_map"].(map[string]string)
	if len(m) != 1 || m[wantID] != text {
		t.Fatalf("lyrics_id_map = %+v", m)
	}
	if ctx["selected_model"] != "Lyria 3.5" || ctx["ghostwriter_version"] != "pro" || ctx["client_platform"] != "web" {
		t.Fatalf("client_context = %+v", ctx)
	}
	if _, ok := ctx["clarifying_questions"].(map[string]any); !ok {
		t.Fatalf("缺少 clarifying_questions")
	}
	if body["conversation_id"] != "conv-test" {
		t.Fatalf("conversation_id = %v", body["conversation_id"])
	}

	// Auto 时长且没有歌词：lyrics_id 为空串、map 为空对象（与网页端一致）。
	r = mustParse(t, `{"model":"m","prompt":"x","instrumental":false,"duration":"auto"}`)
	body = r.toolCallBody("", "tc-2", "Lyria 3 Pro")
	args = body["part"].(map[string]any)["args"].(map[string]any)
	m = body["client_context"].(map[string]any)["lyrics_id_map"].(map[string]string)
	if args["lyrics_id"] != "" || len(m) != 0 || body["conversation_id"] != nil || args["title"] != defaultTitle {
		t.Fatalf("Auto 编码不对: args=%+v map=%+v conv=%v", args, m, body["conversation_id"])
	}
	raw, _ := json.Marshal(body)
	if !strings.Contains(string(raw), `"lyrics_id_map":{}`) {
		t.Fatalf("空 map 应编码为 {}: %s", raw)
	}
}

func TestParsePromptSourcesAndGhostwriter(t *testing.T) {
	if r := mustParse(t, `{"model":"m","sound":"jazz"}`); r.Prompt != "jazz" {
		t.Fatalf("sound: %q", r.Prompt)
	}
	if r := mustParse(t, `{"model":"m","messages":[{"role":"user","content":"ambient"}]}`); r.Prompt != "ambient" {
		t.Fatalf("messages: %q", r.Prompt)
	}
	if r := mustParse(t, `{"model":"m","input":[{"type":"text","text":"rock"}]}`); r.Prompt != "rock" {
		t.Fatalf("input: %q", r.Prompt)
	}
	if _, err := ParseMusicRequest([]byte(`{"model":"m"}`)); !errors.Is(err, engine.ErrInvalidRequest) {
		t.Fatalf("缺 prompt 应拒绝")
	}
	if _, err := ParseMusicRequest([]byte(`{"model":"m","prompt":"x","ghostwriter":"ultra"}`)); !errors.Is(err, engine.ErrInvalidRequest) {
		t.Fatalf("非法 ghostwriter 应拒绝")
	}
	if r := mustParse(t, `{"model":"m","prompt":"x"}`); r.Ghostwriter != "standard" || !r.Instrumental {
		t.Fatalf("默认值不对: %+v", r)
	}
}
