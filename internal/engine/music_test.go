package engine

import (
	"errors"
	"testing"
)

func mustParseMusic(t *testing.T, body string) MusicRequest {
	t.Helper()
	r, err := ParseMusicRequest([]byte(body))
	if err != nil {
		t.Fatalf("ParseMusicRequest(%s): %v", body, err)
	}
	return r
}

func TestMusicBPMAppendedToSoundPrompt(t *testing.T) {
	r := mustParseMusic(t, `{"model":"flowmusic-lyria-3.5","prompt":"short lofi piano loop","bpm":90}`)
	if got := r.SoundPrompt(); got != "short lofi piano loop, 90 bpm" {
		t.Fatalf("SoundPrompt = %q", got)
	}
	r = mustParseMusic(t, `{"model":"m","prompt":"x","bpm":"120"}`)
	if r.BPM != 120 {
		t.Fatalf("字符串 bpm 未解析: %d", r.BPM)
	}
	for _, bad := range []string{`0`, `1000`, `"fast"`, `1.5`} {
		if _, err := ParseMusicRequest([]byte(`{"model":"m","prompt":"x","bpm":` + bad + `}`)); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("bpm=%s 应返回 InvalidRequest, got %v", bad, err)
		}
	}
}

func TestMusicSeedEncoding(t *testing.T) {
	r := mustParseMusic(t, `{"model":"m","prompt":"x","seed":12345}`)
	if r.Seed == nil || *r.Seed != 12345 {
		t.Fatalf("seed 未解析: %+v", r.Seed)
	}
	r = mustParseMusic(t, `{"model":"m","prompt":"x"}`)
	if r.Seed != nil {
		t.Fatalf("未给 seed 应为 nil: %v", *r.Seed)
	}
	if r := mustParseMusic(t, `{"model":"m","prompt":"x","seed":9007199254740991}`); *r.Seed != maxSafeSeed {
		t.Fatalf("2^53-1 应允许")
	}
	for _, bad := range []string{`9007199254740992`, `-1`, `1.5`, `"abc"`} {
		if _, err := ParseMusicRequest([]byte(`{"model":"m","prompt":"x","seed":` + bad + `}`)); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("seed=%s 应拒绝, got %v", bad, err)
		}
	}
}

func TestMusicDurationClampAndLyricsText(t *testing.T) {
	cases := []struct {
		body     string
		seconds  int
		text     string
		warnings int
	}{
		{`{"model":"m","prompt":"x"}`, 60, "[Instrumental]\n[End - 1:00]", 0},
		{`{"model":"m","prompt":"x","duration":90}`, 90, "[Instrumental]\n[End - 1:30]", 0},
		{`{"model":"m","prompt":"x","seconds":"1:30"}`, 90, "[Instrumental]\n[End - 1:30]", 0},
		{`{"model":"m","prompt":"x","duration":30}`, 60, "[Instrumental]\n[End - 1:00]", 1},
		{`{"model":"m","prompt":"x","duration":240}`, 180, "[Instrumental]\n[End - 3:00]", 1},
		{`{"model":"m","prompt":"x","duration":"auto"}`, 0, "[Instrumental]", 0},
		{`{"model":"m","prompt":"x","duration":0}`, 0, "[Instrumental]", 0},
		{`{"model":"m","prompt":"x","lyrics":"la la la","duration":75}`, 75, "la la la\n[End - 1:15]", 0},
		{`{"model":"m","prompt":"x","instrumental":false,"duration":"auto"}`, 0, "", 0},
		{`{"model":"m","prompt":"x","instrumental":true,"lyrics":"ignored"}`, 60, "[Instrumental]\n[End - 1:00]", 1},
	}
	for _, c := range cases {
		r := mustParseMusic(t, c.body)
		if r.DurationSeconds != c.seconds || r.LyricsText() != c.text || len(r.Warnings) != c.warnings {
			t.Fatalf("%s → seconds=%d text=%q warnings=%v", c.body, r.DurationSeconds, r.LyricsText(), r.Warnings)
		}
	}
	if _, err := ParseMusicRequest([]byte(`{"model":"m","prompt":"x","duration":"1:75"}`)); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("非法 m:ss 应拒绝")
	}
}

