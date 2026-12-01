package flowmusic

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Credentials 是 Flow Music 账号凭据（accounts.credentials JSON）。
//
// 落库的规范形态只有 refresh_token / access_token / expires_at / apikey 等字段；
// cookie_0、cookie_1、cookies、session 只是导入入口，Normalize 解析后会清空，
// 不会把浏览器 Cookie 原文长期留在库里。
//
// refresh_token 是 Supabase 的短不透明串，默认开启轮换（rotation）：每次刷新都会
// 换一个新的，旧值作废。引擎每次刷新成功后立即把新值写回库，绝不重放旧值。
type Credentials struct {
	RefreshToken string `json:"refresh_token"`
	AccessToken  string `json:"access_token,omitempty"`
	// ExpiresAt 是 access_token 的过期时刻（Unix 秒）。
	ExpiresAt int64 `json:"expires_at,omitempty"`
	// APIKey 是 sb.flowmusic.app 的 Supabase 公开 anon key（刷新 token 时放在 apikey 头）。
	// 留空时使用配置 engines.flowmusic.anon_key。
	APIKey string `json:"apikey,omitempty"`
	// ConversationID 可选：固定使用的 Producer 会话。留空时每次生成先新建会话。
	ConversationID string `json:"conversation_id,omitempty"`
	Proxy          string `json:"proxy,omitempty"`

	// ---- 以下仅用于导入，Normalize 后清空 ----

	// Cookie0 / Cookie1 是浏览器里 sb-sb-auth-token.0 / .1 两个分块 Cookie 的值。
	Cookie0 string `json:"cookie_0,omitempty"`
	Cookie1 string `json:"cookie_1,omitempty"`
	// Cookies 可以是 Cookie 头（a=b; c=d）、Cookie 数组 JSON 或 storage-state JSON。
	Cookies string `json:"cookies,omitempty"`
	// Session 是 Supabase 会话 JSON（对象、对象字符串，或 base64- 前缀的 Cookie 值）。
	Session json.RawMessage `json:"session,omitempty"`
}

// Stored 返回只含规范字段的副本（用于落库）。
func (c Credentials) Stored() Credentials {
	return Credentials{
		RefreshToken:   c.RefreshToken,
		AccessToken:    c.AccessToken,
		ExpiresAt:      c.ExpiresAt,
		APIKey:         c.APIKey,
		ConversationID: c.ConversationID,
		Proxy:          c.Proxy,
	}
}

// supabaseSession 是 supabase-js 存进 Cookie 的会话 JSON（只取需要的字段）。
type supabaseSession struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresAt    int64  `json:"expires_at"`
	ExpiresIn    int64  `json:"expires_in"`
}

