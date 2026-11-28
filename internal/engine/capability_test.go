package engine

import "testing"

func TestCapsForOpenAICompatFamily(t *testing.T) {
	for _, eng := range []string{"custom", "aistudio", "codex"} {
		caps := CapsFor(eng, "whatever-model")
		if !caps.Tools || caps.FlattenToolHistory {
			t.Fatalf("%s caps=%#v", eng, caps)
		}
		if eng == "custom" && !caps.RetryNoToolsOn400 {
			t.Fatalf("custom must retry without tools on 400: %#v", caps)
		}
		if (eng == "aistudio" || eng == "codex") && caps.RetryNoToolsOn400 {
			t.Fatalf("%s should not silently drop tools: %#v", eng, caps)
		}
	}
}

func TestCapsForUnknownEngineIsConservative(t *testing.T) {
	for _, eng := range []string{"a", "workbuddy", "no-such-engine"} {
		caps := CapsFor(eng, "gemini-flash")
		if caps.Tools || caps.RetryNoToolsOn400 || !caps.FlattenToolHistory {
			t.Fatalf("%s caps=%#v", eng, caps)
		}
	}
}
