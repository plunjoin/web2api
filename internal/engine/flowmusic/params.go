package flowmusic

import (
	"strings"

	"web2api/internal/engine"
)

// 统一音乐规范在 engine 包里（engine.MusicRequest / engine.ParseMusicRequest），
// 本文件只保留 Flow Music 上游协议特有的部分：Producer 工具调用的请求体。
//
// 参数解析、时长/BPM/种子校验只有一份实现，所以所有音乐入口
// （/v1/music/generations、/v1/audio/generations、Chat 里的音乐模型）
// 对同一份请求体的判断完全一致。

// MusicRequest 是统一规范下的音乐生成请求。
type MusicRequest = engine.MusicRequest

// ParseMusicRequest 解析并校验对外请求体。
// 参数问题返回 engine.InvalidRequest（网关映射为 400）。
func ParseMusicRequest(body []byte) (MusicRequest, error) {
	return engine.ParseMusicRequest(body)
}

// toolCallBody 组装 POST /__api/producer/tool-call 的请求体。
func toolCallBody(r MusicRequest, conversationID, toolCallID, selectedModel string) map[string]any {
	text := r.LyricsText()
	id := engine.LyricsID(text)
	lyricsMap := map[string]string{}
	if id != "" {
		lyricsMap[id] = text
	}
	title := r.Title
	if title == "" {
		title = engine.DefaultTitle()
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
				"sound_prompt": r.SoundPrompt(),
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

// songTitle 返回请求里的曲目标题（没有则用默认标题）。
func songTitle(r MusicRequest) string {
	if title := strings.TrimSpace(r.Title); title != "" {
		return title
	}
	return engine.DefaultTitle()
}
