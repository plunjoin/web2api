package cursor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"web2api/internal/engine"
)

func TestDecodeTextThinkingAndUsage(t *testing.T) {
	turn := newPB().bytes(1, newPB().bytes(14, newPB().
		varint(1, 100).varint(2, 20).varint(3, 30).varint(4, 10).varint(5, 4))).done()
	events := collectEvents(t, decode(context.Background(), scriptOf(
		frame(newPB().bytes(1, newPB().bytes(1, newPB().str(1, "hello"))).done()),
		frame(newPB().bytes(1, newPB().bytes(4, newPB().str(1, "hmm"))).done()),
		frame(turn),
	), nil, nil, 0))

	var text, reasoning string
	var stop *runEvent
	for i := range events {
		ev := &events[i]
		text += ev.text
		reasoning += ev.reasoning
		if ev.err != nil {
			t.Fatalf("err = %v", ev.err)
		}
		if ev.stop != "" {
			stop = ev
		}
	}
	if text != "hello" || reasoning != "hmm" {
		t.Fatalf("text=%q reasoning=%q", text, reasoning)
	}
	if stop == nil || stop.stop != "stop" || stop.usage.estimated {
		t.Fatalf("stop = %+v", stop)
	}
	usage := toUsage(stop.usage)
	if usage.PromptTokens != 100 || usage.CompletionTokens != 20 || usage.TotalTokens != 120 ||
		usage.ReasoningTokens != 4 || usage.CachedTokens != 30 || usage.Estimated {
		t.Fatalf("usage = %+v", usage)
	}
}

func TestDecodeToolCallEstimatesWhenUncounted(t *testing.T) {
	call := newPB().bytes(2, newPB().
		varint(1, 7).
		str(15, "exec-1").
		bytes(11, newPB().
			str(5, "lookup").
			str(3, "call_a\nfc_b").
			bytes(2, newPB().str(1, "q").bytes(2, pbValue("hello"))),
		)).done()
	end := frame([]byte("{}"))
	end[0] = 2
	events := collectEvents(t, decode(context.Background(), scriptOf(frame(call), end), nil, nil, 16))
	var got *runCall
	var stop *runEvent
	for i := range events {
		if events[i].call != nil {
			got = events[i].call
		}
		if events[i].stop != "" {
			stop = &events[i]
		}
		if events[i].err != nil {
			t.Fatalf("err = %v", events[i].err)
		}
	}
	if got == nil || got.name != "lookup" || got.id != "call_a__fc_b" || got.arguments != `{"q":"hello"}` {
		t.Fatalf("call = %+v", got)
	}
	if stop == nil || stop.stop != "tool_calls" || !stop.usage.estimated || stop.usage.input != 16 {
		t.Fatalf("stop = %+v", stop)
	}
	if stop.usage.output != (len(got.arguments)+3)/4 {
		t.Fatalf("estimated output = %d", stop.usage.output)
	}
}

func TestDecodeRefusesBuiltinExecAndFetchesBlobs(t *testing.T) {
	blob := []byte("blob-bytes")
	sum := sha256.Sum256(blob)
	blobs := map[string][]byte{hex.EncodeToString(sum[:]): blob}
	shell := newPB().bytes(2, newPB().
		varint(1, 9).str(15, "exec-shell").bytes(4, newPB().str(1, "rm -rf /"))).done()
	kv := newPB().bytes(4, newPB().
		varint(1, 3).bytes(2, newPB().bytes(1, sum[:])).
		varint(1, 4).bytes(2, newPB().bytes(1, []byte("missing")))).done()
	tools := []toolSpec{{name: "lookup", description: "find", schema: map[string]any{"type": "object"}, schemaText: `{"type":"object"}`}}
	list := newPB().bytes(2, newPB().varint(1, 5).str(15, "exec-list").bytes(36, newPB())).done()
	end := frame([]byte("{}"))
	end[0] = 2
	tr := scriptOf(
		frame(shell),
		frame(kv),
		frame(list),
		frame(newPB().bytes(1, newPB().bytes(1, newPB().str(1, "ok"))).done()),
		end,
	)
	events := collectEvents(t, decode(context.Background(), tr, blobs, tools, 0))
	for _, ev := range events {
		if ev.call != nil {
			t.Fatalf("builtin exec was handed back: %+v", ev.call)
		}
		if ev.err != nil {
			t.Fatalf("err = %v", ev.err)
		}
	}
	wrote := strings.Join(tr.texts(), "\n")
	if !strings.Contains(wrote, "not available") {
		t.Fatal("shell was not refused")
	}
	if strings.Contains(wrote, "rm -rf") {
		t.Fatal("shell command was echoed back")
	}
	if !strings.Contains(wrote, "lookup") {
		t.Fatal("tool list was not answered")
	}
	if !bytes.Contains(bytes.Join(tr.wrote(), nil), blob) {
		t.Fatal("known blob was not returned")
	}
	if !strings.Contains(wrote, "blob not found") {
		t.Fatal("missing blob was not reported")
	}
}

