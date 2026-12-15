// conv.go 把 OpenAI 对话转成 Cursor agent Run 的第一条消息。
//
// 历史以 AI SDK 的 JSON 形式按 sha256 存成 blob：system 提示词附上调用方的
// 工具目录（否则模型会把工具名当成本身的工具裸调），assistant 的 tool_calls
// 变成 CallDynamicTool 调用，tool 结果逐条对应。图片只接受 data URL，
// 远程地址退化为文本占位。
package cursor

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"regexp"
	"runtime"
	"strings"

	"github.com/google/uuid"

	"web2api/internal/model"
)

const (
	toolNamespace = "tools"
	callToolName  = "CallDynamicTool"
	noResultText  = "Tool use was interrupted and did not produce a result."
)

// 旧会话把工具命名空间叫 magpie，回读时两种都认。
var toolNamespaces = []string{toolNamespace, "magpie"}

// toolSpec 是一次请求里模型可以调用的工具。
type toolSpec struct {
	name, description, schemaText string
	schema                        any
}

// conversation 是建好的对话：历史 blob、最后一条用户文本与字符估算的 token 数。
type conversation struct {
	msgs     [][]byte
	last     string
	estimate int
}

// toolsOf 取出本次请求允许的工具。tool_choice 为 none 时为空，
// 指定函数时只留那一个。
func toolsOf(req model.ChatRequest) []toolSpec {
	only := ""
	if len(req.ToolChoice) > 0 && req.ToolChoice[0] == '{' {
		var choice struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		_ = json.Unmarshal(req.ToolChoice, &choice)
		only = choice.Function.Name
	} else if strings.Trim(string(req.ToolChoice), `"`) == "none" {
		return nil
	}
	var out []toolSpec
	for _, t := range req.Tools {
		if t.Type != "" && t.Type != "function" || t.Function == nil || t.Function.Name == "" {
			continue
		}
		if only != "" && t.Function.Name != only {
			continue
		}
		schema := map[string]any{"type": "object", "properties": map[string]any{}}
		if len(t.Function.Parameters) > 0 {
			var parsed any
			if json.Unmarshal(t.Function.Parameters, &parsed) == nil {
				if m, ok := parsed.(map[string]any); ok {
					schema = m
				}
			}
		}
		text, _ := json.Marshal(schema)
		out = append(out, toolSpec{name: t.Function.Name, description: t.Function.Description, schema: schema, schemaText: string(text)})
	}
	return out
}

// textOf 取出消息的纯文本。
func textOf(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var b strings.Builder
		for _, p := range c {
			m, ok := p.(map[string]any)
			if !ok || m["type"] != "text" {
				continue
			}
			if s, ok := m["text"].(string); ok {
				b.WriteString(s)
			}
		}
		return b.String()
	default:
		return ""
	}
}

