package flowmusic

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/proxy"

	"web2api/internal/redact"
)

const (
	// DefaultBaseURL Flow Music 站点（/__api/* 由 Next.js 反代到后端）。
	DefaultBaseURL = "https://www.flowmusic.app"
	// DefaultAuthURL Flow Music 的 Supabase Auth 地址。
	DefaultAuthURL = "https://sb.flowmusic.app"
	// userAgent 站点在 Cloudflare 后面，非浏览器 UA 更容易被挑战。
	userAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	// supabaseClientInfo 与网页端 supabase-ssr 版本一致。
	supabaseClientInfo = "supabase-ssr/0.5.2"
)

// Error 是 Flow Music 上游错误，带建议的下游 HTTP 状态码。
type Error struct {
	Status  int    // 上游 HTTP 状态（SSE 错误为 0）
	Kind    string // auth / cloudflare / rate_limit / quota / tool_call_failure / moderation / upstream / timeout
	Message string
}

func (e *Error) Error() string {
	if e.Status > 0 {
		return fmt.Sprintf("flowmusic %s（HTTP %d）: %s", e.Kind, e.Status, e.Message)
	}
	return fmt.Sprintf("flowmusic %s: %s", e.Kind, e.Message)
}

// HTTPStatus 实现 engine.HTTPStatusError：网关据此给出下游状态码。
func (e *Error) HTTPStatus() int {
	switch e.Kind {
	case kindRateLimit:
		return http.StatusTooManyRequests
	case kindQuota:
		return http.StatusPaymentRequired
	case kindCloudflare:
		return http.StatusServiceUnavailable
	case kindModeration:
		return http.StatusBadRequest
	case kindTimeout:
		return http.StatusGatewayTimeout
	default:
		return http.StatusBadGateway
	}
}

const (
	kindAuth            = "auth"
	kindCloudflare      = "cloudflare"
	kindRateLimit       = "rate_limit"
	kindQuota           = "quota"
	kindToolCallFailure = "tool_call_failure"
	kindModeration      = "moderation"
	kindUpstream        = "upstream"
	kindTimeout         = "timeout"
)

func isKind(err error, kind string) bool {
	var fe *Error
	return errors.As(err, &fe) && fe.Kind == kind
}

// classifyHTTP 把非 2xx 响应归类成可读错误。
func classifyHTTP(resp *http.Response, body []byte) *Error {
	status := resp.StatusCode
	text := strings.TrimSpace(string(body))
	lower := strings.ToLower(text)
	msg := snippet(text)
	if isCloudflareChallenge(resp, lower) {
		return &Error{Status: status, Kind: kindCloudflare, Message: "请求被 Cloudflare 拦截（挑战页）。请为该账号配置可用的代理（建议住宅 IP），或稍后重试"}
	}
	switch {
	case status == http.StatusUnauthorized:
		return &Error{Status: status, Kind: kindAuth, Message: "access_token 无效或已过期: " + msg}
	case status == http.StatusTooManyRequests:
		return &Error{Status: status, Kind: kindRateLimit, Message: "上游限流: " + msg}
	case status == http.StatusPaymentRequired,
		strings.Contains(lower, "insufficient credit"), strings.Contains(lower, "not enough credit"),
		strings.Contains(lower, "out of credits"), strings.Contains(lower, "quota exceeded"):
		return &Error{Status: status, Kind: kindQuota, Message: "账号积分/额度不足: " + msg}
	}
	return &Error{Status: status, Kind: kindUpstream, Message: msg}
}

func isCloudflareChallenge(resp *http.Response, lowerBody string) bool {
	if strings.EqualFold(resp.Header.Get("cf-mitigated"), "challenge") {
		return true
	}
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusServiceUnavailable && resp.StatusCode != 429 {
		return false
	}
	if !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/html") && !strings.Contains(lowerBody, "<html") {
		return false
	}
	return strings.Contains(lowerBody, "just a moment") || strings.Contains(lowerBody, "challenge-platform") ||
		strings.Contains(lowerBody, "cf-chl") || strings.Contains(lowerBody, "attention required") ||
		strings.Contains(lowerBody, "cloudflare")
}

// snippet 截断并脱敏上游正文，避免把 token、邮箱写进错误与日志。
func snippet(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return redact.Text(s)
}

// newHTTPClient 构造支持 http(s)/socks5 代理的客户端。timeout<=0 表示不限时（SSE）。
func newHTTPClient(proxyURL string, timeout time.Duration) (*http.Client, error) {
	transport := &http.Transport{
		MaxIdleConns:          8,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		ForceAttemptHTTP2:     true,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
	}
	proxyURL = strings.TrimSpace(proxyURL)
	if proxyURL != "" {
		u, err := url.Parse(proxyURL)
		if err != nil {
			return nil, fmt.Errorf("解析代理地址失败: %w", err)
		}
		switch strings.ToLower(u.Scheme) {
		case "http", "https":
			transport.Proxy = http.ProxyURL(u)
		case "socks5", "socks5h":
			dialer, err := proxy.FromURL(u, proxy.Direct)
			if err != nil {
				return nil, fmt.Errorf("创建 SOCKS5 代理失败: %w", err)
			}
			if cd, ok := dialer.(proxy.ContextDialer); ok {
				transport.DialContext = cd.DialContext
			}
		default:
			return nil, fmt.Errorf("不支持的代理协议: %s", u.Scheme)
		}
	}
	client := &http.Client{Transport: transport}
	if timeout > 0 {
		client.Timeout = timeout
	}
	return client, nil
}

func traceparent() string {
	var b [24]byte
	_, _ = rand.Read(b[:])
	return "00-" + hex.EncodeToString(b[:16]) + "-" + hex.EncodeToString(b[16:]) + "-01"
}

// browserHeaders 设置与网页端一致的基础头。
func browserHeaders(req *http.Request, origin string) {
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	if origin != "" {
		req.Header.Set("Origin", origin)
		req.Header.Set("Referer", origin+"/session")
	}
}

// apiRequest 发一次 /__api 请求（不做 401 重试，重试在 engine.callAPI）。
func apiRequest(ctx context.Context, client *http.Client, baseURL, accessToken, method, path string, body any, accept string) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(baseURL, "/")+path, reader)
	if err != nil {
		return nil, err
	}
	browserHeaders(req, strings.TrimRight(baseURL, "/"))
	if accept == "" {
		accept = "application/json"
	}
	req.Header.Set("Accept", accept)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("traceparent", traceparent())
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("flowmusic 请求 %s 失败: %s", path, redact.Error(err))
	}
	return resp, nil
}
