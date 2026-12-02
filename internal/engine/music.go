// music.go 音乐生成的跨引擎公共类型（统一规范）。
//
// 音乐生成各家供应商的协议完全不同（Flow Music 的 Producer 工具调用、
// AI Studio 原生的 AUDIO 模态、Gemini Interactions 的 output_audio、
// 第三方 OpenAI 兼容的 /v1/music/generations），但网关层只关心两件事：
//
//   - 一次请求要表达什么（风格描述、歌词、时长、BPM、种子、标题…）
//   - 一次生成产出什么（一首或多首歌，每首有音频地址、歌词、时长）
//
// 所以把「网关看得见」的那部分抽到这里，形成唯一的对外规范：
// 所有音乐生成接口（/v1/music/generations、/v1/audio/generations、
// /v1/chat/completions 里的音乐模型）都走这一套请求字段与响应结构。
//
// 字段与校验规则沿用 Flow Music（Lyria）的规范，它是第一个真正实现
// 「一次生成返回多首、带 bpm/seed/时长」的引擎，把它当基准可以让所有
// 音乐入口对调用方呈现同一个形状。
package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"web2api/internal/model"
)

// 音乐生成的时长范围（秒）。与 Flow Music 网页端的滑块一致。
const (
	// MinDurationSeconds 最短时长 1:00。
	MinDurationSeconds = 60
	// MaxDurationSeconds 最长时长 3:00。
	MaxDurationSeconds = 180
	// DefaultDurationSeconds 默认时长 1:00。
	DefaultDurationSeconds = 60
)

// maxSafeSeed 网页端把 seed 当 JSON 数字发送，超过 2^53-1 会在浏览器里丢精度。
const maxSafeSeed = int64(1)<<53 - 1

// instrumentalTag 纯音乐（无人声）时使用的歌词占位标签。
const instrumentalTag = "[Instrumental]"

// defaultTitle 没有指定标题时使用的默认标题。
const defaultTitle = "Untitled"

// lyricsNamespace 是网页端 lyricsIdFromLyricsText 使用的 UUIDv5 命名空间
// （公开前端常量，不是凭据）：lyrics_id = uuidv5(歌词文本, 该命名空间)。
var lyricsNamespace = uuid.MustParse("b8f9e3a1-7c2d-4f5e-9a8b-1c3d5e7f9a2b")

// MusicRequest 是一次音乐生成请求（供应商无关）。
//
// 字段都是统一的对外规范：调用方填这些字段，网关翻译成各家上游的协议，
// 再把各家上游的产出翻译回统一的响应结构。
type MusicRequest struct {
	// Model 模型 ID（不带 models/ 前缀）。
	Model string
	// Prompt 风格描述（sound_prompt，不含 BPM 后缀）。
	Prompt string
	// Instrumental 是否纯音乐（无人声）。
	Instrumental bool
	// Lyrics 歌词文本。
	Lyrics string
	// DurationSeconds 时长（秒）。0 表示 Auto（由上游决定）。
	DurationSeconds int
	// BPM 速度；0 表示不指定。
	BPM int
	// Seed 随机种子；nil 表示不指定。
	Seed *int64
	// Title 曲目标题。
	Title string
	// Ghostwriter 词曲生成档位：standard / pro。
	Ghostwriter string
	// ResponseFormat 期望的响应格式：空（JSON）/ wav / m4a / mp3 / audio / binary。
	ResponseFormat string
	// Warnings 参数被归一化时产生的提示（如时长被截断）。
	Warnings []string
}

