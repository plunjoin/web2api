package upstream

import (
	"strings"
	"testing"
)

func TestParseVideoOperationProgressAndFailure(t *testing.T) {
	// 进行中的任务要带上上游给的进度，且不算结束。
	running, err := parseVideoOperation([]byte(`{"id":"v1","status":"in_progress","progress":42,"model":"sora-2"}`))
	if err != nil {
		t.Fatalf("进行中的任务不应报错: %v", err)
	}
	if running.Done || running.Progress != 42 || running.ID != "v1" {
		t.Fatalf("进行中解析 = %+v, want progress 42 且未结束", running)
	}

	// 失败是任务状态，不是轮询错误：原因写进任务对象，Go error 必须为空，
	// 否则网关会把它写成 502，调用方看不到 status=failed。
	failed, err := parseVideoOperation([]byte(`{"id":"v2","status":"failed","error":{"code":"content_policy","message":"提示词违反内容策略"}}`))
	if err != nil {
		t.Fatalf("失败的任务不应返回 error: %v", err)
	}
	if !failed.Done || failed.File != nil {
		t.Fatalf("失败应为已结束且没有成品: %+v", failed)
	}
	if failed.Error == nil || failed.Error.Code != "content_policy" || !strings.Contains(failed.Error.Message, "内容策略") {
		t.Fatalf("失败原因 = %+v, want code=content_policy", failed.Error)
	}

	// 只有 error_message 文本、没有结构化 error 时，code 留空。
	plain, err := parseVideoOperation([]byte(`{"task_id":"v3","state":"error","error_message":"quota exceeded"}`))
	if err != nil {
		t.Fatalf("纯文本失败原因不应返回 error: %v", err)
	}
	if plain.Error == nil || plain.Error.Code != "" || plain.Error.Message != "quota exceeded" {
		t.Fatalf("纯文本失败原因 = %+v", plain.Error)
	}

	// 完成时进度照样带上，并取出成品 URL。
	done, err := parseVideoOperation([]byte(`{"id":"v4","status":"succeeded","progress":100,"video_url":"https://cdn.example/out.mp4"}`))
	if err != nil {
		t.Fatalf("完成的任务不应报错: %v", err)
	}
	if !done.Done || done.Progress != 100 || done.File == nil || done.File.ID != "https://cdn.example/out.mp4" {
		t.Fatalf("完成解析 = %+v", done)
	}
}
