// Package config 负责加载 web2api 的 YAML 配置与环境变量覆盖。
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"gopkg.in/yaml.v3"
	"time"
)

// Config 顶层配置。
type Config struct {
	Server    ServerConfig    `yaml:"server"`
	Routing   RoutingConfig   `yaml:"routing"`
	GeminiWeb EngineAConfig   `yaml:"engine_geminiweb"`
	AIStudio  EngineBConfig   `yaml:"engine_aistudio"`
	Engines   EnginesConfig   `yaml:"engines"`
	GeminiAPI GeminiAPIConfig `yaml:"gemini_api"`
}

// UnmarshalYAML 兼容 v0.3.8 及之前的配置键：engine_a/engine_b 分别映射到
// engine_geminiweb/engine_aistudio（新键优先）。
func (c *Config) UnmarshalYAML(value *yaml.Node) error {
	var raw struct {
		Server     ServerConfig    `yaml:"server"`
		Routing    RoutingConfig   `yaml:"routing"`
		GeminiWeb  EngineAConfig   `yaml:"engine_geminiweb"`
		AIStudio   EngineBConfig   `yaml:"engine_aistudio"`
		Engines    EnginesConfig   `yaml:"engines"`
		GeminiAPI  GeminiAPIConfig `yaml:"gemini_api"`
		EngineAOld EngineAConfig   `yaml:"engine_a"`
		EngineBOld EngineBConfig   `yaml:"engine_b"`
	}
	if err := value.Decode(&raw); err != nil {
		return err
	}
	*c = Config{
		Server:    raw.Server,
		Routing:   raw.Routing,
		GeminiWeb: raw.GeminiWeb,
		AIStudio:  raw.AIStudio,
		Engines:   raw.Engines,
		GeminiAPI: raw.GeminiAPI,
	}
	if isZero(c.GeminiWeb) {
		c.GeminiWeb = raw.EngineAOld
	}
	if isZero(c.AIStudio) {
		c.AIStudio = raw.EngineBOld
	}
	return nil
}

// isZero 判定配置段是否完全未设置（用于旧键回退）。
func isZero(v any) bool {
	return v == nil || reflect.DeepEqual(v, reflect.Zero(reflect.TypeOf(v)).Interface())
}

// EnginesConfig 订阅引擎 + 第三方 Key 引擎配置。
// 每个引擎独立账号池，账号在管理台运行时增删，也可用静态种子导入。
type EnginesConfig struct {
	Codex     CodexConfig     `yaml:"codex"`
	WorkBuddy WorkBuddyConfig `yaml:"workbuddy"`
	TeleAgent TeleAgentConfig `yaml:"teleagent"`
	Cursor    CursorConfig    `yaml:"cursor"`    // Cursor 订阅引擎（agent API 直连）
	Flow      FlowConfig      `yaml:"flow"`      // Google Flow 原生引擎
	FlowMusic FlowMusicConfig `yaml:"flowmusic"` // Google Flow Music 音乐生成
	Custom    CustomConfig    `yaml:"custom"`    // 第三方 OpenAI
}

// CustomConfig 第三方 OpenAI 兼容供应商（base_url + api_key）。
type CustomConfig struct {
	Enabled  bool                `yaml:"enabled"`
	Proxy    string              `yaml:"proxy"`
	Accounts []CustomAccountConf `yaml:"accounts"`
}

// CustomAccountConf 第三方 Key 种子账号。
type CustomAccountConf struct {
	Name    string   `yaml:"name"`
	BaseURL string   `yaml:"base_url"`
	APIKey  string   `yaml:"api_key"`
	Models  []string `yaml:"models"` // 可选；上游无 /v1/models 时手填
}

// CodexConfig GPT（ChatGPT）引擎：ChatGPT 订阅号（OAuth refresh_token）。
type CodexConfig struct {
	Enabled  bool               `yaml:"enabled"`
	Proxy    string             `yaml:"proxy"`
	Accounts []CodexAccountConf `yaml:"accounts"` // 静态种子（运行时账号请走管理台）
}

// CodexAccountConf Codex 种子账号（refresh_token 可从 Codex CLI ~/.codex/auth.json 导入）。
type CodexAccountConf struct {
	Name         string `yaml:"name"`
	RefreshToken string `yaml:"refresh_token"`
	Email        string `yaml:"email"`
}