// MusicClip 是一首生成出来的歌（响应 data[] 的一项）。
//
// 各家上游的产出字段不同（Flow Music 有 clip_id/operation_id/A/B 版本，
// AI Studio 只有一段 inline audio，第三方可能只给一个 URL），
// 统一后每个字段都可缺省：调用方按需取用。
type MusicClip struct {
	// Index 序号，从 0 开始。
	Index int `json:"index"`
	// Variant 版本标识（如 A / B）；只有一个版本时为空。
	Variant string `json:"variant,omitempty"`
	// ClipID 上游的成品 ID（Flow Music 的 clip_id）。
	ClipID string `json:"clip_id,omitempty"`
	// OperationID 上游的生成任务 ID（Flow Music 的 operation_id）。
	OperationID string `json:"operation_id,omitempty"`
	// Title 曲目标题。
	Title string `json:"title,omitempty"`
	// URL 音频地址（可下载）。
	URL string `json:"url,omitempty"`
	// B64JSON 内联音频的 Base64 内容（上游只给字节时用）。
	B64JSON string `json:"b64_json,omitempty"`
	// MIMEType 音频 MIME 类型（audio/mp4、audio/wav、audio/mpeg…）。
	MIMEType string `json:"mime_type,omitempty"`
	// AudioURL 音频直链（与 URL 同义，保留是为了对齐 Flow Music 的字段名）。
	AudioURL string `json:"audio_url,omitempty"`
	// WavURL WAV 格式直链（上游提供时才有）。
	WavURL string `json:"wav_url,omitempty"`
	// ImageURL 封面图地址（上游提供时才有）。
	ImageURL string `json:"image_url,omitempty"`
	// VideoURL 上游附带的相关视频地址（Flow Music 可返回）。
	VideoURL string `json:"video_url,omitempty"`
	// Duration 时长（秒）。
	Duration float64 `json:"duration,omitempty"`
	// Lyrics 歌词文本。
	Lyrics string `json:"lyrics,omitempty"`
	// Text 歌词文本（与 Lyrics 同值，对齐 data[].text 的通用写法）。
	Text string `json:"text,omitempty"`
	// HasVocals 是否含人声。
	HasVocals *bool `json:"has_vocals,omitempty"`
	// CreatedAt 上游给出的创建时间。
	CreatedAt string `json:"created_at,omitempty"`
}

// MusicResult 是一次音乐生成的结果。
type MusicResult struct {
	// Clips 生成出来的歌（可能多首）。
	Clips []MusicClip
	// ActualModel 实际接单的模型（上游可能与请求的模型 ID 不同）。
	ActualModel string
	// Engine 接单的引擎名（网关据此定位账号与用量归属）。
	Engine string
	// Warnings 生成过程中的提示（如只拿到一个版本）。
	Warnings []string
	// Usage 上游返回的权威用量（没有时由网关估算）。
	Usage *model.TokenUsage
	// Meta 生成元信息（供应商无关的部分）。
	Meta MusicMeta
}

// MusicMeta 是响应里附带的生成元信息（供应商无关）。
//
// 统一规范下这里只放各供应商共通或可推导的信息；供应商专有信息
// 由引擎放进 MusicResult.Extra。
type MusicMeta struct {
	// SelectedModel 实际选中的上游模型名。
	SelectedModel string `json:"selected_model,omitempty"`
	// SoundPrompt 实际生效的风格描述（含 BPM 后缀）。
	SoundPrompt string `json:"sound_prompt,omitempty"`
	// LyricsText 实际生效的歌词文本。
	LyricsText string `json:"lyrics_text,omitempty"`
	// Instrumental 是否纯音乐。
	Instrumental bool `json:"instrumental"`
	// DurationSeconds 实际时长（0 = Auto）。
	DurationSeconds int `json:"duration_seconds,omitempty"`
	// AutoDuration 时长是否由上游自动决定。
	AutoDuration bool `json:"auto_duration,omitempty"`
	// BPM 实际速度（0 = 不指定）。
	BPM int `json:"bpm,omitempty"`
	// Seed 实际种子（nil = 不指定）。
	Seed *int64 `json:"seed,omitempty"`
	// Ghostwriter 词曲档位。
	Ghostwriter string `json:"ghostwriter,omitempty"`
	// ABTestID 上游的 A/B 批次 ID（有多版本时才有）。
	ABTestID string `json:"a_b_test_id,omitempty"`
}

// MusicResponse 是 /v1/music/generations 的统一响应体。
type MusicResponse struct {
	// Created 响应时间（Unix 秒）。
	Created int64 `json:"created"`
	// Model 请求的模型 ID。
	Model string `json:"model"`
	// Data 生成出来的歌。
	Data []MusicClip `json:"data"`
	// Usage 本次请求的用量。
	Usage model.TokenUsage `json:"usage"`
	// Warnings 生成过程中的提示。
	Warnings []string `json:"warnings,omitempty"`
	// Music 生成元信息。
	Music MusicMeta `json:"music"`
}

