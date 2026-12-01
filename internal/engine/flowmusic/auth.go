package flowmusic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// tokenResult 是一次 Supabase 刷新的结果。
type tokenResult struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    time.Time
}

type supabaseTokenResponse struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	ExpiresIn        int64  `json:"expires_in"`
	ExpiresAt        int64  `json:"expires_at"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
	ErrorCode        string `json:"error_code"`
	Msg              string `json:"msg"`
	Message          string `json:"message"`
}

// errRefreshRejected 表示 refresh_token 已被 Supabase 拒绝（已用过 / 已撤销）。
// 这类错误换号也救不回来，需要重新导入会话。
var errRefreshRejected = errors.New("refresh_token 已失效")

// refreshSession 用 refresh_token 换新会话：
//
//	POST {auth}/auth/v1/token?grant_type=refresh_token
//	apikey: <anon key>  Authorization: Bearer <anon key>
//	{"refresh_token": "..."}
//
// Supabase 默认开启 refresh token 轮换，响应里的 refresh_token 是新值，
// 调用方必须保存它；旧值在复用间隔（默认 10 秒）后再用会让整条会话被撤销。
func refreshSession(ctx context.Context, client *http.Client, authURL, siteOrigin, apikey, refreshToken string) (*tokenResult, error) {
	if strings.TrimSpace(apikey) == "" {
		return nil, &Error{Kind: kindAuth, Message: "缺少 Supabase anon key：请在账号凭据里填 apikey，或在配置 engines.flowmusic.anon_key 设置（获取方式见文档）"}
	}
	if strings.TrimSpace(refreshToken) == "" {
		return nil, &Error{Kind: kindAuth, Message: "缺少 refresh_token"}
	}
	buf, _ := json.Marshal(map[string]string{"refresh_token": refreshToken})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(authURL, "/")+"/auth/v1/token?grant_type=refresh_token", bytes.NewReader(buf))
	if err != nil {
		return nil, err
	}
	browserHeaders(req, siteOrigin)
	req.Header.Set("Content-Type", "application/json;charset=UTF-8")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("apikey", apikey)
	req.Header.Set("Authorization", "Bearer "+apikey)
	req.Header.Set("X-Client-Info", supabaseClientInfo)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Supabase 刷新请求失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var tr supabaseTokenResponse
	_ = json.Unmarshal(body, &tr)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if isCloudflareChallenge(resp, strings.ToLower(string(body))) {
			return nil, &Error{Status: resp.StatusCode, Kind: kindCloudflare, Message: "刷新 token 被 Cloudflare 拦截，请配置代理或稍后重试"}
		}
		reason := firstNonEmpty(tr.ErrorDescription, tr.Msg, tr.Message, tr.Error, tr.ErrorCode, snippet(string(body)))
		if resp.StatusCode == http.StatusTooManyRequests {
			return nil, &Error{Status: resp.StatusCode, Kind: kindRateLimit, Message: "Supabase 刷新限流: " + snippet(reason)}
		}
		// 400/401/403：refresh_token 被拒（已使用、已撤销、apikey 不对）。
		if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return nil, &Error{Status: resp.StatusCode, Kind: kindAuth, Message: fmt.Sprintf("%v: %s（需要重新导入 Flow Music 会话；若提示 apikey 无效请检查 anon key）", errRefreshRejected, snippet(reason))}
		}
		return nil, &Error{Status: resp.StatusCode, Kind: kindUpstream, Message: "Supabase 刷新失败: " + snippet(reason)}
	}
	if tr.AccessToken == "" {
		return nil, &Error{Status: resp.StatusCode, Kind: kindAuth, Message: "Supabase 刷新响应缺少 access_token"}
	}
	out := &tokenResult{AccessToken: tr.AccessToken, RefreshToken: tr.RefreshToken}
	switch {
	case tr.ExpiresAt > 0:
		out.ExpiresAt = time.Unix(tr.ExpiresAt, 0)
	case tr.ExpiresIn > 0:
		out.ExpiresAt = time.Now().Add(time.Duration(tr.ExpiresIn) * time.Second)
	default:
		if exp := jwtExpiry(tr.AccessToken); exp > 0 {
			out.ExpiresAt = time.Unix(exp, 0)
		} else {
			out.ExpiresAt = time.Now().Add(time.Hour)
		}
	}
	return out, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
