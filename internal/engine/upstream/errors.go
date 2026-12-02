package upstream

import (
	"fmt"
	"net/http"
	"strings"
)

// HTTPError 上游返回的非 2xx 响应。
//
// 网关不认识具体引擎的错误类型，只通过 engine.HTTPStatusError 取建议的
// 下游状态码：上游说 400 就是 400，不能一律说成 502——后者会让调用方
// 把参数错误当临时故障反复重试。
type HTTPError struct {
	Status int
	Path   string
	Body   string
}

func (e *HTTPError) Error() string {
	msg := fmt.Sprintf("上游返回 HTTP %d", e.Status)
	if p := strings.TrimSpace(e.Path); p != "" {
		msg += ": " + p
	}
	if body := strings.TrimSpace(e.Body); body != "" {
		msg += ": " + body
	}
	return msg
}

// HTTPStatus 实现 engine.HTTPStatusError。
func (e *HTTPError) HTTPStatus() int {
	if e.Status >= 400 && e.Status <= 599 {
		return e.Status
	}
	return http.StatusBadGateway
}

// upstreamError 构造带状态码的上游错误。
func upstreamError(status int, path string, data []byte) error {
	return &HTTPError{Status: status, Path: path, Body: truncate(data)}
}