// MusicEngine 由能承接音乐生成的引擎实现。
//
// 各引擎内部的方法名与协议保持原样（Flow Music 叫 Generate、
// AI Studio 走对话协议、upstream 走 chatMusic），适配层负责把它们
// 翻译成统一的 MusicRequest / MusicResult。
type MusicEngine interface {
	// GenerateMusic 生成音乐。参数问题返回 ErrInvalidRequest，
	// 模型不存在返回 NewModelNotFound，引擎不可用返回 UnavailableError。
	GenerateMusic(ctx context.Context, request MusicRequest) (*MusicResult, error)
}

// MusicMediaCollector 收集对话协议里的媒体产物（统一规范的 Chat 路径用）。
//
// 有些引擎的音乐产出就是对话协议里的媒体事件（AI Studio 的 AUDIO 模态、
// Gemini 的 inline data）。这些引擎直接实现本接口，
// 就不必再把媒体编码成 Markdown 文本再解析回来。
type MusicMediaCollector interface {
	// CollectMusicMedia 执行一次对话请求，返回媒体产物与用量。
	CollectMusicMedia(ctx context.Context, request MusicRequest) (MusicMedia, error)
}

// MusicMedia 是对话协议里的媒体产出。
type MusicMedia struct {
	// Clips 媒体片段（音频）。
	Clips []MusicClip
	// Text 上游同时返回的文本（歌词、说明）。
	Text string
	// Usage 上游返回的权威用量。
	Usage *model.TokenUsage
}

// MusicBinaryFetcher 由「响应格式要求直接返回音频字节」的引擎实现。
//
// 网关本身不下载音频（它没有 http.Client），所以字节获取留在引擎里：
// 引擎要么已经有字节（inline audio），要么能替网关把上游的音频拉下来。
type MusicBinaryFetcher interface {
	// FetchMusicAudio 取第一首（或指定 index）的音频字节。
	// index 为 -1 时表示取第一首。
	FetchMusicAudio(ctx context.Context, request MusicRequest, result *MusicResult, index int) (MusicAudio, error)
}

// MusicAudio 是可以直接写给客户端的音频字节。
type MusicAudio struct {
	// Data 音频字节。
	Data []byte
	// MIME MIME 类型。
	MIME string
	// Name 文件名。
	Name string
	// ClipCount 本次生成一共产出了几首（响应头里告诉调用方）。
	ClipCount int
}

// ---- 请求解析 ----

// rawMusicRequest 是 /v1/music/generations 的请求体（宽松解析）。
type rawMusicRequest struct {
	Model           string          `json:"model"`
	Prompt          string          `json:"prompt"`
	Sound           string          `json:"sound"`
	SoundPrompt     string          `json:"sound_prompt"`
	Style           string          `json:"style"`
	Input           json.RawMessage `json:"input"`
	Messages        []rawMessage    `json:"messages"`
	Instrumental    *bool           `json:"instrumental"`
	Lyrics          *string         `json:"lyrics"`
	Duration        json.RawMessage `json:"duration"`
	Seconds         json.RawMessage `json:"seconds"`
	DurationSeconds json.RawMessage `json:"duration_seconds"`
	LengthS         json.RawMessage `json:"length_s"`
	BPM             json.RawMessage `json:"bpm"`
	Seed            json.RawMessage `json:"seed"`
	Title           string          `json:"title"`
	Ghostwriter     string          `json:"ghostwriter"`
	GhostwriterVer  string          `json:"ghostwriter_version"`
	ResponseFormat  json.RawMessage `json:"response_format"`
}

type rawMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