// WorkBuddyConfig 腾讯 CodeBuddy/WorkBuddy 引擎。
type WorkBuddyConfig struct {
	Enabled  bool                   `yaml:"enabled"`
	Proxy    string                 `yaml:"proxy"`
	BaseURL  string                 `yaml:"base_url"`
	Accounts []WorkBuddyAccountConf `yaml:"accounts"`
}

// WorkBuddyAccountConf WorkBuddy 种子账号。
type WorkBuddyAccountConf struct {
	Name         string `yaml:"name"`
	Token        string `yaml:"token"`
	RefreshToken string `yaml:"refresh_token"`
	Email        string `yaml:"email"`
	// Site 是发行版：workbuddy（国服 copilot.tencent.com）/
	// workbuddy-ai（国际服 www.workbuddy.ai）。留空则按 base_url 或默认国服。
	Site         string `yaml:"site"`
	UID          string `yaml:"uid"`
	Domain       string `yaml:"domain"`
	EnterpriseID string `yaml:"enterprise_id"`
	BaseURL      string `yaml:"base_url"`
	Proxy        string `yaml:"proxy"`
}

// DefaultFlowIdleRefreshSeconds 是 Flow / Flow Music 空闲续期的默认间隔（25 分钟）。
// 落在 20–30 分钟范围内：既避免账号闲置几小时后登录态作废，又不至于过于频繁访问上游。
const DefaultFlowIdleRefreshSeconds = 1500

// MinFlowIdleRefreshSeconds 是生产环境空闲续期间隔的下限（1 分钟）。
const MinFlowIdleRefreshSeconds = 60

// FlowConfig Google Flow 原生引擎（flow.google.com 图片 / 视频生成）。
//
// 每次生成都要先拿一个 reCAPTCHA token，打码靠本机的 Chrome / Edge：
// BrowserPath 留空则自动探测，Headless 决定是否无头运行。
//
// Enabled 用指针区分「没写」和「明确关闭」。配置加载会整段替换 engines，
// 旧配置没有 flow 段时不能因为缺键就把引擎判成未启用。默认开启，只有显式
// enabled: false 才关闭。
type FlowConfig struct {
	Enabled *bool  `yaml:"enabled"`
	Proxy   string `yaml:"proxy"`
	// BrowserPath 浏览器可执行文件路径（留空自动探测）。
	BrowserPath string `yaml:"browser_path"`
	// Headless 是否无头运行浏览器；默认无头。
	Headless *bool `yaml:"headless"`
	// WarmupSeconds 打码页面的预热等待秒数（留空用默认值 4）。
	WarmupSeconds *float64 `yaml:"warmup_seconds"`
	// RefreshSeconds 空闲时访问项目页、续期 Cookie 并写回的间隔秒数。
	// 默认 1500（25 分钟）。0 或未配置表示使用默认值。由服务启动后的进程内循环执行，
	// 不依赖生成请求，也不走管理台「立即检查」。
	RefreshSeconds int `yaml:"refresh_seconds"`
}

// On 引擎是否启用：未配置时默认开启，显式 false 才关闭。
func (c FlowConfig) On() bool { return c.Enabled == nil || *c.Enabled }

// FlowMusicConfig Google Flow Music 原生音乐引擎（www.flowmusic.app，Lyria 3.5 / Lyria 3 Pro）。
//
// 账号凭据是 Supabase 会话（refresh_token 轮换），在管理台导入。AnonKey 是
// sb.flowmusic.app 的公开 anon key：不写进仓库，由部署者从浏览器请求头里抓取后
// 配在这里，或随账号凭据（apikey 字段）保存；账号上的值优先。
//
// Enabled 与 Flow 一样用指针区分「没写」和「明确关闭」：默认开启，没有账号时
// 不认领任何模型，也不出现在 /v1/models。
type FlowMusicConfig struct {
	Enabled *bool  `yaml:"enabled"`
	Proxy   string `yaml:"proxy"`
	// BaseURL 站点地址，默认 https://www.flowmusic.app。
	BaseURL string `yaml:"base_url"`
	// AuthURL Supabase Auth 地址，默认 https://sb.flowmusic.app。
	AuthURL string `yaml:"auth_url"`
	// AnonKey Supabase 公开 anon key（刷新 token 时的 apikey 头）。
	AnonKey string `yaml:"anon_key"`
	// TimeoutSeconds 单次生成（含排队、两个版本完成）的总超时，默认 300。
	TimeoutSeconds int `yaml:"timeout_seconds"`
	// ImageWaitSeconds 音频就绪后再等待封面 image_url 的秒数，默认 90。
	// 超时仍返回音频，并在 warnings 里说明封面未就绪。
	ImageWaitSeconds int `yaml:"image_wait_seconds"`
	// RefreshSeconds 空闲时刷新 Supabase 会话并写回轮换后 token 的间隔秒数。
	// 默认 1500（25 分钟）。0 或未配置表示使用默认值。access_token 仍充足时不会
	// 额外轮换 refresh_token。由服务启动后的进程内循环执行，不依赖生成请求。
	RefreshSeconds int `yaml:"refresh_seconds"`
}

