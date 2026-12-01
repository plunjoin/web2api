package flowmusic

import (
	"bufio"
	"encoding/json"
	"io"
	"strings"
)

// sseEvent 是一条 Server-Sent Event。
type sseEvent struct {
	Event string
	ID    string
	Data  string
}

// readSSE 逐条解析 text/event-stream，回调返回 false 时停止读取。
// 以 ':' 开头的注释行（上游约每 15 秒一次的 `: ping`）直接忽略。
func readSSE(r io.Reader, onEvent func(sseEvent) bool) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 8<<20)
	var cur sseEvent
	var data []string
	dispatch := func() bool {
		if cur.Event == "" && len(data) == 0 {
			return true
		}
		cur.Data = strings.Join(data, "\n")
		if cur.Event == "" {
			cur.Event = "message"
		}
		ok := onEvent(cur)
		cur = sseEvent{}
		data = data[:0]
		return ok
	}
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if line == "" {
			if !dispatch() {
				return nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			cur.Event = value
		case "data":
			data = append(data, value)
		case "id":
			cur.ID = value
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	dispatch()
	return nil
}

// songResult 是 audio__create_song 的 tool-return 内容里与成品相关的字段。
//
// 网页端（_app 包里的 nO / eK）从同一个 tool-return 读两个版本：
// clip_id + operation_id 是 A 版，clip_id_b + operation_id_b 是 B 版，
// 二者共用 a_b_test_id。完成前 clip_id 可能为空，需要按 operation 查状态。
type songResult struct {
	Status       string
	OperationID  string
	ClipID       string
	OperationIDB string
	ClipIDB      string
	ABTestID     string
	Message      string
	// Extra 是 clip_ids / clips 等未知形态里额外发现的 clip ID（容错）。
	Extra []string
}

// versions 返回 (operation_id, clip_id) 对，A 版在前。
func (s *songResult) versions() []version {
	var out []version
	if s.OperationID != "" || s.ClipID != "" {
		out = append(out, version{Variant: "a", OperationID: s.OperationID, ClipID: s.ClipID})
	}
	if s.OperationIDB != "" || s.ClipIDB != "" {
		out = append(out, version{Variant: "b", OperationID: s.OperationIDB, ClipID: s.ClipIDB})
	}
	seen := map[string]bool{}
	for _, v := range out {
		if v.ClipID != "" {
			seen[v.ClipID] = true
		}
	}
	for _, id := range s.Extra {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, version{Variant: string(rune('a' + len(out))), ClipID: id})
	}
	return out
}

type version struct {
	Variant     string
	OperationID string
	ClipID      string
}

// findSongResult 在一条 message 事件里找 tool-return 的内容。
// 消息可能是整条 {kind, parts:[...]}，也可能是增量 {index, status, part}，
// 因此递归遍历所有对象，找 part_kind=tool-return 且内容带 operation_id/clip_id 的那一个。
func findSongResult(data string) *songResult {
	var v any
	if err := json.Unmarshal([]byte(data), &v); err != nil {
		return nil
	}
	var found *songResult
	walkJSON(v, func(obj map[string]any) bool {
		if kind, _ := obj["part_kind"].(string); kind != "tool-return" {
			return true
		}
		if name, _ := obj["tool_name"].(string); name != "" && name != "audio__create_song" {
			return true
		}
		content := obj["content"]
		if s, ok := content.(string); ok {
			var parsed any
			if json.Unmarshal([]byte(s), &parsed) == nil {
				content = parsed
			}
		}
		m, ok := content.(map[string]any)
		if !ok {
			return true
		}
		res := songResultFrom(m)
		if res.OperationID == "" && res.ClipID == "" && len(res.Extra) == 0 && res.Status == "" {
			return true
		}
		found = res
		return false
	})
	if found != nil {
		return found
	}
	// 容错：没有 part_kind 标记时，接受任何同时带 status 与 operation_id 的对象。
	walkJSON(v, func(obj map[string]any) bool {
		op, _ := obj["operation_id"].(string)
		_, hasStatus := obj["status"]
		if op == "" || !hasStatus {
			return true
		}
		found = songResultFrom(obj)
		return false
	})
	return found
}

func songResultFrom(m map[string]any) *songResult {
	str := func(k string) string { s, _ := m[k].(string); return strings.TrimSpace(s) }
	res := &songResult{
		Status:       str("status"),
		OperationID:  str("operation_id"),
		ClipID:       str("clip_id"),
		OperationIDB: str("operation_id_b"),
		ClipIDB:      str("clip_id_b"),
		ABTestID:     str("a_b_test_id"),
		Message:      firstNonEmpty(str("message"), str("error_message"), str("error")),
	}
	if ids, ok := m["clip_ids"].([]any); ok {
		for _, id := range ids {
			if s, ok := id.(string); ok {
				res.Extra = append(res.Extra, strings.TrimSpace(s))
			}
		}
	}
	if clips, ok := m["clips"].([]any); ok {
		for _, c := range clips {
			switch cv := c.(type) {
			case string:
				res.Extra = append(res.Extra, strings.TrimSpace(cv))
			case map[string]any:
				id, _ := cv["clip_id"].(string)
				if id == "" {
					id, _ = cv["id"].(string)
				}
				res.Extra = append(res.Extra, strings.TrimSpace(id))
			}
		}
	}
	return res
}

func walkJSON(v any, fn func(map[string]any) bool) bool {
	switch t := v.(type) {
	case map[string]any:
		if !fn(t) {
			return false
		}
		for _, child := range t {
			if !walkJSON(child, fn) {
				return false
			}
		}
	case []any:
		for _, child := range t {
			if !walkJSON(child, fn) {
				return false
			}
		}
	}
	return true
}

// sseError 是 event: error 的 data。
type sseError struct {
	Type     string `json:"type"`
	Message  string `json:"message"`
	RawError string `json:"raw_error"`
}