// ParseMusicRequest 解析并校验统一的音乐生成请求体。
//
// 这是唯一的入参解析点：网关、各引擎都调它，保证所有音乐入口
// 对「prompt 别名、时长写法、BPM 范围、种子范围」的判断完全一致。
// 参数问题返回 InvalidRequest（网关映射为 400）。
func ParseMusicRequest(body []byte) (MusicRequest, error) {
	var raw rawMusicRequest
	if err := json.Unmarshal(body, &raw); err != nil {
		return MusicRequest{}, InvalidRequest("请求体必须是合法 JSON")
	}
	out := MusicRequest{Model: strings.TrimPrefix(strings.TrimSpace(raw.Model), "models/")}
	out.Prompt = firstNonEmptyString(raw.Prompt, raw.Sound, raw.SoundPrompt, raw.Style, inputText(raw.Input), lastUserText(raw.Messages))
	if out.Prompt == "" {
		return MusicRequest{}, InvalidRequest("缺少 prompt（风格描述，也可用 sound / input / messages）")
	}
	if raw.Lyrics != nil {
		out.Lyrics = strings.TrimSpace(*raw.Lyrics)
	}
	switch {
	case raw.Instrumental != nil:
		out.Instrumental = *raw.Instrumental
	default:
		// 没写 instrumental：有歌词就是人声歌，没有歌词就是纯音乐。
		out.Instrumental = out.Lyrics == ""
	}
	if out.Instrumental && out.Lyrics != "" {
		out.Warnings = append(out.Warnings, "instrumental=true 时忽略 lyrics（与网页端一致）")
		out.Lyrics = ""
	}

	durRaw := firstRaw(raw.Duration, raw.Seconds, raw.DurationSeconds, raw.LengthS)
	dur, auto, err := parseMusicDuration(durRaw)
	if err != nil {
		return MusicRequest{}, err
	}
	switch {
	case auto:
		out.DurationSeconds = 0
	case dur == 0:
		out.DurationSeconds = DefaultDurationSeconds
	case dur < MinDurationSeconds:
		out.DurationSeconds = MinDurationSeconds
		out.Warnings = append(out.Warnings, fmt.Sprintf("duration %ds 小于最短 %ds，已按 %ds 生成", dur, MinDurationSeconds, MinDurationSeconds))
	case dur > MaxDurationSeconds:
		out.DurationSeconds = MaxDurationSeconds
		out.Warnings = append(out.Warnings, fmt.Sprintf("duration %ds 超过最长 %ds，已按 %ds 生成", dur, MaxDurationSeconds, MaxDurationSeconds))
	default:
		out.DurationSeconds = dur
	}

	if len(raw.BPM) > 0 && string(raw.BPM) != "null" {
		bpm, err := parseMusicIntValue(raw.BPM)
		if err != nil || bpm < 1 || bpm > 999 {
			return MusicRequest{}, InvalidRequest("bpm 必须是 1–999 的整数")
		}
		out.BPM = int(bpm)
	}
	if len(raw.Seed) > 0 && string(raw.Seed) != "null" {
		seed, err := parseMusicIntValue(raw.Seed)
		if err != nil || seed < 0 || seed > maxSafeSeed {
			return MusicRequest{}, InvalidRequest(fmt.Sprintf("seed 必须是 0–%d 的整数", maxSafeSeed))
		}
		out.Seed = &seed
	}
	out.Title = strings.TrimSpace(raw.Title)
	gw := strings.ToLower(firstNonEmptyString(raw.Ghostwriter, raw.GhostwriterVer))
	switch gw {
	case "", "standard":
		out.Ghostwriter = "standard"
	case "pro":
		out.Ghostwriter = "pro"
	default:
		return MusicRequest{}, InvalidRequest("ghostwriter 只能是 standard 或 pro")
	}
	out.ResponseFormat = musicResponseFormat(raw.ResponseFormat)
	return out, nil
}

// WantsBinaryAudio 判断响应格式是否要求直接返回音频字节。
//
// 统一规范里 response_format 是字符串或 {"type":"audio"} 对象；
// 空值表示返回 JSON。
func WantsBinaryAudio(responseFormat string) bool {
	switch strings.ToLower(strings.TrimSpace(responseFormat)) {
	case "mp3", "wav", "m4a", "mp4", "audio", "binary", "audio/wav", "audio/mp4", "audio/mpeg":
		return true
	}
	return false
}

// MusicResponseFormat 归一化 response_format：返回小写字符串，空表示 JSON。
func MusicResponseFormat(raw json.RawMessage) string {
	return musicResponseFormat(raw)
}

func musicResponseFormat(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.ToLower(strings.TrimSpace(s))
	}
	var obj struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		return strings.ToLower(strings.TrimSpace(obj.Type))
	}
	return ""
}

func firstRaw(vals ...json.RawMessage) json.RawMessage {
	for _, v := range vals {
		if s := strings.TrimSpace(string(v)); s != "" && s != "null" {
			return v
		}
	}
	return nil
}