// On 引擎是否启用：未配置时默认开启，显式 false 才关闭。
func (c FlowMusicConfig) On() bool { return c.Enabled == nil || *c.Enabled }

// HeadlessEnabled 是否无头运行浏览器：默认无头。
func (c FlowConfig) HeadlessEnabled() bool {
	if c.Headless == nil {
		return true
	}
	return *c.Headless
}

// Warmup 返回打码预热时长（秒）。
func (c FlowConfig) Warmup() float64 {
	if c.WarmupSeconds == nil {
		return 4
	}
	return *c.WarmupSeconds
}

// RefreshInterval 返回空闲 Cookie 续期间隔。未配置时用默认 25 分钟。
func (c FlowConfig) RefreshInterval() time.Duration {
	return flowIdleRefreshInterval(c.RefreshSeconds)
}

// RefreshInterval 返回空闲会话续期间隔。未配置时用默认 25 分钟。
func (c FlowMusicConfig) RefreshInterval() time.Duration {
	return flowIdleRefreshInterval(c.RefreshSeconds)
}

func flowIdleRefreshInterval(seconds int) time.Duration {
	if seconds <= 0 {
		seconds = DefaultFlowIdleRefreshSeconds
	}
	return time.Duration(seconds) * time.Second
}

// TeleAgentConfig 中国电信天翼 AI「星辰超级智能体」引擎。
//
// Enabled 用指针区分「没写」和「明确关闭」：旧版配置里没有 teleagent 段，
// 升级后不该因为缺一个键就把已经导入的账号全部判成「引擎未启用」。默认开启，
// 只有显式写 enabled: false 才关闭。
type TeleAgentConfig struct {
	Enabled  *bool                  `yaml:"enabled"`
	Proxy    string                 `yaml:"proxy"`
	Accounts []TeleAgentAccountConf `yaml:"accounts"`
}

// On 引擎是否启用：未配置时默认开启，显式 false 才关闭。
func (c TeleAgentConfig) On() bool { return c.Enabled == nil || *c.Enabled }

// TeleAgentAccountConf TeleAgent 种子账号（凭据为本机桌面端登录态，通常由
// scripts/import-teleagent-accounts.go 导入，而不是手写配置）。
type TeleAgentAccountConf struct {
	Name       string `yaml:"name"`
	Token      string `yaml:"token"`
	DeviceID   string `yaml:"device_id"`
	InstallID  string `yaml:"install_id"`
	APIKey     string `yaml:"api_key"`
	AppVersion string `yaml:"app_version"`
	Scope      string `yaml:"scope"`
	Email      string `yaml:"email"`
	Proxy      string `yaml:"proxy"`
}

// CursorConfig Cursor 订阅引擎：贴 access token 或用户 API key，走 agent API 的 Connect 双向流。
//
// Enabled 用指针区分「没写」和「明确关闭」：旧配置里没有 cursor 段，升级后不该因为
// 缺一个键就把已经导入的账号判成「引擎未启用」。默认开启，只有显式写 enabled: false 才关闭。
type CursorConfig struct {
	Enabled  *bool               `yaml:"enabled"`
	Proxy    string              `yaml:"proxy"`
	Version  string              `yaml:"version"` // 上报的客户端版本，空则用引擎内置默认值
	Accounts []CursorAccountConf `yaml:"accounts"`
}

// On 引擎是否启用：未配置时默认开启，显式 false 才关闭。
func (c CursorConfig) On() bool { return c.Enabled == nil || *c.Enabled }