// Normalize 把三种导入形态统一成规范凭据：
//  1. cookie_0 + cookie_1（或 cookies 里的 sb-*-auth-token 分块）→ 拼接解码得到会话 JSON；
//  2. session：直接粘贴的会话 JSON；
//  3. refresh_token（+ apikey）。
//
// 同时提供多种时，显式的 refresh_token / access_token 优先于从会话里解析出的值。
func Normalize(in Credentials) (Credentials, error) {
	out := Credentials{
		APIKey:         strings.TrimSpace(in.APIKey),
		ConversationID: strings.TrimSpace(in.ConversationID),
		Proxy:          strings.TrimSpace(in.Proxy),
		ExpiresAt:      in.ExpiresAt,
	}
	var sess *supabaseSession
	var err error
	switch {
	case len(in.Session) > 0 && strings.TrimSpace(string(in.Session)) != "" && strings.TrimSpace(string(in.Session)) != "null":
		sess, err = parseSessionRaw(in.Session)
		if err != nil {
			return Credentials{}, fmt.Errorf("session 解析失败: %w", err)
		}
	case strings.TrimSpace(in.Cookie0) != "" || strings.TrimSpace(in.Cookie1) != "":
		sess, err = DecodeAuthCookie(strings.TrimSpace(in.Cookie0) + strings.TrimSpace(in.Cookie1))
		if err != nil {
			return Credentials{}, fmt.Errorf("cookie_0/cookie_1 解析失败: %w", err)
		}
	case strings.TrimSpace(in.Cookies) != "":
		value, err := authCookieFromCookies(in.Cookies)
		if err != nil {
			return Credentials{}, err
		}
		sess, err = DecodeAuthCookie(value)
		if err != nil {
			return Credentials{}, fmt.Errorf("sb-*-auth-token Cookie 解析失败: %w", err)
		}
	}
	if sess != nil {
		out.RefreshToken = strings.TrimSpace(sess.RefreshToken)
		out.AccessToken = strings.TrimSpace(sess.AccessToken)
		out.ExpiresAt = sess.ExpiresAt
		if out.ExpiresAt == 0 && sess.ExpiresIn > 0 {
			out.ExpiresAt = time.Now().Unix() + sess.ExpiresIn
		}
	}
	if v := strings.TrimSpace(in.RefreshToken); v != "" {
		out.RefreshToken = v
	}
	if v := strings.TrimSpace(in.AccessToken); v != "" {
		out.AccessToken = v
		if in.ExpiresAt > 0 {
			out.ExpiresAt = in.ExpiresAt
		}
	}
	if out.AccessToken != "" && out.ExpiresAt == 0 {
		out.ExpiresAt = jwtExpiry(out.AccessToken)
	}
	if out.RefreshToken == "" {
		return Credentials{}, errors.New("缺少 refresh_token：请粘贴 sb-sb-auth-token.0/.1 Cookie、会话 JSON，或直接填写 refresh_token")
	}
	return out, nil
}

// parseSessionRaw 解析 session 字段：JSON 对象、JSON 字符串（内容是对象或 base64- Cookie 值）。
func parseSessionRaw(raw json.RawMessage) (*supabaseSession, error) {
	trimmed := strings.TrimSpace(string(raw))
	if strings.HasPrefix(trimmed, "\"") {
		var s string
		if err := json.Unmarshal([]byte(trimmed), &s); err != nil {
			return nil, err
		}
		return DecodeAuthCookie(s)
	}
	return parseSessionJSON([]byte(trimmed))
}

// DecodeAuthCookie 解码 supabase-ssr 存储的会话值：`base64-` + base64url(JSON)，
// 也兼容旧版的 URL 编码 JSON 与裸 JSON。分块 Cookie 需先按 .0、.1 顺序拼接。
func DecodeAuthCookie(value string) (*supabaseSession, error) {
	v := strings.TrimSpace(value)
	if v == "" {
		return nil, errors.New("Cookie 值为空")
	}
	if strings.Contains(v, "%") {
		if unescaped, err := url.PathUnescape(v); err == nil {
			v = unescaped
		}
	}
	v = strings.Trim(v, "\"")
	if strings.HasPrefix(v, "base64-") {
		decoded, err := decodeBase64Loose(strings.TrimPrefix(v, "base64-"))
		if err != nil {
			return nil, fmt.Errorf("base64 解码失败: %w", err)
		}
		return parseSessionJSON(decoded)
	}
	return parseSessionJSON([]byte(v))
}

func decodeBase64Loose(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	s = strings.TrimRight(s, "=")
	if b, err := base64.RawURLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}