// parseMusicDuration 支持秒数（90、"90"）、"m:ss"（"1:30"）与 "auto"。
// 返回 (秒, 是否 auto)。
func parseMusicDuration(raw json.RawMessage) (int, bool, error) {
	if len(raw) == 0 {
		return 0, false, nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		s = strings.TrimSpace(strings.ToLower(s))
		if s == "" {
			return 0, false, nil
		}
		if s == "auto" {
			return 0, true, nil
		}
		if m, sec, ok := strings.Cut(s, ":"); ok {
			mi, err1 := strconv.Atoi(m)
			si, err2 := strconv.Atoi(sec)
			if err1 != nil || err2 != nil || mi < 0 || si < 0 || si > 59 {
				return 0, false, InvalidRequest("duration 格式应为秒数或 m:ss")
			}
			return mi*60 + si, false, nil
		}
		s = strings.TrimSuffix(s, "s")
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || f < 0 {
			return 0, false, InvalidRequest("duration 必须是非负秒数、m:ss 或 auto")
		}
		return int(math.Round(f)), false, nil
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil || f < 0 {
		return 0, false, InvalidRequest("duration 必须是非负秒数、m:ss 或 auto")
	}
	if f == 0 {
		// 显式 0 表示 Auto（网页端「自动时长」）。
		return 0, true, nil
	}
	return int(math.Round(f)), false, nil
}

func parseMusicIntValue(raw json.RawMessage) (int64, error) {
	s := strings.TrimSpace(string(raw))
	s = strings.Trim(s, "\"")
	if strings.ContainsAny(s, ".eE") {
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || f != math.Trunc(f) || math.Abs(f) > float64(maxSafeSeed) {
			return 0, fmt.Errorf("not an integer")
		}
		return int64(f), nil
	}
	return strconv.ParseInt(s, 10, 64)
}

func inputText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var parts []any
	if json.Unmarshal(raw, &parts) == nil {
		return strings.TrimSpace(partsText(parts))
	}
	return ""
}

func partsText(parts []any) string {
	var b []string
	for _, p := range parts {
		switch v := p.(type) {
		case string:
			b = append(b, v)
		case map[string]any:
			if t, _ := v["text"].(string); strings.TrimSpace(t) != "" {
				b = append(b, t)
			}
		}
	}
	return strings.Join(b, "\n")
}

func lastUserText(msgs []rawMessage) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if !strings.EqualFold(msgs[i].Role, "user") {
			continue
		}
		switch c := msgs[i].Content.(type) {
		case string:
			return strings.TrimSpace(c)
		case []any:
			return strings.TrimSpace(partsText(c))
		}
	}
	return ""
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// formatDuration 秒 → m:ss（网页端 [End - m:ss] 的写法）。
func formatDuration(sec int) string {
	return fmt.Sprintf("%d:%02d", sec/60, sec%60)
}

// LyricsText 按网页端 _constructCreateArgs 组装歌词文本：
// 纯音乐为 [Instrumental]，否则为用户歌词；设置了时长时在末尾追加 [End - m:ss]。
func (r MusicRequest) LyricsText() string {
	text := r.Lyrics
	if r.Instrumental {
		text = instrumentalTag
	}
	if r.DurationSeconds > 0 {
		end := "[End - " + formatDuration(r.DurationSeconds) + "]"
		if text != "" {
			text = text + "\n" + end
		} else {
			text = end
		}
	}
	return text
}

// LyricsID 与网页端 lyricsIdFromLyricsText 一致：纯 [Instrumental] 或空文本为 ""，
// 其余为 uuidv5(text, lyricsNamespace)。
func LyricsID(text string) string {
	if text == instrumentalTag || strings.TrimSpace(text) == "" {
		return ""
	}
	return uuid.NewSHA1(lyricsNamespace, []byte(text)).String()
}

// SoundPrompt BPM 没有独立字段，按网页端写法追加 ", N bpm"。
func (r MusicRequest) SoundPrompt() string {
	p := strings.TrimSpace(r.Prompt)
	if r.BPM > 0 {
		if p != "" {
			return fmt.Sprintf("%s, %d bpm", p, r.BPM)
		}
		return fmt.Sprintf("%d bpm", r.BPM)
	}
	return p
}

// DefaultTitle 没有指定标题时使用的默认标题。
func DefaultTitle() string { return defaultTitle }

// NormalizeMusicClips 把片段整理成统一规范的形状。
//
// 各家上游给的片段编号与版本标识五花八门（Flow Music 用小写 "a"/"b"
// 且不编号，第三方直接回传自己的 index），统一规范里约定：
//
//   - index 从 0 开始连续编号，由网关负责，引擎不用管；
//   - variant 大写（"A"/"B"），没有版本时为空。
//
// 引擎与网关都调用它，保证同一次生成在不同路径上（原生、类型化、
// Chat 兜底）渲染出的 data[] 完全一样。
func NormalizeMusicClips(clips []MusicClip) []MusicClip {
	out := make([]MusicClip, 0, len(clips))
	for _, c := range clips {
		c.Index = len(out)
		c.Variant = strings.ToUpper(strings.TrimSpace(c.Variant))
		out = append(out, c)
	}
	return out
}

