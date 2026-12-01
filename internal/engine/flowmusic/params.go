package flowmusic

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"web2api/internal/engine"
)

const (
	// MinDurationSeconds / MaxDurationSeconds 网页端时长滑块的范围（1:00–3:00）。
	MinDurationSeconds = 60
	MaxDurationSeconds = 180
	// DefaultDurationSeconds 网页端默认时长 1:00。
	DefaultDurationSeconds = 60
	// maxSafeSeed 网页端把 seed 当 JSON 数字发送，超过 2^53-1 会在浏览器里丢精度。
	maxSafeSeed = int64(1)<<53 - 1

	instrumentalTag = "[Instrumental]"
	defaultTitle    = "Untitled"
)

// lyricsNamespace 是网页端 lyricsIdFromLyricsText 使用的 UUIDv5 命名空间
// （公开前端常量，不是凭据）：lyrics_id = uuidv5(歌词文本, 该命名空间)。
var lyricsNamespace = uuid.MustParse("b8f9e3a1-7c2d-4f5e-9a8b-1c3d5e7f9a2b")

// MusicRequest 是 web2api 对外的音乐生成参数（已校验、已归一）。
type MusicRequest struct {
	Model        string // 对外模型 ID（flowmusic-lyria-3.5 等）
	Prompt       string // 风格描述（sound_prompt，不含 BPM 后缀）
	Instrumental bool
	Lyrics       string
	// DurationSeconds 0 表示 Auto（不写 [End - m:ss]）。
	DurationSeconds int
	BPM             int
	Seed            *int64
	Title           string
	Ghostwriter     string // standard / pro
	ResponseFormat  string
	Warnings        []string
}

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

// ParseMusicRequest 解析并校验对外请求体。参数问题返回 engine.InvalidRequest（网关映射为 400）。
func ParseMusicRequest(body []byte) (MusicRequest, error) {
	var raw rawMusicRequest
	if err := json.Unmarshal(body, &raw); err != nil {
		return MusicRequest{}, engine.InvalidRequest("请求体必须是合法 JSON")
	}
	out := MusicRequest{Model: strings.TrimPrefix(strings.TrimSpace(raw.Model), "models/")}
	out.Prompt = firstNonEmpty(raw.Prompt, raw.Sound, raw.SoundPrompt, raw.Style, inputText(raw.Input), lastUserText(raw.Messages))
	if out.Prompt == "" {
		return MusicRequest{}, engine.InvalidRequest("缺少 prompt（风格描述，也可用 sound / input / messages）")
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
	dur, auto, err := parseDuration(durRaw)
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
		bpm, err := parseIntValue(raw.BPM)
		if err != nil || bpm < 1 || bpm > 999 {
			return MusicRequest{}, engine.InvalidRequest("bpm 必须是 1–999 的整数")
		}
		out.BPM = int(bpm)
	}
	if len(raw.Seed) > 0 && string(raw.Seed) != "null" {
		seed, err := parseIntValue(raw.Seed)
		if err != nil || seed < 0 || seed > maxSafeSeed {
			return MusicRequest{}, engine.InvalidRequest(fmt.Sprintf("seed 必须是 0–%d 的整数", maxSafeSeed))
		}
		out.Seed = &seed
	}
	out.Title = strings.TrimSpace(raw.Title)
	gw := strings.ToLower(firstNonEmpty(raw.Ghostwriter, raw.GhostwriterVer))
	switch gw {
	case "", "standard":
		out.Ghostwriter = "standard"
	case "pro":
		out.Ghostwriter = "pro"
	default:
		return MusicRequest{}, engine.InvalidRequest("ghostwriter 只能是 standard 或 pro")
	}
	out.ResponseFormat = responseFormat(raw.ResponseFormat)
	return out, nil
}

func firstRaw(vals ...json.RawMessage) json.RawMessage {
	for _, v := range vals {
		if s := strings.TrimSpace(string(v)); s != "" && s != "null" {
			return v
		}
	}
	return nil
}

// parseDuration 支持秒数（90、"90"）、"m:ss"（"1:30"）与 "auto"。返回 (秒, 是否 auto)。
func parseDuration(raw json.RawMessage) (int, bool, error) {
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
				return 0, false, engine.InvalidRequest("duration 格式应为秒数或 m:ss")
			}
			return mi*60 + si, false, nil
		}
		s = strings.TrimSuffix(s, "s")
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || f < 0 {
			return 0, false, engine.InvalidRequest("duration 必须是非负秒数、m:ss 或 auto")
		}
		return int(math.Round(f)), false, nil
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil || f < 0 {
		return 0, false, engine.InvalidRequest("duration 必须是非负秒数、m:ss 或 auto")
	}
	if f == 0 {
		// 显式 0 表示 Auto（网页端「自动时长」）。
		return 0, true, nil
	}
	return int(math.Round(f)), false, nil
}

func parseIntValue(raw json.RawMessage) (int64, error) {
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

func responseFormat(raw json.RawMessage) string {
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

// formatDuration 秒 → m:ss（网页端 [End - m:ss] 的写法）。
func formatDuration(sec int) string {
	return fmt.Sprintf("%d:%02d", sec/60, sec%60)
}

// lyricsText 按网页端 _constructCreateArgs 组装歌词文本：
// 纯音乐为 [Instrumental]，否则为用户歌词；设置了时长时在末尾追加 [End - m:ss]。
func (r MusicRequest) lyricsText() string {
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

// lyricsID 与网页端 lyricsIdFromLyricsText 一致：纯 [Instrumental] 或空文本为 ""，
// 其余为 uuidv5(text, lyricsNamespace)。
func lyricsID(text string) string {
	if text == instrumentalTag || strings.TrimSpace(text) == "" {
		return ""
	}
	return uuid.NewSHA1(lyricsNamespace, []byte(text)).String()
}

// soundPrompt BPM 没有独立字段，按网页端写法追加 ", N bpm"。
func (r MusicRequest) soundPrompt() string {
	p := strings.TrimSpace(r.Prompt)
	if r.BPM > 0 {
		if p != "" {
			return fmt.Sprintf("%s, %d bpm", p, r.BPM)
		}
		return fmt.Sprintf("%d bpm", r.BPM)
	}
	return p
}

// toolCallBody 组装 POST /__api/producer/tool-call 的请求体。
func (r MusicRequest) toolCallBody(conversationID, toolCallID, selectedModel string) map[string]any {
	text := r.lyricsText()
	id := lyricsID(text)
	lyricsMap := map[string]string{}
	if id != "" {
		lyricsMap[id] = text
	}
	title := r.Title
	if title == "" {
		title = defaultTitle
	}
	var seed any
	if r.Seed != nil {
		seed = *r.Seed
	}
	var conv any
	if conversationID != "" {
		conv = conversationID
	}
	return map[string]any{
		"conversation_id": conv,
		"part": map[string]any{
			"tool_name":    "audio__create_song",
			"part_kind":    "tool-call",
			"tool_call_id": toolCallID,
			"args": map[string]any{
				"sound_prompt": r.soundPrompt(),
				"lyrics_id":    id,
				"title":        title,
				"seed":         seed,
				"image_id":     nil,
			},
		},
		"client_context": map[string]any{
			"current_song_id":     nil,
			"song_queue":          []any{},
			"selected_model":      selectedModel,
			"lyrics_id_map":       lyricsMap,
			"ghostwriter_version": r.Ghostwriter,
			"onboarding_variant":  nil,
			"client_platform":     "web",
			"clarifying_questions": map[string]any{
				"supports_question_options":       true,
				"supports_multi_question_options": true,
			},
		},
	}
}
