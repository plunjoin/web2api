package flowmusic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"web2api/internal/engine"
)

// publicClipBase 成品音频的公开存储前缀（无签名、下载不需要 Authorization）。
// 仅在 /__api/clips 没给 audio_url 时用来兜底拼地址。
const publicClipBase = "https://storage.googleapis.com/producer-app-public/clips/"

// publicAssetBaseDefault 封面的公开存储前缀。实测封面不在 /clips/{clip_id}.jpg
// （会 404），而在 /assets/{operation_id}.jpg（JPEG）。
const publicAssetBaseDefault = "https://storage.googleapis.com/producer-app-public/assets/"

// defaultImageWait 音频和时长就绪后再等封面的默认时长。封面经常比音频晚出现
// （实测约 17 秒返回时还没有，数分钟内会出现）；等不到也不让整次生成失败。
const defaultImageWait = 90 * time.Second

// Clip 是对外返回的一首歌（data[] 的一项）。
// 统一规范下的音乐条目，各字段可缺省。
type Clip = engine.MusicClip

// Result 一次生成的结果。统一规范下的音乐结果。
type Result = engine.MusicResult

// Generate 生成一首歌（上游 A/B 两个版本都返回）。
func (e *Engine) Generate(ctx context.Context, req MusicRequest) (*Result, error) {
	selected, ok := e.selectedModel(req.Model)
	if !ok {
		return nil, engine.NewModelNotFound(req.Model, "flowmusic 目录里没有该模型")
	}
	if !e.Ready() {
		return nil, engine.UnavailableError(e)
	}
	ctx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()

	var lastErr error
	for _, acc := range e.candidates(ctx) {
		res, started, err := e.generateWith(ctx, acc, req, selected)
		if err == nil {
			engine.NoteServedAccount(ctx, acc.id)
			go e.refreshCredits(context.Background(), acc)
			res.Engine = e.name
			return res, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, &Error{Kind: kindTimeout, Message: fmt.Sprintf("生成超过 %s 仍未完成", e.timeout)}
			}
			return nil, ctx.Err()
		}
		switch {
		case isKind(err, kindAuth):
			e.markCooldown(acc, "凭据失效", 10*time.Minute)
		case isKind(err, kindRateLimit):
			e.markCooldown(acc, "上游限流", 5*time.Minute)
		case isKind(err, kindQuota):
			e.markCooldown(acc, "积分不足", 30*time.Minute)
		case isKind(err, kindCloudflare):
			e.markCooldown(acc, "Cloudflare 拦截", 2*time.Minute)
		}
		// 任务已在上游创建（可能已扣积分）时不换号重试，避免一次请求生成多份。
		if started {
			return nil, err
		}
		if engine.IsModelNotFound(err) || errors.Is(err, engine.ErrInvalidRequest) {
			return nil, err
		}
	}
	if lastErr == nil {
		return nil, engine.UnavailableError(e)
	}
	return nil, lastErr
}

// GenerateMusic 实现 engine.MusicEngine：统一规范下的音乐生成入口。
func (e *Engine) GenerateMusic(ctx context.Context, req engine.MusicRequest) (*engine.MusicResult, error) {
	return e.Generate(ctx, req)
}

