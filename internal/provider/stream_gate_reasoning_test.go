package provider

import (
	"errors"
	"testing"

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

type reasoningErr struct{}

func (reasoningErr) Text(string) error                  { return nil }
func (reasoningErr) ToolCall(model.ToolCallDelta) error { return nil }
func (reasoningErr) Reasoning(string) error             { return errors.New("boom") }

func TestStreamGateReasoningForwardsAndCountsAsWrote(t *testing.T) {
	inner := &reasoningRec{}
	gate := &streamGate{inner: inner}
	if err := gate.Reasoning(""); err != nil {
		t.Fatal(err)
	}
	if gate.Wrote() {
		t.Fatal("empty reasoning must not block failover")
	}
	if err := gate.Reasoning("think"); err != nil {
		t.Fatal(err)
	}
	if !gate.Wrote() {
		t.Fatal("reasoning must count as already written")
	}
	if inner.reasoning != "think" {
		t.Fatalf("forwarded %q", inner.reasoning)
	}

	drop := &streamGate{inner: model.TextSink(nil)}
	if err := drop.Reasoning("hidden"); err != nil {
		t.Fatal(err)
	}
	if !drop.Wrote() {
		t.Fatal("dropped reasoning must still count as written")
	}

	fail := &streamGate{inner: reasoningErr{}}
	err := fail.Reasoning("x")
	if err == nil || err.Error() != "boom" {
		t.Fatalf("err=%v", err)
	}
	if !fail.Wrote() {
		t.Fatal("a failed reasoning write already reached the client")
	}
}