// CursorAccountConf Cursor 种子账号。Token 与 APIKey 至少填一个：
// API key 在首次使用时兑换成 access token，只留在内存里。
type CursorAccountConf struct {
	Name   string `yaml:"name"`
	Token  string `yaml:"token"`
	APIKey string `yaml:"api_key"`
	TeamID string `yaml:"team_id"` // 可选；只有凭据本身带团队信息时才会上报团队头
	Proxy  string `yaml:"proxy"`
}

// GeminiAPIConfig configures the official backend independently of web accounts.
// TimeoutSeconds=0 allows long background event streams without a total deadline.
type GeminiAPIConfig struct {
	Enabled        bool   `yaml:"enabled"`
	BaseURL        string `yaml:"base_url"`
	APIKey         string `yaml:"api_key"`
	AccessToken    string `yaml:"access_token"`
	Proxy          string `yaml:"proxy"`
	TimeoutSeconds int    `yaml:"timeout_seconds"`
}

// ServerConfig HTTP 服务配置。
type ServerConfig struct {
	Listen   string   `yaml:"listen"`   // 监听地址，如 0.0.0.0:8800
	APIKeys  []string `yaml:"api_keys"` // 种子 Key（启动时导入 Key 库，可空）
	DBPath   string   `yaml:"db_path"`  // SQLite 路径（号池/Key/用量）
	LogLevel string   `yaml:"log_level"`
	// 运行日志文件：默认写入 db_path 同级的 logs/ 目录，按天/大小轮转并保留 N 天。
	// LogDir 显式设为 "-" 可关闭文件日志，只保留 stdout。
	LogDir       string `yaml:"log_dir"`
	LogMaxDays   int    `yaml:"log_max_days"`
	LogMaxSizeMB int    `yaml:"log_max_size_mb"`
	LogConsole   *bool  `yaml:"log_console"` // 是否同时写 stdout，默认 true
}

// RoutingConfig 模型路由配置。
type RoutingConfig struct {
	DefaultEngine   string   `yaml:"default_engine"`          // auto | geminiweb | aistudio | codex | workbuddy | workbuddy-ai | teleagent | cursor | flow | flowmusic | custom
	GeminiWebModels []string `yaml:"engine_geminiweb_models"` // 强制走 Gemini Web 的模型名（前缀匹配）
	AIStudioModels  []string `yaml:"engine_aistudio_models"`  // 强制走 AI Studio 的模型名（前缀匹配）
	// EngineModels 按引擎名指定强制路由的模型（如 codex: [gpt-*]），
	// 优先级高于 engine_geminiweb/aistudio_models。
	EngineModels map[string][]string `yaml:"engine_models"`
	// ModelKinds 显式声明模型用途：模型名（支持前缀与 * 通配）→ 用途。
	// 用途取值 chat | image | video | music | speech | embedding | other。
	//
	// 网关平时按模型名里的关键词猜用途（veo/video/omni → 视频）。第三方供应商
	// 的模型名不一定带这些字样（sora、kling 之类），猜不中就会被当成对话模型，
	// 视频请求打到 /v1/chat/completions 上。这里显式声明，声明优先于猜测。
	ModelKinds map[string]string `yaml:"model_kinds"`
}

// UnmarshalYAML 兼容旧键 engine_a_models/engine_b_models，并把 default_engine
// 的历史值 a/b 归一成 geminiweb/aistudio。
func (r *RoutingConfig) UnmarshalYAML(value *yaml.Node) error {
	var raw struct {
		DefaultEngine   string              `yaml:"default_engine"`
		GeminiWebModels []string            `yaml:"engine_geminiweb_models"`
		AIStudioModels  []string            `yaml:"engine_aistudio_models"`
		EngineAOld      []string            `yaml:"engine_a_models"`
		EngineBOld      []string            `yaml:"engine_b_models"`
		EngineModels    map[string][]string `yaml:"engine_models"`
		ModelKinds      map[string]string   `yaml:"model_kinds"`
	}
	if err := value.Decode(&raw); err != nil {
		return err
	}
	*r = RoutingConfig{
		DefaultEngine:   NormalizeEngineName(raw.DefaultEngine),
		GeminiWebModels: raw.GeminiWebModels,
		AIStudioModels:  raw.AIStudioModels,
		EngineModels:    raw.EngineModels,
		ModelKinds:      raw.ModelKinds,
	}
	if len(r.GeminiWebModels) == 0 {
		r.GeminiWebModels = raw.EngineAOld
	}
	if len(r.AIStudioModels) == 0 {
		r.AIStudioModels = raw.EngineBOld
	}
	return nil
}

