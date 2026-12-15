package cursor

import (
	"encoding/json"
	"strings"
	"testing"

	"web2api/internal/model"
)

func TestCallIDRestoresNewline(t *testing.T) {
	if got := callID("call_a__fc_b"); got != "call_a\nfc_b" {
		t.Fatalf("escaped = %q", got)
	}
	if got := callID("call_plain"); got != "call_plain" {
		t.Fatalf("plain = %q", got)
	}
	if got := callID("other__fc_b"); got != "other__fc_b" {
		t.Fatalf("non-call prefix = %q", got)
	}
}

func TestJoinSplitCalls(t *testing.T) {
	first := map[string]any{
		"role": "assistant", "content": "a",
		"tool_calls": []any{map[string]any{"id": "c1"}},
	}
	second := map[string]any{
		"role": "assistant", "content": "b", "reasoning_content": "think",
		"tool_calls": []any{map[string]any{"id": "c2"}},
	}
	got := joinSplitCalls([]map[string]any{first, second, {"role": "user", "content": "next"}})
	if len(got) != 2 {
		t.Fatalf("len = %d", len(got))
	}
	if got[0]["content"] != "a\n\nb" || got[0]["reasoning_content"] != "think" {
		t.Fatalf("merged text = %#v", got[0])
	}
	if len(toolCallsOf(got[0])) != 2 {
		t.Fatalf("calls = %#v", got[0]["tool_calls"])
	}
	if got[1]["role"] != "user" {
		t.Fatalf("user dropped: %#v", got)
	}
}

func TestBuildConversationCatalogImageAndCallID(t *testing.T) {
	image := "data:image/png;base64,aGVsbG8="
	extra := map[string]any{
		"messages": []any{
			map[string]any{"role": "system", "content": "be brief"},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "look"},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": image}},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.com/a.png"}},
				map[string]any{"type": "file", "file": map[string]any{"filename": "notes.txt"}},
			}},
			map[string]any{
				"role": "assistant", "content": "calling",
				"tool_calls": []any{map[string]any{
					"id": "call_a__fc_b", "type": "function",
					"function": map[string]any{"name": "lookup", "arguments": "{\"q\":\"x\"}"},
				}},
			},
			map[string]any{
				"role": "assistant",
				"tool_calls": []any{map[string]any{
					"id": "call_c", "type": "function",
					"function": map[string]any{"name": "lookup", "arguments": "{}"},
				}},
			},
			map[string]any{"role": "tool", "tool_call_id": "call_a__fc_b", "content": "done"},
			map[string]any{"role": "tool", "tool_call_id": "call_c", "content": "also"},
		},
	}
	raw, err := json.Marshal(extra)
	if err != nil {
		t.Fatal(err)
	}
	req := model.ChatRequest{
		Messages: make([]model.ChatMessage, 6),
		Extra:    raw,
		Tools: []model.Tool{{Type: "function", Function: &model.ToolFunc{
			Name: "lookup", Description: "find things", Parameters: json.RawMessage(`{"type":"object"}`),
		}}},
	}
	conv := buildConversation(req, toolsOf(req))
	msgs := decodeBlobs(t, conv.msgs)
	if len(msgs) < 3 {
		t.Fatalf("blobs = %d", len(msgs))
	}
	system, _ := msgs[0]["content"].(string)
	if !strings.Contains(system, "be brief") || !strings.Contains(system, "<dynamic_tool_catalog>") || !strings.Contains(system, "CallDynamicTool") || !strings.Contains(system, "lookup") {
		t.Fatalf("system = %s", system)
	}

	var sawImage, sawRemote, sawFile bool
	user := contentList(msgs[1])
	for _, part := range user {
		switch part["type"] {
		case "image":
			img, _ := part["image"].(map[string]any)
			if part["mimeType"] == "image/png" && img["hex"] == "68656c6c6f" {
				sawImage = true
			}
		case "text":
			text, _ := part["text"].(string)
			if strings.Contains(text, "https://example.com/a.png") {
				sawRemote = true
			}
			if strings.Contains(text, "notes.txt") {
				sawFile = true
			}
		}
	}
	if !sawImage || !sawRemote || !sawFile {
		t.Fatalf("user parts = %#v", user)
	}

	assistant := contentList(msgs[2])
	var ids []string
	for _, part := range assistant {
		if part["type"] == "tool-call" {
			id, _ := part["toolCallId"].(string)
			ids = append(ids, id)
			if part["toolName"] != callToolName {
				t.Fatalf("tool name = %#v", part["toolName"])
			}
		}
	}
	if len(ids) != 2 || ids[0] != "call_a\nfc_b" || ids[1] != "call_c" {
		t.Fatalf("joined calls = %#v", ids)
	}
}

func TestConversationIDStableOnlyWithKey(t *testing.T) {
	req := func(key, text string) model.ChatRequest {
		body, _ := json.Marshal(map[string]any{
			"prompt_cache_key": key,
			"messages": []any{
				map[string]any{"role": "system", "content": "s"},
				map[string]any{"role": "user", "content": text},
			},
		})
		return model.ChatRequest{Messages: make([]model.ChatMessage, 2), Extra: body}
	}
	a := conversationID(req("k1", "hello"), "ignored")
	b := conversationID(req("k1", "hello"), "also-ignored")
	if a == "" || a != b {
		t.Fatalf("stable = %q %q", a, b)
	}
	if !strings.Contains(a, "-") || len(a) != 36 || a[14] != '4' {
		t.Fatalf("uuid = %q", a)
	}
	if conversationID(req("k2", "hello"), "") == a {
		t.Fatal("different key collided")
	}
	if conversationID(req("k1", "other"), "") == a {
		t.Fatal("different first message collided")
	}
	empty := model.ChatRequest{Messages: []model.ChatMessage{{Role: "user", Content: "hello"}}}
	if conversationID(empty, "") != "" || conversationID(empty, "   ") != "" {
		t.Fatal("empty key should not derive an id")
	}
	if conversationID(empty, "from-header") == "" {
		t.Fatal("header session was ignored")
	}
}

func decodeBlobs(t *testing.T, blobs [][]byte) []map[string]any {
	t.Helper()
	out := make([]map[string]any, 0, len(blobs))
	for _, b := range blobs {
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

func contentList(m map[string]any) []map[string]any {
	list, _ := m["content"].([]any)
	out := make([]map[string]any, 0, len(list))
	for _, p := range list {
		if pm, ok := p.(map[string]any); ok {
			out = append(out, pm)
		}
	}
	return out
}