// MusicMarkdown 把结果渲染成 Markdown 媒体列表（供 Chat 路径复用）。
func MusicMarkdown(clips []MusicClip) string {
	return MusicMarkdownWithWarnings(clips, nil)
}

// MusicMarkdownWithWarnings 把结果渲染成 Markdown 媒体列表，并附上生成提示。
func MusicMarkdownWithWarnings(clips []MusicClip, warnings []string) string {
	var b strings.Builder
	for _, c := range clips {
		url := strings.TrimSpace(c.AudioURL)
		if url == "" {
			url = strings.TrimSpace(c.URL)
		}
		if url == "" {
			// 上游只给了内联音频：还原成 data URI，别让这一首丢掉。
			url = clipDataURI(c)
		}
		if url == "" {
			continue
		}
		title := c.Title
		if title == "" {
			title = "Music"
		}
		if strings.TrimSpace(c.ImageURL) != "" {
			fmt.Fprintf(&b, "![%s 封面](%s)\n", title, c.ImageURL)
		}
		if variant := strings.TrimSpace(c.Variant); variant != "" {
			fmt.Fprintf(&b, "![%s（版本 %s）](%s)\n", title, strings.ToUpper(variant), url)
			continue
		}
		fmt.Fprintf(&b, "![%s](%s)\n", title, url)
	}
	for _, w := range warnings {
		b.WriteString("\n> " + w)
	}
	return strings.TrimSpace(b.String())
}

// ClipsFromMarkdown 从 Chat 文本里抽出音乐片段（兼容旧路径）。
//
// 各家上游在 Chat 路径里把音频编码成 Markdown 媒体（data URI 或直链），
// 统一规范下把它们还原成 MusicClip。
func ClipsFromMarkdown(text string) []MusicClip {
	var out []MusicClip
	rest := text
	for {
		start := strings.Index(rest, "![")
		if start < 0 {
			break
		}
		end := strings.Index(rest[start:], ")")
		if end < 0 {
			break
		}
		seg := rest[start : start+end+1]
		rest = rest[start+end+1:]
		target := mediaTarget(seg)
		if target == "" {
			continue
		}
		clip := MusicClip{Index: len(out), URL: target, MIMEType: "audio/mpeg"}
		if strings.HasPrefix(target, "data:") {
			clip.MIMEType = dataURIMime(target)
			clip.AudioURL = target
			clip.B64JSON = dataURIBase64(target)
		} else {
			clip.AudioURL = target
		}
		out = append(out, clip)
	}
	return out
}

// clipDataURI 把只有内联音频的片段还原成 data URI（没有则返回空）。
func clipDataURI(c MusicClip) string {
	b64 := strings.TrimSpace(c.B64JSON)
	if b64 == "" {
		return ""
	}
	mime := strings.TrimSpace(c.MIMEType)
	if mime == "" {
		mime = "audio/mpeg"
	}
	return "data:" + mime + ";base64," + b64
}

// dataURIBase64 取出 data URI 里的 Base64 负载（不是 data URI 则返回空）。
func dataURIBase64(uri string) string {
	rest := uri[len("data:"):]
	semi := strings.Index(rest, ";base64,")
	if semi < 0 {
		return ""
	}
	return strings.TrimSpace(rest[semi+len(";base64,"):])
}

// mediaTarget 从一段 Markdown 媒体里取出目标地址。
func mediaTarget(seg string) string {
	open := strings.Index(seg, "](")
	if open < 0 {
		return ""
	}
	target := strings.TrimSpace(seg[open+2 : len(seg)-1])
	return strings.TrimSuffix(strings.TrimSuffix(target, ")"), " ")
}

// dataURIMime 取出 data URI 的 MIME 类型。
func dataURIMime(uri string) string {
	rest := uri[len("data:"):]
	semi := strings.Index(rest, ";")
	if semi < 0 {
		return "application/octet-stream"
	}
	mime := strings.TrimSpace(rest[:semi])
	if mime == "" {
		return "application/octet-stream"
	}
	return mime
}