func TestDecodeErrorEndFrame(t *testing.T) {
	end := frame([]byte(`{"error":{"code":"invalid_argument","message":"bad model"}}`))
	end[0] = 2
	events := collectEvents(t, decode(context.Background(), scriptOf(end), nil, nil, 0))
	if len(events) != 1 || events[0].err == nil {
		t.Fatalf("events = %+v", events)
	}
	if !errors.Is(events[0].err, engine.ErrInvalidRequest) || events[0].err.HTTPStatus() != 400 {
		t.Fatalf("err = %v", events[0].err)
	}
	if !strings.Contains(events[0].err.Error(), "bad model") {
		t.Fatalf("err = %v", events[0].err)
	}
}

func TestHeadersOmitTeamUnlessSet(t *testing.T) {
	c := &apiClient{token: "tok", version: defaultVersion}
	h := c.headers("application/json")
	if h.Get("X-Cursor-Team-Id") != "" {
		t.Fatalf("team header = %q", h.Get("X-Cursor-Team-Id"))
	}
	if h.Get("Authorization") != "Bearer tok" {
		t.Fatalf("auth = %q", h.Get("Authorization"))
	}
	c.teamID = "team-1"
	if c.headers("application/json").Get("X-Cursor-Team-Id") != "team-1" {
		t.Fatal("team header missing")
	}
	if allowedToolsHeader != "mcp_tool_call,get_mcp_tools_tool_call" {
		t.Fatalf("allowed tools = %q", allowedToolsHeader)
	}
}

func TestDecodeToolStepKeepsCountedUsage(t *testing.T) {
	call := newPB().bytes(2, newPB().
		varint(1, 7).str(15, "exec-1").
		bytes(11, newPB().str(5, "lookup").str(3, "call_1"))).done()
	counted := newPB().bytes(1, newPB().
		bytes(27, newPB().varint(1, 1)).
		bytes(31, newPB().varint(2, 80).varint(3, 8).varint(4, 20).varint(5, 4).varint(6, 2))).done()
	events := collectEvents(t, decode(context.Background(), scriptOf(frame(call), frame(counted)), nil, nil, 99))
	var stop *runEvent
	for i := range events {
		if events[i].stop != "" {
			stop = &events[i]
		}
	}
	if stop == nil || stop.stop != "tool_calls" || stop.usage.estimated {
		t.Fatalf("stop = %+v", stop)
	}
	usage := toUsage(stop.usage)
	if usage.PromptTokens != 80 || usage.CompletionTokens != 8 || usage.CachedTokens != 20 || usage.ReasoningTokens != 2 {
		t.Fatalf("usage = %+v", usage)
	}
}

type scriptTransport struct {
	src io.Reader
	mu  sync.Mutex
	out [][]byte
}

func scriptOf(frames ...[]byte) *scriptTransport {
	return &scriptTransport{src: bytes.NewReader(bytes.Join(frames, nil))}
}

func (s *scriptTransport) write(msg []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.out = append(s.out, append([]byte(nil), msg...))
	return nil
}

func (s *scriptTransport) frames() *frameReader  { return &frameReader{r: s.src} }
func (s *scriptTransport) status() int           { return 200 }
func (s *scriptTransport) body() ([]byte, error) { return nil, nil }
func (s *scriptTransport) close()                {}
func (s *scriptTransport) h1() bool              { return true }
func (s *scriptTransport) wrote() [][]byte       { s.mu.Lock(); defer s.mu.Unlock(); return s.out }
func (s *scriptTransport) texts() []string {
	var out []string
	for _, b := range s.wrote() {
		out = append(out, string(b))
	}
	return out
}

func collectEvents(t *testing.T, ch <-chan runEvent) []runEvent {
	t.Helper()
	var out []runEvent
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, ev)
		case <-timer.C:
			t.Fatal("decode timed out")
		}
	}
}