// reasoningOf 取出消息里的思考文本。网关的 ChatMessage 没有这个字段，
// 多轮带回的 reasoning_content 只能从原始 JSON 里读。
func reasoningOf(raw map[string]any) string {
	for _, key := range []string{"reasoning_content", "reasoning"} {
		if s, ok := raw[key].(string); ok && strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

// joinSplitCalls 把紧跟在「发起了工具调用的 assistant 消息」后面的 assistant
// 消息并进去：并行工具调用可能被拆成两条 assistant 消息，分开会让前一条的
// 调用被当成中断、真实结果被丢弃。
func joinSplitCalls(msgs []map[string]any) []map[string]any {
	var out []map[string]any
	for _, m := range msgs {
		if len(out) > 0 && m["role"] == "assistant" {
			prev := out[len(out)-1]
			if prev["role"] == "assistant" && len(toolCallsOf(prev)) > 0 {
				content := joinText(textOf(prev["content"]), textOf(m["content"]))
				reasoning := joinText(reasoningOf(prev), reasoningOf(m))
				merged := copyMap(prev)
				merged["content"] = content
				merged["reasoning_content"] = reasoning
				merged["tool_calls"] = append(toolCallsOf(prev), toolCallsOf(m)...)
				out[len(out)-1] = merged
				continue
			}
		}
		out = append(out, m)
	}
	return out
}

func joinText(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	default:
		return a + "\n\n" + b
	}
}

func copyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func toolCallsOf(m map[string]any) []any {
	if l, ok := m["tool_calls"].([]any); ok {
		return l
	}
	return nil
}

// callID 还原调用 id：发给调用方时 id 里的换行被替换成了 __。
func callID(id string) string {
	if strings.HasPrefix(id, "call_") {
		return strings.ReplaceAll(id, "__fc_", "\nfc_")
	}
	return id
}

func toolResult(id, text string, isError bool) map[string]any {
	var res any = text
	var parsed any
	if json.Unmarshal([]byte(text), &parsed) == nil {
		res = parsed
	}
	out := map[string]any{
		"type": "tool-result", "toolCallId": callID(id), "toolName": callToolName,
		"result": res, "experimental_content": []any{map[string]any{"type": "text", "text": text}},
	}
	if isError {
		out["isError"] = true
	}
	return out
}

// catalogText 把调用方的工具写成模型能看懂的目录。模型只能通过
// CallDynamicTool 触达这些工具；每条都写成完整调用的样子，避免模型裸调工具名。
func catalogText(tools []toolSpec) string {
	if len(tools) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n<dynamic_tool_catalog>\nThe MCP namespace \"" + toolNamespace +
		"\" has the tools below. They are reached only through `" + callToolName +
		"`, never as tools of their own. Each entry is the exact call to make; its arguments must match the schema given.\n")
	for _, t := range tools {
		b.WriteString("<call>" + callToolName + `({"namespace":"` + toolNamespace + `","toolName":"` + t.name + `","arguments":{...}})` + "\n")
		b.WriteString(t.description + "\narguments schema: " + t.schemaText + "\n</call>\n")
	}
	b.WriteString("</dynamic_tool_catalog>")
	return b.String()
}

var dataURLPattern = regexp.MustCompile(`(?s)^data:([^;,]+);base64,(.*)$`)

// userContent 把一条用户消息转成历史 blob 的内容、第一条文本与字符数。
func userContent(m map[string]any) (content []any, first string, chars int) {
	var parts []any
	switch c := m["content"].(type) {
	case string:
		parts = []any{map[string]any{"type": "text", "text": c}}
	case []any:
		parts = c
	}
	for _, p := range parts {
		pm, ok := p.(map[string]any)
		if !ok {
			continue
		}
		switch pm["type"] {
		case "text":
			t, _ := pm["text"].(string)
			if t == "" {
				continue
			}
			content = append(content, map[string]any{"type": "text", "text": t})
			chars += len(t)
			if first == "" {
				first = t
			}
		case "image_url":
			u := ""
			switch iu := pm["image_url"].(type) {
			case string:
				u = iu
			case map[string]any:
				u, _ = iu["url"].(string)
			}
			if d := dataURLPattern.FindStringSubmatch(u); d != nil {
				raw, err := base64.StdEncoding.DecodeString(d[2])
				if err != nil {
					raw, _ = base64.RawStdEncoding.DecodeString(d[2])
				}
				content = append(content, map[string]any{
					"type": "image", "mimeType": d[1],
					"image": map[string]any{"__type": "Uint8Array", "hex": hex.EncodeToString(raw)},
				})
			} else {
				content = append(content, map[string]any{"type": "text", "text": "[attachment image: " + u + "]"})
			}
		case "file":
			name := "file"
			if f, ok := pm["file"].(map[string]any); ok {
				if n, ok := f["filename"].(string); ok && n != "" {
					name = n
				}
			}
			content = append(content, map[string]any{"type": "text", "text": "[attachment " + name + "]"})
		}
	}
	return content, first, chars
}

func parseArgs(v any) map[string]any {
	switch t := v.(type) {
	case map[string]any:
		return t
	case string:
		var parsed any
		if json.Unmarshal([]byte(t), &parsed) == nil {
			if m, ok := parsed.(map[string]any); ok {
				return m
			}
		}
	}
	return map[string]any{}
}

