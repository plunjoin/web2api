package model

import (
	"regexp"
	"strings"
)

// 模型用途。前端按这个字段筛选，不再靠模型 ID 猜测。
const (
	KindChat      = "chat"
	KindImage     = "image"
	KindVideo     = "video"
	KindMusic     = "music"
	KindSpeech    = "speech"
	KindEmbedding = "embedding"
	// KindOther 不走 chat/completions 的特殊模型：只支持 Interactions API 的
	// 智能体（deep-research-*、antigravity-preview-*）和 aqa 这类专用接口模型。
	KindOther = "other"
)

// ClassifyKind 根据上游能力标记和模型名判断用途。
// 能力标记优先：AI Studio 目录里的 video_route、image_route 等。
// 没有标记时再看模型 ID 和显示名里的关键词。
func ClassifyKind(id, display string, capabilities map[string]bool) string {
	switch {
	case capabilities["video_route"]:
		return KindVideo
	case capabilities["image_route"]:
		return KindImage
	case capabilities["music_route"]:
		return KindMusic
	case capabilities["speech_route"] || capabilities["transcription_output"] || capabilities["live_route"]:
		return KindSpeech
	}
	return kindFromName(id + " " + display)
}

// ClassifyKindWith 与 ClassifyKind 相同，但接受一个显式声明的用途。
//
// 优先级：上游能力标记 > 显式声明 > 关键词推断。
//
// 能力标记（AI Studio 目录里的 video_route 等）是上游自己给的路由信息，
// 最准；显式声明是管理员或第三方供应商目录写明的用途，胜过关键词推断——
// 关键词只是兜底猜法，第三方供应商的模型名不一定带 veo/video/omni 这类字样
// （sora、kling 之类），猜不中就会被当成对话模型，误打到 /v1/chat/completions。
func ClassifyKindWith(id, display string, capabilities map[string]bool, declared string) string {
	switch {
	case capabilities["video_route"]:
		return KindVideo
	case capabilities["image_route"]:
		return KindImage
	case capabilities["music_route"]:
		return KindMusic
	case capabilities["speech_route"] || capabilities["transcription_output"] || capabilities["live_route"]:
		return KindSpeech
	}
	if kind := NormalizeKind(declared); kind != "" {
		return kind
	}
	return kindFromName(id + " " + display)
}

// NormalizeKind 把外部声明的用途归一成规范值；无法识别时返回空串。
// 空串表示「没有声明」，调用方据此回退到能力标记与关键词推断。
func NormalizeKind(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case KindChat:
		return KindChat
	case KindImage:
		return KindImage
	case KindVideo:
		return KindVideo
	case KindMusic:
		return KindMusic
	case KindSpeech:
		return KindSpeech
	case KindEmbedding:
		return KindEmbedding
	case KindOther:
		return KindOther
	default:
		return ""
	}
}

// MatchDeclaredKind 在声明表里查某个模型被显式声明的用途。
//
// 声明表是「模型名 → 用途」的映射，模型名支持两种写法：
//   - 精确名："sora-2" 只匹配这一个模型（大小写、models/ 前缀不敏感）。
//   - 前缀通配："veo-3.*" 匹配所有以 "veo-3." 开头的模型。
//
// 通配符只能是结尾的 *（"sora*" 能同时匹配 sora 与 sora-2）；
// 不用 * 的键只做精确匹配，避免 "gpt-4" 意外命中 "gpt-4o"。
//
// 多个声明同时命中时取最长（最具体）的那个；长度相同按字典序取稳定的那个，
// 否则 map 的随机遍历顺序会让同一个模型每次重启拿到不同的用途。
//
// 没命中返回空串：调用方据此回退到能力标记与关键词推断。
func MatchDeclaredKind(decls map[string]string, modelID string) string {
	if len(decls) == 0 {
		return ""
	}
	name := CanonicalModelID(modelID)
	if name == "" {
		return ""
	}
	bestKey := ""
	bestKind := ""
	for raw, rawKind := range decls {
		key := strings.ToLower(strings.TrimSpace(PublicModelID(raw)))
		if key == "" {
			continue
		}
		kind := NormalizeKind(rawKind)
		if kind == "" {
			continue
		}
		matched := false
		if strings.HasSuffix(key, "*") {
			matched = strings.HasPrefix(name, strings.TrimSuffix(key, "*"))
		} else {
			matched = name == key
		}
		if !matched {
			continue
		}
		if bestKey == "" || len(key) > len(bestKey) || (len(key) == len(bestKey) && key < bestKey) {
			bestKey, bestKind = key, kind
		}
	}
	return bestKind
}