// generateWith 用指定账号跑完整流程。started=true 表示上游已经接单（拿到过 job_id）。
func (e *Engine) generateWith(ctx context.Context, acc *account, req MusicRequest, selected string) (*Result, bool, error) {
	e.maybeRefreshCatalog(ctx, acc)
	res := &Result{
		ActualModel: selected,
		Meta: engine.MusicMeta{
			SelectedModel:   selected,
			SoundPrompt:     req.SoundPrompt(),
			LyricsText:      req.LyricsText(),
			Instrumental:    req.Instrumental,
			DurationSeconds: req.DurationSeconds,
			AutoDuration:    req.DurationSeconds <= 0,
			BPM:             req.BPM,
			Seed:            req.Seed,
			Ghostwriter:     req.Ghostwriter,
		},
	}
	res.Warnings = append(res.Warnings, req.Warnings...)

	convID, err := e.conversation(ctx, acc)
	if err != nil {
		return nil, false, err
	}
	started := false
	var sr *songResult
	for attempt := 0; attempt < 2; attempt++ {
		body := toolCallBody(req, convID, uuid.NewString(), selected)
		var created struct {
			JobID          string `json:"job_id"`
			ConversationID string `json:"conversation_id"`
		}
		if err := e.getJSON(ctx, acc, http.MethodPost, "/__api/producer/tool-call", body, &created); err != nil {
			return nil, started, err
		}
		if created.JobID == "" {
			return nil, started, &Error{Kind: kindUpstream, Message: "tool-call 响应缺少 job_id"}
		}
		started = true
		sr, err = e.streamJob(ctx, acc, created.JobID)
		if err == nil {
			break
		}
		// 上游偶发 tool_call_failure（实测单项参数都能成功、组合偶尔失败）：
		// 换新的 tool_call_id 自动重试一次。
		if isKind(err, kindToolCallFailure) && attempt == 0 {
			res.Warnings = append(res.Warnings, "上游首次返回 tool_call_failure，已自动重试一次")
			continue
		}
		return nil, started, err
	}
	res.Meta.ABTestID = sr.ABTestID

	versions := sr.versions()
	slog.Info("flowmusic 生成进度",
		"selected", selected,
		"has_operation_id", sr.OperationID != "",
		"has_clip_id", sr.ClipID != "",
		"has_operation_id_b", sr.OperationIDB != "",
		"has_clip_id_b", sr.ClipIDB != "",
		"has_a_b_test_id", sr.ABTestID != "",
		"versions", len(versions),
		"status", sr.Status)
	if len(versions) == 0 {
		return nil, started, &Error{Kind: kindUpstream, Message: "生成结果里没有 operation_id / clip_id"}
	}
	clips, warnings, err := e.collectClips(ctx, acc, sr, versions)
	res.Warnings = append(res.Warnings, warnings...)
	if err != nil {
		return nil, started, err
	}
	res.Clips = clips
	return res, started, nil
}

// conversation 取本次生成用的 Producer 会话：凭据里固定了 conversation_id 就复用，
// 否则 POST /__api/conversation/create 新建一个（与网页端「新会话」相同）。
// 新建接口不存在（404/405）时退回 conversation_id=null，网页端的部分工具调用也这样发。
func (e *Engine) conversation(ctx context.Context, acc *account) (string, error) {
	acc.mu.Lock()
	fixed := strings.TrimSpace(acc.creds.ConversationID)
	acc.mu.Unlock()
	if fixed != "" {
		slog.Info("flowmusic 会话", "source", "fixed")
		return fixed, nil
	}
	var out struct {
		ConversationID string `json:"conversation_id"`
		ID             string `json:"id"`
	}
	err := e.getJSON(ctx, acc, http.MethodPost, "/__api/conversation/create", map[string]any{}, &out)
	if err != nil {
		var fe *Error
		if errors.As(err, &fe) && (fe.Status == http.StatusNotFound || fe.Status == http.StatusMethodNotAllowed) {
			slog.Info("flowmusic 会话", "source", "null-fallback", "http_status", fe.Status)
			return "", nil
		}
		return "", err
	}
	id := firstNonEmpty(out.ConversationID, out.ID)
	if id == "" {
		slog.Info("flowmusic 会话", "source", "created-empty")
		return "", nil
	}
	slog.Info("flowmusic 会话", "source", "created")
	return id, nil
}

// getJSON 发请求并把 2xx 响应体解码到 out（out 为 nil 时丢弃）。
func (e *Engine) getJSON(ctx context.Context, acc *account, method, path string, body, out any) error {
	resp, err := e.do(ctx, acc, method, path, body, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if out == nil || len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return &Error{Status: resp.StatusCode, Kind: kindUpstream, Message: fmt.Sprintf("%s %s 响应不是预期 JSON: %s", method, path, snippet(string(raw)))}
	}
	return nil
}