// buildConversation 把请求转成 Cursor 的历史 blob。
func buildConversation(req model.ChatRequest, tools []toolSpec) conversation {
	raw := messageMaps(req)
	var out [][]byte
	add := func(m any) {
		b, _ := json.Marshal(m)
		out = append(out, b)
	}
	size := 0
	var system []string
	for _, m := range raw {
		if m["role"] == "system" || m["role"] == "developer" {
			system = append(system, textOf(m["content"]))
		}
	}
	sys := strings.Join(nonEmpty(system), "\n\n") + catalogText(tools)
	size += len(sys)
	if strings.TrimSpace(sys) != "" {
		add(map[string]any{"role": "system", "content": sys})
	}
	last := "."
	var pending []string
	var results []any
	answer := func() {
		for _, id := range pending {
			results = append(results, toolResult(id, noResultText, true))
		}
		pending = nil
		if len(results) > 0 {
			add(map[string]any{"role": "tool", "content": results})
		}
		results = nil
	}
	for _, m := range joinSplitCalls(raw) {
		role, _ := m["role"].(string)
		switch role {
		case "system", "developer":
			continue
		case "tool":
			id, _ := m["tool_call_id"].(string)
			at := indexOf(pending, id)
			if at < 0 {
				continue
			}
			pending = append(pending[:at], pending[at+1:]...)
			text := textOf(m["content"])
			size += len(text)
			isError, _ := m["is_error"].(bool)
			if v, ok := m["isError"].(bool); ok && v {
				isError = true
			}
			results = append(results, toolResult(id, text, isError))
		case "assistant":
			answer()
			var content []any
			if reasoning := reasoningOf(m); reasoning != "" {
				content = append(content, map[string]any{"type": "reasoning", "text": reasoning})
				size += len(reasoning)
			}
			if text := textOf(m["content"]); text != "" {
				content = append(content, map[string]any{"type": "text", "text": text})
				size += len(text)
			}
			for _, c := range toolCallsOf(m) {
				cm, ok := c.(map[string]any)
				if !ok {
					continue
				}
				if t, _ := cm["type"].(string); t != "" && t != "function" {
					continue
				}
				fn, _ := cm["function"].(map[string]any)
				name, _ := fn["name"].(string)
				args := parseArgs(fn["arguments"])
				if s, ok := fn["arguments"].(string); ok {
					size += len(s)
				}
				size += len(name)
				id, _ := cm["id"].(string)
				content = append(content, map[string]any{
					"type": "tool-call", "toolCallId": callID(id), "toolName": callToolName,
					"args": map[string]any{"namespace": toolNamespace, "toolName": name, "arguments": args},
				})
				pending = append(pending, id)
			}
			if len(content) > 0 {
				add(map[string]any{"role": "assistant", "content": content})
			}
		default:
			content, first, chars := userContent(m)
			size += chars
			answer()
			if first != "" {
				last = first
			}
			if len(content) > 0 {
				add(map[string]any{"role": "user", "content": content})
			}
		}
	}
	answer()
	for _, t := range tools {
		size += len(t.name) + len(t.description) + len(t.schemaText)
	}
	return conversation{msgs: out, last: last, estimate: size / 4}
}

