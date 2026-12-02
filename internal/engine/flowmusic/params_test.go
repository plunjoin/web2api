package flowmusic

import (
	"encoding/json"
	"strings"
	"testing"

	"web2api/internal/engine"
)

// 参数解析/校验只有一份实现，放在 internal/engine/music_test.go。
// 本文件只测 Flow Music 上游协议特有的部分：Producer 工具调用的请求体。

func mustParse(t *testing.T, body string) MusicRequest {
	t.Helper()
	r, err := ParseMusicRequest([]byte(body))
	if err != nil {
		t.Fatalf("ParseMusicRequest(%s): %v", body, err)
	}
	return r
}

func TestToolCallBodySeed(t *testing.T) {
	r := mustParse(t, `{"model":"m","prompt":"x","seed":12345}`)
	raw, _ := json.Marshal(toolCallBody(r, "conv", "tc", "Lyria 3.5"))
	if !strings.Contains(string(raw), `"seed":12345`) {
		t.Fatalf("seed 应是 JSON 数字: %s", raw)
	}
	r = mustParse(t, `{"model":"m","prompt":"x"}`)
	raw, _ = json.Marshal(toolCallBody(r, "conv", "tc", "Lyria 3.5"))
	if !strings.Contains(string(raw), `"seed":null`) {
		t.Fatalf("未给 seed 应为 null: %s", raw)
	}
}

func TestToolCallBodyLyricsMap(t *testing.T) {
	r := mustParse(t, `{"model":"flowmusic-lyria-3.5","prompt":"short lofi piano loop","bpm":90,"seed":12345,"duration":90,"ghostwriter":"pro","title":"Demo"}`)
	body := toolCallBody(r, "conv-test", "tc-1", "Lyria 3.5")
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
	wantID := engine.LyricsID(text)
	if wantID == "" || args["lyrics_id"] != wantID {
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
	body = toolCallBody(r, "", "tc-2", "Lyria 3 Pro")
	args = body["part"].(map[string]any)["args"].(map[string]any)
	m = body["client_context"].(map[string]any)["lyrics_id_map"].(map[string]string)
	if args["lyrics_id"] != "" || len(m) != 0 || body["conversation_id"] != nil || args["title"] != engine.DefaultTitle() {
		t.Fatalf("Auto 编码不对: args=%+v map=%+v conv=%v", args, m, body["conversation_id"])
	}
	raw, _ := json.Marshal(body)
	if !strings.Contains(string(raw), `"lyrics_id_map":{}`) {
		t.Fatalf("空 map 应编码为 {}: %s", raw)
	}
}
