package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// v0.3.9 引擎改名（a→geminiweb、b→aistudio）：旧 yaml 键与旧 default_engine
// 值必须继续可读，新键优先。
func TestConfigLegacyKeysStillLoad(t *testing.T) {
	raw := `
routing:
  default_engine: a
  engine_a_models: ["my-a-model"]
  engine_b_models: ["my-b-model"]
engine_a:
  enabled: true
  refresh_seconds: 600
engine_b:
  enabled: true
  mode: native
`
	var cfg Config
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Routing.DefaultEngine != "geminiweb" {
		t.Fatalf("default_engine a should normalize to geminiweb, got %q", cfg.Routing.DefaultEngine)
	}
	if len(cfg.Routing.GeminiWebModels) != 1 || cfg.Routing.GeminiWebModels[0] != "my-a-model" {
		t.Fatalf("engine_a_models should map to GeminiWebModels: %#v", cfg.Routing.GeminiWebModels)
	}
	if len(cfg.Routing.AIStudioModels) != 1 || cfg.Routing.AIStudioModels[0] != "my-b-model" {
		t.Fatalf("engine_b_models should map to AIStudioModels: %#v", cfg.Routing.AIStudioModels)
	}
	if !cfg.GeminiWeb.Enabled || cfg.GeminiWeb.RefreshSeconds != 600 {
		t.Fatalf("engine_a should map to GeminiWeb: %#v", cfg.GeminiWeb)
	}
	if !cfg.AIStudio.Enabled || cfg.AIStudio.Mode != "native" {
		t.Fatalf("engine_b should map to AIStudio: %#v", cfg.AIStudio)
	}
}

func TestConfigNewKeysWinOverLegacy(t *testing.T) {
	raw := `
engine_a:
  enabled: false
engine_geminiweb:
  enabled: true
default_engine: b
`
	// 新键与旧键同时出现时新键优先；default_engine 的 b 归一为 aistudio。
	raw = "routing:\n  default_engine: b\nengine_a:\n  enabled: false\nengine_geminiweb:\n  enabled: true\n"
	var cfg Config
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Routing.DefaultEngine != "aistudio" {
		t.Fatalf("default_engine b should normalize to aistudio, got %q", cfg.Routing.DefaultEngine)
	}
	if !cfg.GeminiWeb.Enabled {
		t.Fatal("engine_geminiweb should win over legacy engine_a")
	}
}

func TestNormalizeEngineName(t *testing.T) {
	cases := map[string]string{
		"a": "geminiweb", "gemini": "geminiweb", "GEMINIWEB": "geminiweb",
		"b": "aistudio", "AISTUDIO": "aistudio",
		"codex": "codex", "auto": "auto", "": "",
	}
	for in, want := range cases {
		if got := NormalizeEngineName(in); got != want {
			t.Fatalf("NormalizeEngineName(%q)=%q want %q", in, got, want)
		}
	}
}

// TeleAgent 的 enabled 用指针区分「没写」与「明确关闭」：旧配置没有
// teleagent 段时默认开启，显式 false 才关闭。
func TestTeleAgentEnabledDefault(t *testing.T) {
	var cfg Config
	if err := yaml.Unmarshal([]byte("server:\n  listen: ':8800'\n"), &cfg); err != nil {
		t.Fatal(err)
	}
	if !cfg.Engines.TeleAgent.On() {
		t.Fatal("没有 teleagent 段时应默认启用")
	}
	var off Config
	if err := yaml.Unmarshal([]byte("engines:\n  teleagent:\n    enabled: false\n"), &off); err != nil {
		t.Fatal(err)
	}
	if off.Engines.TeleAgent.On() {
		t.Fatal("显式 enabled: false 时应关闭")
	}
}

// Cursor 与 TeleAgent 相同：旧配置没有 cursor 段时默认开启，显式 false 才关闭。
func TestCursorEnabledDefault(t *testing.T) {
	var cfg Config
	if err := yaml.Unmarshal([]byte("server:\n  listen: ':8800'\n"), &cfg); err != nil {
		t.Fatal(err)
	}
	if !cfg.Engines.Cursor.On() {
		t.Fatal("没有 cursor 段时应默认启用")
	}
	var off Config
	if err := yaml.Unmarshal([]byte("engines:\n  cursor:\n    enabled: false\n"), &off); err != nil {
		t.Fatal(err)
	}
	if off.Engines.Cursor.On() {
		t.Fatal("显式 enabled: false 时应关闭")
	}
}

// Flow 与 TeleAgent 相同：旧配置只写了其他引擎、没有 flow 段时仍默认开启。
func TestFlowEnabledDefault(t *testing.T) {
	raw := "engines:\n  codex:\n    enabled: true\n"
	var cfg Config
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	if !cfg.Engines.Flow.On() {
		t.Fatal("没有 flow 段时应默认启用")
	}
	var off Config
	if err := yaml.Unmarshal([]byte("engines:\n  flow:\n    enabled: false\n"), &off); err != nil {
		t.Fatal(err)
	}
	if off.Engines.Flow.On() {
		t.Fatal("显式 enabled: false 时应关闭")
	}
}

func TestFlowIdleRefreshDefault(t *testing.T) {
	if Default().Engines.Flow.RefreshSeconds != DefaultFlowIdleRefreshSeconds {
		t.Fatalf("Default Flow refresh = %d, want %d", Default().Engines.Flow.RefreshSeconds, DefaultFlowIdleRefreshSeconds)
	}
	if Default().Engines.FlowMusic.RefreshSeconds != DefaultFlowIdleRefreshSeconds {
		t.Fatalf("Default Flow Music refresh = %d, want %d", Default().Engines.FlowMusic.RefreshSeconds, DefaultFlowIdleRefreshSeconds)
	}
	if (FlowConfig{}).RefreshInterval() != 25*time.Minute {
		t.Fatalf("empty FlowConfig interval = %s, want 25m", (FlowConfig{}).RefreshInterval())
	}
	if (FlowMusicConfig{RefreshSeconds: 1800}).RefreshInterval() != 30*time.Minute {
		t.Fatalf("custom Flow Music interval = %s, want 30m", (FlowMusicConfig{RefreshSeconds: 1800}).RefreshInterval())
	}
	path := filepath.Join(t.TempDir(), "cfg.yaml")
	raw := "engines:\n  flow:\n    enabled: true\n  flowmusic:\n    enabled: true\n    refresh_seconds: 1200\n"
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Engines.Flow.RefreshSeconds != DefaultFlowIdleRefreshSeconds {
		t.Fatalf("Load() missing key = %d, want default %d", cfg.Engines.Flow.RefreshSeconds, DefaultFlowIdleRefreshSeconds)
	}
	if cfg.Engines.FlowMusic.RefreshSeconds != 1200 {
		t.Fatalf("Load() custom key = %d, want 1200", cfg.Engines.FlowMusic.RefreshSeconds)
	}
}
