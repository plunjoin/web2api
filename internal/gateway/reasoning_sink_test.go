package gateway

import (
	"testing"
	"time"

	"web2api/internal/model"
)

type reasoningRec struct {
	reasoning string
}

func (r *reasoningRec) Text(string) error                  { return nil }
func (r *reasoningRec) ToolCall(model.ToolCallDelta) error { return nil }
func (r *reasoningRec) Reasoning(delta string) error {
	r.reasoning += delta
	return nil
}

func TestTimedSinkReasoningMarksTTFT(t *testing.T) {
	inner := &reasoningRec{}
	started := time.Now().Add(-20 * time.Millisecond)
	sink := newTimedSink(inner, started)
	if err := sink.Reasoning(""); err != nil {
		t.Fatal(err)
	}
	if sink.TTFT() != 0 {
		t.Fatal("empty reasoning is not a first token")
	}
	if err := sink.Reasoning("think"); err != nil {
		t.Fatal(err)
	}
	if sink.TTFT() <= 0 {
		t.Fatal("reasoning must start the TTFT clock")
	}
	if inner.reasoning != "think" {
		t.Fatalf("forwarded %q", inner.reasoning)
	}

	drop := newTimedSink(model.TextSink(nil), started)
	if err := drop.Reasoning("hidden"); err != nil {
		t.Fatal(err)
	}
	if drop.TTFT() <= 0 {
		t.Fatal("dropped reasoning must still count as first token")
	}
}