// streamJob 读 /__api/messages/{job}/stream 直到 final / error。
// 连接中途断开时按最后的事件 id 续读（last_id），最多 3 次。
func (e *Engine) streamJob(ctx context.Context, acc *account, jobID string) (*songResult, error) {
	lastID := "0"
	var result *songResult
	for reconnect := 0; reconnect <= 3; reconnect++ {
		path := "/__api/messages/" + url.PathEscape(jobID) + "/stream?last_id=" + url.QueryEscape(lastID)
		resp, err := e.do(ctx, acc, http.MethodGet, path, nil, "text/event-stream")
		if err != nil {
			return nil, err
		}
		var streamErr *Error
		final := false
		_ = readSSE(resp.Body, func(ev sseEvent) bool {
			if ev.ID != "" {
				lastID = ev.ID
			}
			switch ev.Event {
			case "message":
				if sr := findSongResult(ev.Data); sr != nil {
					result = sr
				}
			case "error":
				var se sseError
				_ = json.Unmarshal([]byte(ev.Data), &se)
				streamErr = sseToError(se, ev.Data)
				return false
			case "final":
				final = true
				return false
			}
			return true
		})
		resp.Body.Close()
		if streamErr != nil {
			return nil, streamErr
		}
		// 必须等到 final 再结束：A 版的 tool-return 可能先到，B 版在随后的
		// message 事件里才带 operation_id_b。流中途断开时带 last_id 续读。
		if final {
			break
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	if result == nil {
		return nil, &Error{Kind: kindUpstream, Message: "进度流结束但没有返回 operation_id"}
	}
	if st := strings.ToLower(result.Status); st != "" && st != "success" && st != "complete" && st != "completed" {
		return nil, &Error{Kind: kindUpstream, Message: "生成失败: " + firstNonEmpty(result.Message, result.Status)}
	}
	return result, nil
}

func sseToError(se sseError, raw string) *Error {
	msg := firstNonEmpty(se.Message, se.RawError, snippet(raw))
	switch strings.ToLower(se.Type) {
	case "tool_call_failure":
		return &Error{Kind: kindToolCallFailure, Message: msg}
	case "moderation":
		return &Error{Kind: kindModeration, Message: "内容被审核拦截: " + msg}
	case "permission":
		return &Error{Kind: kindAuth, Message: "没有权限: " + msg}
	}
	return &Error{Kind: kindUpstream, Message: firstNonEmpty(se.Type, "error") + ": " + msg}
}

// collectClips 把每个版本等到完成，再一次性取成品。
func (e *Engine) collectClips(ctx context.Context, acc *account, sr *songResult, versions []version) ([]Clip, []string, error) {
	var warnings []string
	type outcome struct {
		clipID string
		err    error
	}
	outcomes := make([]outcome, len(versions))
	var wg sync.WaitGroup
	for i, v := range versions {
		if v.OperationID == "" {
			outcomes[i] = outcome{clipID: v.ClipID}
			continue
		}
		wg.Add(1)
		go func(i int, v version) {
			defer wg.Done()
			clipID, err := e.pollStatus(ctx, acc, v.OperationID)
			if clipID == "" {
				clipID = v.ClipID
			}
			outcomes[i] = outcome{clipID: clipID, err: err}
		}(i, v)
	}
	wg.Wait()

	var ok []version
	var firstErr error
	for i, v := range versions {
		if outcomes[i].err != nil || outcomes[i].clipID == "" {
			err := outcomes[i].err
			if err == nil {
				err = errors.New("完成状态里没有 clip_id")
			}
			if firstErr == nil {
				firstErr = err
			}
			warnings = append(warnings, fmt.Sprintf("版本 %s 生成失败: %v", strings.ToUpper(v.Variant), err))
			continue
		}
		v.ClipID = outcomes[i].clipID
		ok = append(ok, v)
	}
	if len(ok) == 0 {
		return nil, warnings, firstErr
	}
	// 上游通常给出 A/B 两个版本；只拿到一个时按 a_b_test_id / operation 反查同批次的另一首。
	if len(versions) == 1 {
		if extra := e.lookupSibling(ctx, acc, sr, ok[0]); extra != nil {
			ok = append(ok, *extra)
		} else {
			warnings = append(warnings, "上游本次只返回了一个版本（没有 clip_id_b），仅返回 1 首")
		}
	}

	ids := make([]string, 0, len(ok))
	for _, v := range ok {
		ids = append(ids, v.ClipID)
	}
	details, err := e.fetchClips(ctx, acc, ids)
	if err != nil {
		return nil, warnings, err
	}
	clips := make([]Clip, 0, len(ok))
	for i, v := range ok {
		c := buildClip(details[v.ClipID], v)
		c.Index = i
		if c.AudioURL == "" {
			c.AudioURL = publicClipBase + url.PathEscape(v.ClipID) + ".m4a"
			c.URL = c.AudioURL
			if c.WavURL == "" {
				c.WavURL = publicClipBase + url.PathEscape(v.ClipID) + ".wav"
			}
			warnings = append(warnings, fmt.Sprintf("版本 %s 的 /__api/clips 没有 audio_url，已按公开存储规则拼接地址", strings.ToUpper(v.Variant)))
		}
		if c.ImageURL == "" {
			if cover := e.lookupPublicCover(ctx, acc, c.OperationID); cover != "" {
				c.ImageURL = cover
			} else {
				warnings = append(warnings, fmt.Sprintf("版本 %s 的封面尚未生成，已先返回音频", strings.ToUpper(v.Variant)))
			}
		}
		clips = append(clips, c)
	}
	return clips, warnings, nil
}

// pollStatus 轮询 /__api/audio-create-song-status/{op} 直到 complete / error / flagged。
// 完成前接口可能返回 404（网页端同样把 404 当「还没有」继续轮询）。
func (e *Engine) pollStatus(ctx context.Context, acc *account, opID string) (string, error) {
	path := "/__api/audio-create-song-status/" + url.PathEscape(opID)
	for {
		var st struct {
			Status       string `json:"status"`
			ClipID       string `json:"clip_id"`
			ErrorType    string `json:"error_type"`
			ErrorMessage string `json:"error_message"`
		}
		err := e.getJSON(ctx, acc, http.MethodGet, path, nil, &st)
		var fe *Error
		switch {
		case err == nil:
			status := strings.ToLower(strings.TrimSpace(st.Status))
			slog.Debug("flowmusic 状态轮询", "status", status, "has_clip", st.ClipID != "", "error_type", st.ErrorType)
			switch {
			case status == "complete" || status == "completed" || status == "success":
				return st.ClipID, nil
			case status == "flagged":
				return "", &Error{Kind: kindModeration, Message: "内容被审核拦截: " + firstNonEmpty(st.ErrorMessage, st.ErrorType, "flagged")}
			case status == "error" || status == "failed" || st.ErrorType != "":
				return "", &Error{Kind: kindUpstream, Message: "生成失败: " + firstNonEmpty(st.ErrorMessage, st.ErrorType, status)}
			}
		case errors.As(err, &fe) && fe.Status == http.StatusNotFound:
			// 还没建出来，继续等。
		default:
			return "", err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(e.pollInterval):
		}
	}
}

// clipJSON /__api/clips 返回的单首歌（只取用到的字段，其余字段形态宽松解析）。
type clipJSON struct {
	ID              string          `json:"id"`
	OpID            string          `json:"op_id"`
	Title           string          `json:"title"`
	Duration        json.RawMessage `json:"duration"`
	DurationSeconds json.RawMessage `json:"duration_seconds"`
	Lyrics          json.RawMessage `json:"lyrics"`
	HasVocals       *bool           `json:"has_vocals"`
	AudioURL        string          `json:"audio_url"`
	WavURL          string          `json:"wav_url"`
	ImageURL        string          `json:"image_url"`
	VideoURL        string          `json:"video_url"`
	CreatedAt       string          `json:"created_at"`
	Operation       struct {
		ABTestID string `json:"a_b_test_id"`
	} `json:"operation"`
}

func buildClip(c clipJSON, v version) Clip {
	lyrics := lyricsValue(c.Lyrics)
	out := Clip{
		Variant:     v.Variant,
		ClipID:      firstNonEmpty(c.ID, v.ClipID),
		OperationID: firstNonEmpty(v.OperationID, c.OpID),
		Title:       c.Title,
		AudioURL:    c.AudioURL,
		URL:         c.AudioURL,
		MIMEType:    "audio/mp4",
		WavURL:      c.WavURL,
		ImageURL:    strings.TrimSpace(c.ImageURL),
		VideoURL:    strings.TrimSpace(c.VideoURL),
		Duration:    clipDuration(c),
		Lyrics:      lyrics,
		Text:        lyrics,
		HasVocals:   c.HasVocals,
		CreatedAt:   c.CreatedAt,
	}
	return out
}

func clipDuration(c clipJSON) float64 {
	if v := durationValue(c.Duration); v > 0 {
		return v
	}
	return durationValue(c.DurationSeconds)
}

// durationValue 兼容 {"status":..,"value":62.1}、裸数字、"m:ss" / "62.1" 字符串。
func durationValue(raw json.RawMessage) float64 {
	if len(raw) == 0 || string(raw) == "null" {
		return 0
	}
	var f float64
	if json.Unmarshal(raw, &f) == nil {
		return f
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return parseDurationString(s)
	}
	var obj struct {
		Value   any     `json:"value"`
		Status  string  `json:"status"`
		Seconds float64 `json:"seconds"`
	}
	if json.Unmarshal(raw, &obj) != nil {
		return 0
	}
	if obj.Seconds > 0 {
		return obj.Seconds
	}
	return anyDuration(obj.Value)
}

func anyDuration(v any) float64 {
	switch t := v.(type) {
	case float64:
		return t
	case string:
		return parseDurationString(t)
	case map[string]any:
		for _, k := range []string{"seconds", "value", "duration"} {
			if x, ok := t[k]; ok {
				if f := anyDuration(x); f > 0 {
					return f
				}
			}
		}
	}
	return 0
}

func parseDurationString(s string) float64 {
	s = strings.TrimSpace(s)
	if s == "" || s == "auto" {
		return 0
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return f
	}
	// m:ss 或 h:mm:ss
	parts := strings.Split(s, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0
	}
	var total float64
	for _, p := range parts {
		n, err := strconv.ParseFloat(p, 64)
		if err != nil || n < 0 {
			return 0
		}
		total = total*60 + n
	}
	return total
}

// lyricsValue 兼容 {"status":..,"value":{"id":..,"text":..}}、{"value":"..."} 与裸字符串。
func lyricsValue(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var obj struct {
		Value any    `json:"value"`
		Text  string `json:"text"`
	}
	if json.Unmarshal(raw, &obj) != nil {
		return ""
	}
	switch v := obj.Value.(type) {
	case string:
		return v
	case map[string]any:
		t, _ := v["text"].(string)
		return t
	}
	return obj.Text
}

// fetchClips POST /__api/clips {"clip_ids":[...]}。
// 先等到 audio_url 和 duration 就绪，再在 imageWait 内继续轮询封面 image_url。
// 封面超时不视为失败：调用方应保留音频并告警（必要时再走公开存储兜底）。
func (e *Engine) fetchClips(ctx context.Context, acc *account, ids []string) (map[string]clipJSON, error) {
	var out map[string]clipJSON
	var audioReady time.Time
	wait := e.imageWait
	if wait <= 0 {
		wait = defaultImageWait
	}
	for {
		var raw struct {
			Clips json.RawMessage `json:"clips"`
		}
		if err := e.getJSON(ctx, acc, http.MethodPost, "/__api/clips", map[string]any{"clip_ids": ids}, &raw); err != nil {
			// 音频已经到手时，后续轮询失败不丢已有结果。
			if !audioReady.IsZero() && out != nil {
				slog.Info("flowmusic 等封面时 /clips 失败，先返回已有音频")
				return out, nil
			}
			return nil, err
		}
		out = decodeClips(raw.Clips)
		audioMissing, imageMissing := false, false
		for _, id := range ids {
			c := out[id]
			if c.AudioURL == "" || clipDuration(c) == 0 {
				audioMissing = true
			}
			if strings.TrimSpace(c.ImageURL) == "" {
				imageMissing = true
			}
		}
		if !audioMissing && audioReady.IsZero() {
			audioReady = time.Now()
			slog.Info("flowmusic 音频已就绪", "clips", len(ids), "has_image", !imageMissing)
		}
		if !audioMissing && !imageMissing {
			return out, nil
		}
		if !audioMissing && time.Since(audioReady) >= wait {
			slog.Info("flowmusic 等待封面超时", "wait", wait.String(), "has_image", !imageMissing)
			return out, nil
		}
		select {
		case <-ctx.Done():
			return out, nil
		case <-time.After(e.pollInterval):
		}
	}
}

// lookupPublicCover 在 /__api/clips 一直没给 image_url 时，按实测规则探测
// 公开地址 assets/{operation_id}.jpg（HEAD，不需要鉴权）。
func (e *Engine) lookupPublicCover(ctx context.Context, acc *account, opID string) string {
	opID = strings.TrimSpace(opID)
	if opID == "" {
		return ""
	}
	base := e.publicAssetBase
	if base == "" {
		base = publicAssetBaseDefault
	}
	u := strings.TrimRight(base, "/") + "/" + url.PathEscape(opID) + ".jpg"
	client, err := e.httpClient(acc.proxy(e.proxy))
	if err != nil {
		return ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, u, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ""
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" && !strings.HasPrefix(ct, "image/") && !strings.Contains(ct, "octet-stream") {
		return ""
	}
	return u
}

// decodeClips 兼容 {"<id>": {...}} 与 [{...}] 两种形态。
func decodeClips(raw json.RawMessage) map[string]clipJSON {
	out := map[string]clipJSON{}
	if len(raw) == 0 {
		return out
	}
	var byID map[string]clipJSON
	if json.Unmarshal(raw, &byID) == nil {
		for k, v := range byID {
			if v.ID == "" {
				v.ID = k
			}
			out[k] = v
		}
		return out
	}
	var list []clipJSON
	if json.Unmarshal(raw, &list) == nil {
		for _, v := range list {
			if v.ID != "" {
				out[v.ID] = v
			}
		}
	}
	return out
}

// lookupSibling 只拿到一个版本时的兜底：在最近的 clips 列表里找同一 a_b_test_id
// 或同一 operation 的另一首。接口参数未经真实联调，失败时静默返回 nil。
func (e *Engine) lookupSibling(ctx context.Context, acc *account, sr *songResult, have version) *version {
	var raw struct {
		Clips json.RawMessage `json:"clips"`
		Data  json.RawMessage `json:"data"`
	}
	if err := e.getJSON(ctx, acc, http.MethodGet, "/__api/clips/auth-user?limit=20&filter=generations", nil, &raw); err != nil {
		return nil
	}
	list := decodeClips(raw.Clips)
	if len(list) == 0 {
		list = decodeClips(raw.Data)
	}
	for id, c := range list {
		if id == have.ClipID {
			continue
		}
		sameAB := sr.ABTestID != "" && c.Operation.ABTestID == sr.ABTestID
		sameOp := have.OperationID != "" && c.OpID == have.OperationID
		if sameAB || sameOp {
			return &version{Variant: "b", OperationID: c.OpID, ClipID: id}
		}
	}
	return nil
}

// ---- /v1/music/generations ----

// ServeMusicGeneration 实现 engine.MusicGenerationEngine。
//
// 统一规范下所有音乐入口都返回同一个响应结构，网关拿到的是
// engine.MusicResult，由网关统一渲染成 JSON；这个方法保留给
// 「引擎自己写完整响应」的老路径（目前只有 Flow Music 在用）。
// 参数错误、上游错误都以 error 返回（此时未写出任何内容），由网关统一写错误响应。
func (e *Engine) ServeMusicGeneration(ctx context.Context, path string, body []byte, w engine.PassthroughWriter) error {
	req, err := ParseMusicRequest(body)
	if err != nil {
		return err
	}
	res, err := e.Generate(ctx, req)
	if err != nil {
		return err
	}
	if engine.WantsBinaryAudio(req.ResponseFormat) {
		return e.writeBinary(ctx, res, req.ResponseFormat, w)
	}
	payload, err := json.Marshal(e.MusicResponse(req, res))
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, err = w.Write(payload)
	return err
}

// MusicResponse 按统一规范渲染音乐响应。
func (e *Engine) MusicResponse(req MusicRequest, res *Result) engine.MusicResponse {
	meta := res.Meta
	meta.DurationSeconds = req.DurationSeconds
	meta.AutoDuration = req.DurationSeconds <= 0
	meta.BPM = req.BPM
	meta.Seed = req.Seed
	meta.Ghostwriter = req.Ghostwriter
	meta.Instrumental = req.Instrumental
	if meta.SelectedModel == "" {
		meta.SelectedModel = res.ActualModel
	}
	if meta.SoundPrompt == "" {
		meta.SoundPrompt = req.SoundPrompt()
	}
	if meta.LyricsText == "" {
		meta.LyricsText = req.LyricsText()
	}
	out := engine.MusicResponse{
		Created:  time.Now().Unix(),
		Model:    req.Model,
		Data:     engine.NormalizeMusicClips(res.Clips),
		Warnings: res.Warnings,
		Music:    meta,
	}
	if res.Usage != nil {
		out.Usage = res.Usage.Normalize()
	}
	return out
}

// FetchMusicAudio 实现 engine.MusicBinaryFetcher：把成品音频下载成字节。
func (e *Engine) FetchMusicAudio(ctx context.Context, req MusicRequest, res *Result, index int) (engine.MusicAudio, error) {
	if len(res.Clips) == 0 {
		return engine.MusicAudio{}, &Error{Kind: kindUpstream, Message: "没有可下载的音频"}
	}
	if index < 0 || index >= len(res.Clips) {
		index = 0
	}
	c := res.Clips[index]
	target, mime := c.AudioURL, "audio/mp4"
	if c.AudioURL == "" {
		target = c.URL
	}
	if strings.Contains(strings.ToLower(req.ResponseFormat), "wav") && c.WavURL != "" {
		target, mime = c.WavURL, "audio/wav"
	}
	if target == "" {
		return engine.MusicAudio{}, &Error{Kind: kindUpstream, Message: "没有可下载的音频"}
	}
	client, err := e.httpClient(e.proxy)
	if err != nil {
		return engine.MusicAudio{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return engine.MusicAudio{}, err
	}
	httpReq.Header.Set("User-Agent", userAgent)
	resp, err := client.Do(httpReq)
	if err != nil {
		return engine.MusicAudio{}, &Error{Kind: kindUpstream, Message: "下载音频失败: " + err.Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return engine.MusicAudio{}, &Error{Status: resp.StatusCode, Kind: kindUpstream, Message: "下载音频失败"}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return engine.MusicAudio{}, &Error{Kind: kindUpstream, Message: "下载音频失败: " + err.Error()}
	}
	return engine.MusicAudio{
		Data:      data,
		MIME:      mime,
		Name:      "music." + audioExtension(mime),
		ClipCount: len(res.Clips),
	}, nil
}

// audioExtension 按 MIME 类型给出文件扩展名。
func audioExtension(mime string) string {
	switch strings.ToLower(strings.TrimSpace(mime)) {
	case "audio/wav", "audio/x-wav":
		return "wav"
	case "audio/mpeg", "audio/mp3":
		return "mp3"
	default:
		return "m4a"
	}
}

// writeBinary 直接返回第一首的音频（wav → wav_url，其余 → m4a）。上游不提供 mp3。
func (e *Engine) writeBinary(ctx context.Context, res *Result, format string, w engine.PassthroughWriter) error {
	audio, err := e.FetchMusicAudio(ctx, MusicRequest{ResponseFormat: format}, res, 0)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", audio.MIME)
	w.Header().Set("X-Web2api-Music-Clip-Count", fmt.Sprintf("%d", audio.ClipCount))
	w.WriteHeader(http.StatusOK)
	_, err = w.Write(audio.Data)
	return err
}
