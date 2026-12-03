package flow

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// captureTransport 记下发往 batchexecute 的请求，再回一个空响应。
type captureTransport struct {
	req  *http.Request
	body []byte
}

func (c *captureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.req = req.Clone(req.Context())
	if req.Body != nil {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		c.body = body
		c.req.Body = io.NopCloser(bytes.NewReader(body))
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(")]}'\n\n")),
		Request:    req,
	}, nil
}

func TestCallUsesNumericSIDOnlyOnURL(t *testing.T) {
	const numericSID = "-7123456789012345678"
	transport := &captureTransport{}
	client := NewRPCClient(&http.Client{Transport: transport}, "test-agent")
	boot := Bootstrap{
		BootloaderID: "boq_labs-ai-sandbox-frontend_test",
		SessionID:    numericSID,
		XSRFToken:    "xsrf-token",
		ProjectID:    "projects/test-project",
	}
	inner := videoTextRequest("a red apple", "veo_3_1_t2v_lite_4s", aspectVideoLandscape, videoResolution("720p"))
	_, _ = client.Call(context.Background(), boot, rpcVideoText, videoArgument(inner, boot.ProjectID, "recaptcha-token"), "", "/project/"+boot.ProjectID)
	if transport.req == nil {
		t.Fatal("没有捕获到 batchexecute 请求")
	}
	query := transport.req.URL.Query()
	if got := query.Get("f.sid"); got != numericSID {
		t.Fatalf("URL f.sid = %q, want 数字引导会话 %q", got, numericSID)
	}
	form, err := url.ParseQuery(string(transport.body))
	if err != nil {
		t.Fatalf("解析表单失败: %v", err)
	}
	reqField := form.Get("f.req")
	if reqField == "" {
		t.Fatal("表单缺少 f.req")
	}
	if strings.Contains(reqField, numericSID) {
		t.Fatal("协议体不应包含数字 f.sid")
	}

	var sandwich [][][]any
	if err := json.Unmarshal([]byte(reqField), &sandwich); err != nil {
		t.Fatalf("解析 f.req 失败: %v", err)
	}
	if len(sandwich) == 0 || len(sandwich[0]) == 0 || len(sandwich[0][0]) < 2 {
		t.Fatalf("f.req 形态不对: %s", reqField)
	}
	argumentJSON, _ := sandwich[0][0][1].(string)
	var argument []any
	if err := json.Unmarshal([]byte(argumentJSON), &argument); err != nil {
		t.Fatalf("解析 RPC 参数失败: %v", err)
	}
	// argument = [[request], context, [uuid, 2]]
	requests, _ := argument[0].([]any)
	if len(requests) == 0 {
		t.Fatalf("缺少 request: %#v", argument)
	}
	request, _ := requests[0].([]any)
	if len(request) < 8 {
		t.Fatalf("YhhmEf request 长度不够: %#v", request)
	}
	if request[7] != nil {
		t.Fatalf("720p 时协议体 request[7] 应为 null, got %#v", request[7])
	}
	meta, _ := request[4].([]any)
	if len(meta) < 5 {
		t.Fatalf("metadata 形态不对: %#v", request[4])
	}
	sessionID, _ := meta[4].(string)
	if metadataSessionKind(sessionID) != "uuid" {
		t.Fatalf("协议体 metadata 槽位 4 种类 = %q (%q), want uuid", metadataSessionKind(sessionID), sessionID)
	}
	if sessionID != strings.ToUpper(sessionID) {
		t.Fatalf("协议体 metadata 槽位 4 应是大写 UUID, got %q", sessionID)
	}
}
