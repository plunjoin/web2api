package chat

import (
	"encoding/json"
	"testing"

	"web2api/internal/model"
)

type memWriter struct {
	events [][]byte
}

func (m *memWriter) Write(_ string, data []byte) error {
	m.events = append(m.events, append([]byte(nil), data...))
	return nil
}

func (m *memWriter) Err() error { return nil }

func TestNonStreamResponseCopiesReasoning(t *testing.T) {
	resp := NonStreamResponse(
		model.ChatRequest{Model: "cursor-composer"},
		&model.ChatResult{Text: "答案", Reasoning: "先想一想"},
		model.TokenUsage{PromptTokens: 1, CompletionTokens: 2, TotalTokens: 3},
	)
	if resp.Choices[0].Message.Content != "答案" {
		t.Fatalf("content=%q", resp.Choices[0].Message.Content)
	}
	if resp.Choices[0].Message.ReasoningContent != "先想一想" {
		t.Fatalf("reasoning=%q", resp.Choices[0].Message.ReasoningContent)
	}

	empty := NonStreamResponse(model.ChatRequest{Model: "m"}, &model.ChatResult{Text: "hi"}, model.TokenUsage{})
	data, err := json.Marshal(empty)
	if err != nil {
		t.Fatal(err)
	}
	if json.Unmarshal(data, &map[string]any{}) != nil {
		t.Fatal("marshal")
	}
	var body map[string]any
	if err := json.Unmarshal(data, &body); err != nil {
		t.Fatal(err)
	}
	msg := body["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if _, ok := msg["reasoning_content"]; ok {
		t.Fatalf("empty reasoning must be omitted: %s", data)
	}
}

func TestStreamSinkEmitsReasoningDelta(t *testing.T) {
	w := &memWriter{}
	enc := NewStreamEncoder(model.ChatRequest{Model: "cursor-composer"}, w)
	sink := enc.Sink()
	rs, ok := sink.(model.ReasoningSink)
	if !ok {
		t.Fatal("chat sink must accept reasoning deltas")
	}
	if err := rs.Reasoning("think"); err != nil {
		t.Fatal(err)
	}
	if err := sink.Text("answer"); err != nil {
		t.Fatal(err)
	}
	if len(w.events) != 2 {
		t.Fatalf("chunks=%d", len(w.events))
	}
	var first, second model.Chunk
	if err := json.Unmarshal(w.events[0], &first); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(w.events[1], &second); err != nil {
		t.Fatal(err)
	}
	if first.Choices[0].Delta.ReasoningContent != "think" || first.Choices[0].Delta.Content != "" {
		t.Fatalf("reasoning chunk=%s", w.events[0])
	}
	if second.Choices[0].Delta.Content != "answer" || second.Choices[0].Delta.ReasoningContent != "" {
		t.Fatalf("text chunk=%s", w.events[1])
	}
}