// NormalizeEngineName 把历史引擎名归一为当前标识：a→geminiweb、b→aistudio。
// gemini 是 a 的既有别名。未知值原样返回，交由上层校验。
func NormalizeEngineName(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "a", "gemini":
		return "geminiweb"
	case "b":
		return "aistudio"
	default:
		return strings.ToLower(strings.TrimSpace(name))
	}
}

// EngineAConfig Gemini 网页版：gemini.google.com（原生 Go 逆向）。
type EngineAConfig struct {
	Enabled        bool          `yaml:"enabled"`
	Proxy          string        `yaml:"proxy"` // 可选 http(s)/socks5 代理
	RefreshSeconds int           `yaml:"refresh_seconds"`
	TimeoutSeconds int           `yaml:"timeout_seconds"`
	Accounts       []AccountConf `yaml:"accounts"`
}

// AccountConf Gemini 网页版的单个账号。
type AccountConf struct {
	Name   string `yaml:"name"`
	PSID   string `yaml:"psid"`   // __Secure-1PSID
	PSIDTS string `yaml:"psidts"` // __Secure-1PSIDTS
}

// EngineBConfig AI Studio。
// mode=native（默认）：内置纯 Go 逆向（WAA go 后端，零浏览器依赖），读取 auth 目录账号。
// mode=upstream：转发到已部署的 OpenAI 兼容服务。
type EngineBConfig struct {
	Enabled bool   `yaml:"enabled"`
	Mode    string `yaml:"mode"` // native | upstream

	// native 模式
	AuthStates            string `yaml:"auth_states"` // 账号目录（storage-state.json），支持逗号分隔多路径
	Proxy                 string `yaml:"proxy"`
	RoutingStrategy       string `yaml:"routing_strategy"`  // round-robin | account-sticky
	UpstreamChannels      string `yaml:"upstream_channels"` // playground,build
	PerAccountConcurrency int    `yaml:"per_account_concurrency"`
	InitTimeoutSeconds    int    `yaml:"init_timeout_seconds"`
	RequestTimeoutSeconds int    `yaml:"request_timeout_seconds"`
	TemporaryChat         bool   `yaml:"temporary_chat"`
	RefreshSeconds        int    `yaml:"refresh_seconds"` // 模型目录刷新间隔

	// upstream 模式
	BaseURL     string `yaml:"base_url"`    // 如 http://127.0.0.1:2048
	APIKey      string `yaml:"api_key"`     // AI Studio 的 PROXY_API_KEY
	Passthrough bool   `yaml:"passthrough"` // 是否透传多模态端点
}

// Default 返回无需配置文件即可运行的默认配置。
func Default() *Config {
	return &Config{
		Server: ServerConfig{
			Listen:   "0.0.0.0:8800",
			APIKeys:  []string{"sk-web2api"},
			DBPath:   "data/web2api.db",
			LogLevel: "info",
		},
		Routing:   RoutingConfig{DefaultEngine: "auto"},
		GeminiAPI: GeminiAPIConfig{BaseURL: "https://generativelanguage.googleapis.com"},
		Engines: EnginesConfig{
			// 订阅引擎 + 第三方 Key 默认启用：管理台可直接加号，无需改 YAML 重启。
			// 没有账号时引擎空转不接单；真正发请求仍需号池里有可用账号。
			Codex: CodexConfig{Enabled: true},
			// base_url 留空：按账号的 site 推导（默认国服 copilot.tencent.com），
			// 旧版写死 www.codebuddy.ai 会把新号打到已废弃的端点上。
			WorkBuddy: WorkBuddyConfig{Enabled: true},
			// Enabled 留空：缺省开启。旧配置没有 flow 段时也能在管理台加号。
			Flow:      FlowConfig{RefreshSeconds: DefaultFlowIdleRefreshSeconds},
			FlowMusic: FlowMusicConfig{RefreshSeconds: DefaultFlowIdleRefreshSeconds},
			Custom:    CustomConfig{Enabled: true},
		},
		GeminiWeb: EngineAConfig{
			Enabled:        true,
			RefreshSeconds: 600,
			TimeoutSeconds: 300,
		},
		AIStudio: EngineBConfig{
			Enabled:               true,
			Mode:                  "native",
			AuthStates:            "auth",
			RoutingStrategy:       "round-robin",
			UpstreamChannels:      "playground,build",
			PerAccountConcurrency: 2,
			InitTimeoutSeconds:    120,
			RequestTimeoutSeconds: 300,
			RefreshSeconds:        300,
		},
	}
}