func TestMusicLyricsID(t *testing.T) {
	if got := LyricsID("[Instrumental]"); got != "" {
		t.Fatalf("纯音乐应无 lyrics_id: %q", got)
	}
	if got := LyricsID("  "); got != "" {
		t.Fatalf("空文本应无 lyrics_id: %q", got)
	}
	id := LyricsID("la la la")
	if id == "" {
		t.Fatalf("有歌词应算出 lyrics_id")
	}
	if again := LyricsID("la la la"); again != id {
		t.Fatalf("lyrics_id 不稳定: %q vs %q", id, again)
	}
}

func TestMusicParsePromptSourcesAndGhostwriter(t *testing.T) {
	if r := mustParseMusic(t, `{"model":"m","sound":"jazz"}`); r.Prompt != "jazz" {
		t.Fatalf("sound: %q", r.Prompt)
	}
	if r := mustParseMusic(t, `{"model":"m","messages":[{"role":"user","content":"ambient"}]}`); r.Prompt != "ambient" {
		t.Fatalf("messages: %q", r.Prompt)
	}
	if r := mustParseMusic(t, `{"model":"m","input":[{"type":"text","text":"rock"}]}`); r.Prompt != "rock" {
		t.Fatalf("input: %q", r.Prompt)
	}
	if _, err := ParseMusicRequest([]byte(`{"model":"m"}`)); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("缺 prompt 应拒绝")
	}
	if _, err := ParseMusicRequest([]byte(`{"model":"m","prompt":"x","ghostwriter":"ultra"}`)); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("非法 ghostwriter 应拒绝")
	}
	if r := mustParseMusic(t, `{"model":"m","prompt":"x"}`); r.Ghostwriter != "standard" || !r.Instrumental {
		t.Fatalf("默认值不对: %+v", r)
	}
}

func TestMusicResponseFormat(t *testing.T) {
	if got := MusicResponseFormat(nil); got != "" {
		t.Fatalf("空 response_format: %q", got)
	}
	if got := MusicResponseFormat([]byte(`"WAV"`)); got != "wav" {
		t.Fatalf("字符串 response_format: %q", got)
	}
	if got := MusicResponseFormat([]byte(`{"type":"Audio"}`)); got != "audio" {
		t.Fatalf("对象 response_format: %q", got)
	}
	for _, f := range []string{"wav", "m4a", "mp3", "audio", "binary", "audio/mp4"} {
		if !WantsBinaryAudio(f) {
			t.Fatalf("%s 应要求二进制响应", f)
		}
	}
	for _, f := range []string{"", "json", "text"} {
		if WantsBinaryAudio(f) {
			t.Fatalf("%s 不应要求二进制响应", f)
		}
	}
}

// TestNormalizeMusicClips 确认片段编号与版本标识按统一规范归一。
//
// 各家上游给的编号和版本标识五花八门（Flow Music 用小写 "a"/"b"
// 且不编号），统一规范要求 index 从 0 连续编号、variant 大写。
func TestNormalizeMusicClips(t *testing.T) {
	clips := NormalizeMusicClips([]MusicClip{
		{Variant: "a", URL: "https://example.com/a.m4a"},
		{Variant: "b", URL: "https://example.com/b.m4a"},
	})
	if len(clips) != 2 {
		t.Fatalf("clips = %+v", clips)
	}
	if clips[0].Index != 0 || clips[1].Index != 1 {
		t.Fatalf("index 未重新编号: %+v", clips)
	}
	if clips[0].Variant != "A" || clips[1].Variant != "B" {
		t.Fatalf("variant 未大写: %+v", clips)
	}
	// 上游自己给的 index 不作数。
	clips = NormalizeMusicClips([]MusicClip{{Index: 7}, {Index: 9}})
	if clips[0].Index != 0 || clips[1].Index != 1 {
		t.Fatalf("上游 index 未被覆盖: %+v", clips)
	}
}
