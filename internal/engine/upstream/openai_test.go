package upstream

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"web2api/internal/model"
)

func TestChatPayloadAssistantToolCallsContentNotNull(t *testing.T) {
	o := New("t", "http://x", "", false, 0)
	req := model.ChatRequest{
		Model: "MiniMax-M2",
		Messages: []model.ChatMessage{
			{Role: "user", Content: "hi"},
			{Role: "assistant", ToolCalls: []model.ToolCall{{ID: "c1", Type: "function", Function: model.ToolFunction{Name: "exec_command", Arguments: "{}"}}}},
			{Role: "tool", Name: "exec_command", ToolCallID: "c1", Content: "ok"},
		},
	}
	data, err := json.Marshal(o.chatPayload(req, false))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"content":null`) {
		t.Fatalf("assistant content must not be null: %s", data)
	}
	if !strings.Contains(string(data), `"content":""`) {
		t.Fatalf("assistant content should be empty string: %s", data)
	}
}

func TestChatPayloadToolChoiceNotBase64(t *testing.T) {
	o := New("t", "http://x", "", false, 0)
	req := model.ChatRequest{
		Model:      "m",
		Messages:   []model.ChatMessage{{Role: "user", Content: "hi"}},
		Tools:      []model.Tool{{Type: "function", Function: &model.ToolFunc{Name: "noop"}}},
		ToolChoice: json.RawMessage(` "auto" `),
	}
	data, err := json.Marshal(o.chatPayload(req, false))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"tool_choice":"auto"`) {
		t.Fatalf("tool_choice must be raw JSON, got %s", data)
	}
}

func TestEndpointVersionedBase(t *testing.T) {
	cases := map[string]string{
		"https://api.example.com":                                 "https://api.example.com/v1/chat/completions",
		"https://api.example.com/v1/":                             "https://api.example.com/v1/chat/completions",
		"https://generativelanguage.googleapis.com/v1beta/openai": "https://generativelanguage.googleapis.com/v1beta/openai/chat/completions",
		"https://open.bigmodel.cn/api/paas/v4":                    "https://open.bigmodel.cn/api/paas/v4/chat/completions",
		"https://example.com/openai":                              "https://example.com/openai/v1/chat/completions",
	}
	for base, want := range cases {
		o := New("t", base, "", false, 0)
		if got := o.endpoint("/v1/chat/completions"); got != want {
			t.Errorf("base %q: got %q want %q", base, got, want)
		}
	}
}

func TestRefreshModelsSkipsInteractionsOnlyAgents(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[
			{"id":"models/antigravity-preview-05-2026"},
			{"id":"antigravity-preview-09-2026","display_name":"Antigravity Agent Preview"},
			{"id":"ANTIGRAVITY-PREVIEW-LATEST"},
			{"id":"Models/Deep-Research-Preview-04-2026"},
			{"id":"gemini-3.5-flash"}
		]}`))
	}))
	defer srv.Close()

	o := New("t", srv.URL, "", false, 0)
	got := o.RefreshModels(context.Background())
	if len(got) != 1 || got[0].ID != "gemini-3.5-flash" {
		t.Fatalf("Interactions-only agents must be excluded, got %+v", got)
	}
	if listed := o.ListModels(); len(listed) != 1 || listed[0].ID != "gemini-3.5-flash" {
		t.Fatalf("cached catalog must be filtered, got %+v", listed)
	}
}

func TestWithThoughtSignatures(t *testing.T) {
	sig := json.RawMessage(`{"google":{"thought_signature":"real-sig"}}`)
	model.RememberToolCallExtra("call_cached", sig)
	msgs := []model.ChatMessage{
		{Role: "user", Content: "hi"},
		{Role: "assistant", ToolCalls: []model.ToolCall{{ID: "call_cached", Type: "function"}}},
		{Role: "tool", ToolCallID: "call_cached", Content: "ok"},
		{Role: "assistant", ToolCalls: []model.ToolCall{{ID: "call_unknown", Type: "function"}, {ID: "call_2", Type: "function"}}},
	}
	out := withThoughtSignatures("gemini-3.5-flash", msgs)
	if string(out[1].ToolCalls[0].ExtraContent) != string(sig) {
		t.Fatalf("cached signature not restored: %s", out[1].ToolCalls[0].ExtraContent)
	}
	if string(out[3].ToolCalls[0].ExtraContent) != string(dummyThoughtSignature) {
		t.Fatalf("missing signature should fall back to dummy: %s", out[3].ToolCalls[0].ExtraContent)
	}
	if len(out[3].ToolCalls[1].ExtraContent) != 0 {
		t.Fatalf("only the first call of a turn needs a signature")
	}
	if len(msgs[3].ToolCalls[0].ExtraContent) != 0 {
		t.Fatalf("input messages must not be mutated")
	}
	if got := withThoughtSignatures("gpt-4o", msgs); len(got[3].ToolCalls[0].ExtraContent) != 0 {
		t.Fatalf("non-gemini models must be left untouched")
	}
}