func nonEmpty(ss []string) []string {
	var out []string
	for _, s := range ss {
		if strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}

// messageMaps 把请求消息还原成原始 JSON 对象，保留 ChatMessage 结构体
// 没有的字段（reasoning_content、is_error）。
func messageMaps(req model.ChatRequest) []map[string]any {
	var all []map[string]any
	if len(req.Extra) > 0 {
		var body struct {
			Messages []map[string]any `json:"messages"`
		}
		if json.Unmarshal(req.Extra, &body) == nil && len(body.Messages) == len(req.Messages) {
			return body.Messages
		}
	}
	for _, m := range req.Messages {
		b, _ := json.Marshal(m)
		var raw map[string]any
		_ = json.Unmarshal(b, &raw)
		all = append(all, raw)
	}
	return all
}

// conversationID 由会话键与第一条用户消息派生稳定的 UUIDv4，让同一会话的
// 请求落到 Cursor 缓存了提示词的同一台机器上。没有任何会话键时返回空串，
// 每次 Run 另取随机 id：单凭第一条消息会让陌生人的对话撞到同一个 id。
func conversationID(req model.ChatRequest, session string) string {
	key := sessionKey(req, session)
	if key == "" {
		return ""
	}
	msgs := messageMaps(req)
	var first map[string]any
	for _, m := range msgs {
		if m["role"] == "user" {
			first = m
			break
		}
	}
	if first == nil && len(msgs) > 0 {
		first = msgs[0]
	}
	h := sha256.New()
	h.Write([]byte("cursor conversation\x00" + key + "\x00"))
	if first != nil {
		b, _ := json.Marshal(first)
		h.Write(b)
	}
	return uuidOf(h.Sum(nil))
}

// sessionKey 优先取请求体里的 prompt_cache_key，其次是网关从请求头读到的会话 id。
func sessionKey(req model.ChatRequest, session string) string {
	if len(req.Extra) > 0 {
		var body struct {
			PromptCacheKey string `json:"prompt_cache_key"`
		}
		if json.Unmarshal(req.Extra, &body) == nil {
			if k := strings.TrimSpace(body.PromptCacheKey); k != "" {
				return k
			}
		}
	}
	return strings.TrimSpace(session)
}

// uuidOf 用哈希的前 16 字节造一个版本 4 UUID。
func uuidOf(b []byte) string {
	var u [16]byte
	copy(u[:], b)
	u[6] = (u[6] & 0x0f) | 0x40
	u[8] = (u[8] & 0x3f) | 0x80
	h := hex.EncodeToString(u[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// toolDef 编码一条 McpToolDefinition。
func toolDef(t toolSpec) []byte {
	d := newPB().str(1, t.name)
	if t.description != "" {
		d.str(2, t.description)
	}
	return d.bytes(3, pbValue(t.schema)).str(4, toolNamespace).str(5, t.name).str(6, t.schemaText).done()
}

// envMessage 是 RequestContext 里的环境信息。
func envMessage() *pb {
	tmp := os.TempDir()
	return newPB().str(1, runtime.GOOS).str(2, tmp).str(10, "UTC")
}

// runContext 是一次 Run 的 RequestContext 与 McpTools，两者携带同一份工具定义。
func runContext(tools []toolSpec) (rc, mcp *pb) {
	rc = newPB().bytes(4, envMessage())
	mcp = newPB()
	for _, t := range tools {
		d := toolDef(t)
		rc.bytes(7, d)
		mcp.bytes(1, d)
	}
	return rc, mcp
}

// builtRun 是一次 Run 的首条消息与它引用的 blob。
type builtRun struct {
	first []byte
	blobs map[string][]byte // sha256 十六进制 → 内容
}

// buildRun 构造 Run 的第一条 AgentClientMessage。会话状态里是全部历史 blob
// 加一个回合，服务端要有这个回合才会采样。
func buildRun(conv conversation, tools []toolSpec, mr modelRequest, convID string) builtRun {
	blobs := map[string][]byte{}
	put := func(b []byte) []byte {
		sum := sha256.Sum256(b)
		blobs[hex.EncodeToString(sum[:])] = b
		return sum[:]
	}
	state := newPB()
	for _, m := range conv.msgs {
		state.bytes(1, put(m))
	}
	mid := uuid.NewString()
	user := newPB().str(1, conv.last).str(2, mid).varint(4, 1).done() // 1 = agent 模式
	turn := newPB().bytes(1, newPB().bytes(1, put(user)).str(10, mid)).done()
	state.bytes(8, put(turn)).varint(10, 1).str(22, "cli")
	rc, mcp := runContext(tools)
	action := newPB().bytes(2, newPB().bytes(2, rc))
	return builtRun{first: runRequest(state, action, mcp, mr, convID), blobs: blobs}
}

// runRequest 组装带 run_request 的 AgentClientMessage。
func runRequest(state, action, mcp *pb, mr modelRequest, convID string) []byte {
	details := newPB().str(1, mr.id).str(3, mr.id).str(4, mr.id)
	requested := newPB().str(1, mr.id)
	if mr.maxMode {
		details.varint(7, 1)
		requested.varint(2, 1)
	}
	for _, p := range mr.params {
		requested.bytes(3, newPB().str(1, p.id).str(2, p.value))
	}
	if convID == "" {
		convID = uuid.NewString()
	}
	rr := newPB().
		bytes(1, state).
		bytes(2, action).
		bytes(3, details).
		bytes(4, mcp).
		str(5, convID).
		bytes(9, requested).
		varint(19, 1). // 图片内联
		varint(37, 1)  // 每个模型调用都回传用量
	return newPB().bytes(1, rr).done()
}

// randomID 生成一个随机十六进制 id。
func randomID(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