// Load 从文件加载配置，支持环境变量覆盖关键项。配置文件是可选的；
// 文件不存在或被 Docker 错误地挂载成目录时，直接使用默认配置。
func Load(path string) (*Config, error) {
	cfg := Default()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			applyEnv(cfg)
			return cfg, nil
		}
		if info, statErr := os.Stat(path); statErr == nil && info.IsDir() {
			applyEnv(cfg)
			return cfg, nil
		}
		return nil, fmt.Errorf("读取配置文件失败: %w", err)
	}
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("解析配置文件失败: %w", err)
	}

	applyEnv(cfg)
	return cfg, nil
}

func applyEnv(cfg *Config) {
	// 环境变量覆盖
	if v := os.Getenv("WEB2API_GEMINI_API_KEY"); v != "" {
		cfg.GeminiAPI.APIKey = v
		cfg.GeminiAPI.Enabled = true
	}
	if v := os.Getenv("WEB2API_GEMINI_ACCESS_TOKEN"); v != "" {
		cfg.GeminiAPI.AccessToken = v
		cfg.GeminiAPI.Enabled = true
	}
	if v := os.Getenv("WEB2API_GEMINI_BASE_URL"); v != "" {
		cfg.GeminiAPI.BaseURL = v
	}
	if v := os.Getenv("WEB2API_GEMINI_PROXY"); v != "" {
		cfg.GeminiAPI.Proxy = v
	}
	if v := os.Getenv("WEB2API_LISTEN"); v != "" {
		cfg.Server.Listen = v
	}
	if v := os.Getenv("WEB2API_API_KEYS"); v != "" {
		cfg.Server.APIKeys = splitCSV(v)
	}
	if v := os.Getenv("WEB2API_DB_PATH"); v != "" {
		cfg.Server.DBPath = v
	}
	if v := os.Getenv("WEB2API_DEFAULT_ENGINE"); v != "" {
		cfg.Routing.DefaultEngine = NormalizeEngineName(v)
	}
	if v := os.Getenv("WEB2API_ENGINE_B_URL"); v != "" {
		cfg.AIStudio.BaseURL = v
	}
	if v := os.Getenv("WEB2API_ENGINE_B_KEY"); v != "" {
		cfg.AIStudio.APIKey = v
	}
	if v := os.Getenv("WEB2API_PROXY"); v != "" {
		cfg.GeminiWeb.Proxy = v
	}

	// 默认值
	if cfg.Server.Listen == "" {
		cfg.Server.Listen = "0.0.0.0:8800"
	}
	if cfg.Server.DBPath == "" {
		cfg.Server.DBPath = "data/web2api.db"
	}
	if cfg.Server.LogLevel == "" {
		cfg.Server.LogLevel = "info"
	}
	if cfg.Server.LogDir == "" {
		cfg.Server.LogDir = filepath.Join(filepath.Dir(cfg.Server.DBPath), "logs")
	}
	if cfg.Server.LogMaxDays <= 0 {
		cfg.Server.LogMaxDays = 7
	}
	if cfg.Server.LogMaxSizeMB <= 0 {
		cfg.Server.LogMaxSizeMB = 50
	}
	if cfg.Routing.DefaultEngine == "" {
		cfg.Routing.DefaultEngine = "auto"
	}
	if cfg.GeminiWeb.RefreshSeconds == 0 {
		cfg.GeminiWeb.RefreshSeconds = 600
	}
	if cfg.Engines.Flow.RefreshSeconds == 0 {
		cfg.Engines.Flow.RefreshSeconds = DefaultFlowIdleRefreshSeconds
	}
	if cfg.Engines.FlowMusic.RefreshSeconds == 0 {
		cfg.Engines.FlowMusic.RefreshSeconds = DefaultFlowIdleRefreshSeconds
	}
	if cfg.GeminiWeb.TimeoutSeconds == 0 {
		cfg.GeminiWeb.TimeoutSeconds = 300
	}
	if cfg.AIStudio.BaseURL == "" {
		cfg.AIStudio.BaseURL = "http://127.0.0.1:2048"
	}
}

func splitCSV(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}
