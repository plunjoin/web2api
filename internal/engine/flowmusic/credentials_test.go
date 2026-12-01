package flowmusic

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func testSessionJSON(t *testing.T) (string, int64) {
	t.Helper()
	exp := time.Now().Add(50 * time.Minute).Unix()
	b, _ := json.Marshal(map[string]any{
		"access_token":   fakeJWT(exp),
		"token_type":     "bearer",
		"expires_in":     3600,
		"expires_at":     exp,
		"refresh_token":  "rt-initial",
		"user":           map[string]any{"id": "user-test"},
		"provider_token": nil,
	})
	return string(b), exp
}

// cookieChunks 按 supabase-ssr 的方式编码并切成两块。
func cookieChunks(t *testing.T, sessionJSON string) (string, string) {
	t.Helper()
	v := "base64-" + base64.RawURLEncoding.EncodeToString([]byte(sessionJSON))
	mid := len(v) / 2
	return v[:mid], v[mid:]
}

func TestNormalizeCookieChunks(t *testing.T) {
	sess, exp := testSessionJSON(t)
	c0, c1 := cookieChunks(t, sess)
	got, err := Normalize(Credentials{Cookie0: c0, Cookie1: c1, APIKey: " " + testAnonKey + " "})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if got.RefreshToken != "rt-initial" || got.ExpiresAt != exp || !strings.HasPrefix(got.AccessToken, "eyJ") {
		t.Fatalf("解码结果不对: %+v", got)
	}
	if got.APIKey != testAnonKey {
		t.Fatalf("apikey 未去空白: %q", got.APIKey)
	}
	stored := got.Stored()
	if stored.Cookie0 != "" || stored.Cookie1 != "" || stored.Cookies != "" || len(stored.Session) != 0 {
		t.Fatalf("落库凭据不应保留导入原文: %+v", stored)
	}
	raw, _ := json.Marshal(stored)
	if strings.Contains(string(raw), "cookie") || strings.Contains(string(raw), "session") {
		t.Fatalf("落库 JSON 含导入字段: %s", raw)
	}
}

func TestNormalizeCookieHeaderOutOfOrder(t *testing.T) {
	sess, _ := testSessionJSON(t)
	c0, c1 := cookieChunks(t, sess)
	header := "Cookie: ph_test=1; sb-sb-auth-token.1=" + c1 + "; sb-sb-auth-token-code-verifier=x; sb-sb-auth-token.0=" + c0
	got, err := Normalize(Credentials{Cookies: header})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if got.RefreshToken != "rt-initial" {
		t.Fatalf("refresh_token = %q", got.RefreshToken)
	}
}

func TestNormalizeStorageStateAndArray(t *testing.T) {
	sess, _ := testSessionJSON(t)
	c0, c1 := cookieChunks(t, sess)
	state, _ := json.Marshal(map[string]any{"cookies": []any{
		map[string]any{"name": "sb-sb-auth-token.0", "value": c0, "domain": "www.flowmusic.app"},
		map[string]any{"name": "sb-sb-auth-token.1", "value": c1, "domain": "www.flowmusic.app"},
	}})
	for _, raw := range []string{string(state), string(state[len(`{"cookies":`) : len(state)-1])} {
		got, err := Normalize(Credentials{Cookies: raw})
		if err != nil || got.RefreshToken != "rt-initial" {
			t.Fatalf("Normalize(%q...) = %+v, %v", raw[:20], got, err)
		}
	}
}

func TestNormalizeSessionJSONForms(t *testing.T) {
	sess, exp := testSessionJSON(t)
	// 1) 直接对象
	got, err := Normalize(Credentials{Session: json.RawMessage(sess)})
	if err != nil || got.RefreshToken != "rt-initial" || got.ExpiresAt != exp {
		t.Fatalf("对象形态: %+v, %v", got, err)
	}
	// 2) 字符串里装 base64- Cookie 值（带 = 填充也接受）
	v := "base64-" + base64.URLEncoding.EncodeToString([]byte(sess))
	quoted, _ := json.Marshal(v)
	got, err = Normalize(Credentials{Session: quoted})
	if err != nil || got.RefreshToken != "rt-initial" {
		t.Fatalf("base64 字符串形态: %+v, %v", got, err)
	}
	// 3) 外层再包一层 session
	wrapped := `{"session":` + sess + `}`
	got, err = Normalize(Credentials{Session: json.RawMessage(wrapped)})
	if err != nil || got.RefreshToken != "rt-initial" {
		t.Fatalf("包装形态: %+v, %v", got, err)
	}
}

func TestNormalizeRefreshTokenOnly(t *testing.T) {
	got, err := Normalize(Credentials{RefreshToken: "rt-initial", APIKey: testAnonKey, Proxy: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if got.AccessToken != "" || got.RefreshToken != "rt-initial" || got.Proxy == "" {
		t.Fatalf("got %+v", got)
	}
	// 显式 refresh_token 优先于会话里的值
	sess, _ := testSessionJSON(t)
	got, _ = Normalize(Credentials{Session: json.RawMessage(sess), RefreshToken: "rt-explicit"})
	if got.RefreshToken != "rt-explicit" {
		t.Fatalf("显式 refresh_token 未优先: %q", got.RefreshToken)
	}
}

func TestNormalizeErrors(t *testing.T) {
	cases := []Credentials{
		{},
		{Cookies: "a=b; c=d"},
		{Cookie0: "base64-!!!", Cookie1: ""},
		{Session: json.RawMessage(`{"access_token":"x"}`)},
	}
	for i, c := range cases {
		if _, err := Normalize(c); err == nil {
			t.Fatalf("case %d 应失败", i)
		}
	}
}

func TestJWTExpiryFallback(t *testing.T) {
	exp := time.Now().Add(time.Hour).Unix()
	got, err := Normalize(Credentials{RefreshToken: "rt", AccessToken: fakeJWT(exp)})
	if err != nil || got.ExpiresAt != exp {
		t.Fatalf("从 JWT 读 exp 失败: %+v %v", got, err)
	}
}