// MediaKind 该用途是否需要专用生成端点（生图、视频、音乐、语音、向量）。
// 对话模型不是——它们走 /v1/chat/completions。
func MediaKind(kind string) bool {
	switch kind {
	case KindImage, KindVideo, KindMusic, KindSpeech, KindEmbedding:
		return true
	default:
		return false
	}
}

// ChatIncompatibleKind 该用途的模型无法通过 /v1/chat/completions 产出结果。
// 视频模型是异步长任务，必须走专用端点 /v1/videos。
// 音乐模型已支持双向打通（/v1/chat/completions 与 /v1/music/generations 均可调用）。
// 向量模型不在此列——历史上有调用方拿 chat 端点探活，保持原样不动。
func ChatIncompatibleKind(kind string) bool {
	switch kind {
	case KindVideo:
		return true
	}
	return false
}

// PreferKind 在同一模型来自多个引擎时保留更具体的用途。
func PreferKind(current, next string) string {
	if kindRank(next) > kindRank(current) {
		return next
	}
	return current
}

func kindRank(kind string) int {
	switch kind {
	case KindVideo:
		return 5
	case KindImage, KindMusic:
		return 4
	case KindSpeech:
		return 3
	case KindEmbedding, KindOther:
		return 2
	default:
		return 1
	}
}

// CanonicalModelID 把模型 ID 归一成路由与下架共用的键：去空白、去 models/ 前缀、小写。
// Google 的 OpenAI 兼容端点目录带 models/ 前缀，调用方通常只写裸名；两边不归一的话，
// 下架记的是带前缀的名字，请求写裸名就会绕过下架直接打到同名的第三方 Key。
func CanonicalModelID(id string) string {
	return strings.ToLower(PublicModelID(id))
}

// PublicModelID 去掉 Google OpenAI 兼容端点目录的 models/ 前缀（大小写不敏感），
// 保留其余大小写。用于对外展示与快照存储：下游 /v1/models 与模型快照都不该把
// models/ 前缀当成模型名的一部分。
func PublicModelID(id string) string {
	id = strings.TrimSpace(id)
	if len(id) >= len("models/") && strings.EqualFold(id[:len("models/")], "models/") {
		id = id[len("models/"):]
	}
	return strings.TrimSpace(id)
}

func kindFromName(name string) string {
	n := strings.ToLower(name)
	base := n[strings.LastIndex(n, "/")+1:] // 去掉 models/ 之类的前缀
	switch {
	case strings.Contains(n, "veo") || strings.Contains(n, "video") || strings.Contains(n, "omni"):
		return KindVideo
	case strings.Contains(n, "lyria") || strings.Contains(n, "music"):
		return KindMusic
	case strings.Contains(n, "imagen") || strings.Contains(n, "image") || strings.Contains(n, "nano-banana") || strings.Contains(n, "dall-e") || strings.Contains(n, "dalle"):
		return KindImage
	case strings.Contains(n, "tts") || strings.Contains(n, "speech") || strings.Contains(n, "audio"):
		return KindSpeech
	// Gemini Live / 实时转写 / 同传：只支持 WebSocket bidiGenerateContent，
	// chat/completions 会 400（gemini-3.8-live、gemini-3.1-flash-live-preview、
	// gemini-3.5-live-translate-preview、gemini-robotics-er-2-streaming-preview）。
	case liveSegment.MatchString(n) || strings.Contains(n, "transcribe") || strings.Contains(n, "-streaming-preview"):
		return KindSpeech
	case strings.Contains(n, "embedding") || strings.Contains(n, "embed"):
		return KindEmbedding
	// 只支持 Interactions API（"This model only supports Interactions API"）或
	// 专用接口（aqa 不支持 generateContent）的模型。
	case strings.HasPrefix(base, "deep-research-") || strings.HasPrefix(base, "antigravity-preview") || aqaName.MatchString(n):
		return KindOther
	default:
		return KindChat
	}
}

// liveSegment 匹配独立的 live 段（-live、-live-preview），不误伤 deliver 之类的词。
var liveSegment = regexp.MustCompile(`(^|[-_ /])live($|[-_ ])`)

// aqaName 匹配 Google 的 aqa（Attributed Question Answering）模型。
var aqaName = regexp.MustCompile(`(^|/)aqa($|[-_ ])`)