// parseSessionJSON 兼容对象形态与早期 supabase 的数组形态 [access, refresh, ...]，
// 以及外层再包一层 {"session": {...}} / {"currentSession": {...}} 的导出。
func parseSessionJSON(b []byte) (*supabaseSession, error) {
	trimmed := strings.TrimSpace(string(b))
	if strings.HasPrefix(trimmed, "[") {
		var arr []any
		if err := json.Unmarshal([]byte(trimmed), &arr); err != nil {
			return nil, fmt.Errorf("会话 JSON 不合法: %w", err)
		}
		s := &supabaseSession{}
		if len(arr) > 0 {
			s.AccessToken, _ = arr[0].(string)
		}
		if len(arr) > 1 {
			s.RefreshToken, _ = arr[1].(string)
		}
		if s.RefreshToken == "" {
			return nil, errors.New("会话 JSON 缺少 refresh_token")
		}
		return s, nil
	}
	var wrapper struct {
		supabaseSession
		Session        *supabaseSession `json:"session"`
		CurrentSession *supabaseSession `json:"currentSession"`
	}
	if err := json.Unmarshal([]byte(trimmed), &wrapper); err != nil {
		return nil, fmt.Errorf("会话 JSON 不合法: %w", err)
	}
	s := wrapper.supabaseSession
	if s.RefreshToken == "" && wrapper.Session != nil {
		s = *wrapper.Session
	}
	if s.RefreshToken == "" && wrapper.CurrentSession != nil {
		s = *wrapper.CurrentSession
	}
	if s.RefreshToken == "" {
		return nil, errors.New("会话 JSON 缺少 refresh_token")
	}
	return &s, nil
}

var authCookieName = regexp.MustCompile(`^sb-[A-Za-z0-9_-]+-auth-token(?:\.(\d+))?$`)

type cookiePair struct{ name, value string }

// authCookieFromCookies 从 Cookie 头 / Cookie 数组 / storage-state 里找出
// sb-*-auth-token（含 .0、.1… 分块）并按序号拼接。
func authCookieFromCookies(raw string) (string, error) {
	pairs, err := parseCookieList(raw)
	if err != nil {
		return "", err
	}
	type chunk struct {
		idx   int
		value string
	}
	var whole string
	var chunks []chunk
	for _, p := range pairs {
		m := authCookieName.FindStringSubmatch(p.name)
		if m == nil {
			continue
		}
		if m[1] == "" {
			whole = p.value
			continue
		}
		idx, _ := strconv.Atoi(m[1])
		chunks = append(chunks, chunk{idx: idx, value: p.value})
	}
	if len(chunks) > 0 {
		sort.Slice(chunks, func(i, j int) bool { return chunks[i].idx < chunks[j].idx })
		var b strings.Builder
		for _, c := range chunks {
			b.WriteString(strings.TrimSpace(c.value))
		}
		return b.String(), nil
	}
	if whole != "" {
		return whole, nil
	}
	return "", errors.New("cookies 里没有 sb-sb-auth-token.0 / .1（Flow Music 的 Supabase 会话 Cookie）")
}

func parseCookieList(raw string) ([]cookiePair, error) {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "[") || strings.HasPrefix(raw, "{") {
		type jsonCookie struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		}
		var list []jsonCookie
		if strings.HasPrefix(raw, "{") {
			var state struct {
				Cookies []jsonCookie `json:"cookies"`
			}
			if err := json.Unmarshal([]byte(raw), &state); err != nil {
				return nil, fmt.Errorf("cookies JSON 不合法: %w", err)
			}
			list = state.Cookies
		} else if err := json.Unmarshal([]byte(raw), &list); err != nil {
			return nil, fmt.Errorf("cookies JSON 不合法: %w", err)
		}
		out := make([]cookiePair, 0, len(list))
		for _, c := range list {
			out = append(out, cookiePair{name: strings.TrimSpace(c.Name), value: c.Value})
		}
		return out, nil
	}
	raw = strings.TrimPrefix(raw, "Cookie:")
	var out []cookiePair
	for _, part := range strings.Split(raw, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, value, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		out = append(out, cookiePair{name: strings.TrimSpace(name), value: strings.TrimSpace(value)})
	}
	return out, nil
}

// jwtExpiry 读 JWT 的 exp（Unix 秒）；解析失败返回 0（交给 401 兜底）。
func jwtExpiry(token string) int64 {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return 0
	}
	payload, err := decodeBase64Loose(parts[1])
	if err != nil {
		return 0
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return 0
	}
	return claims.Exp
}
