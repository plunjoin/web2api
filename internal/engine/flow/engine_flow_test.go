package flow

import (
	"encoding/json"
	"testing"

	"web2api/internal/config"
)

func TestParseVideoOperationID(t *testing.T) {
	const (
		op1   = "11111111-1111-4111-8111-111111111111"
		op2   = "22222222-2222-4222-8222-222222222222"
		op3   = "33333333-3333-4333-8333-333333333333"
		media = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
		proj  = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeee1"
	)
	cases := []struct {
		name    string
		payload string
		want    string
	}{
		{name: "shallow records", payload: `[["11111111-1111-4111-8111-111111111111","project-1","aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"],["op-456"]]`, want: op1},
		// omni 的提交响应把记录多包一层，只看最浅一层会报「没有 operation ID」。
		{name: "extra wrapped record", payload: `[[["22222222-2222-4222-8222-222222222222","project-2","aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"]]]`, want: op2},
		{name: "wrapped in object slot", payload: `{"result":[[null,[["33333333-3333-4333-8333-333333333333","project-3","aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"]]]]}`, want: op3},
		{name: "no record", payload: `[null,{"status":"ok"}]`, want: ""},
		// 2026-12-03 隔离环境 8s lite 实测：提交已成功（HTTP 202），但解析把
		// 提示词标题 "Red apple on wooden table" 当成了 operation ID。
		// 上游原文未落盘，这里按当时网关存下的标题与任务记录形状复现：
		// 标题数组出现在真正的 [uuid, projectID, mediaUUID] 之前。
		{
			name:    "title must not be used as operation id",
			payload: `[["Red apple on wooden table","en",["a red apple on a wooden table"]],["11111111-1111-4111-8111-111111111111","aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeee1","aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",null,"MEDIA_GENERATION_STATUS_ACTIVE"]]`,
			want:    op1,
		},
		{name: "title only is not an operation", payload: `[["Red apple on wooden table","en",["a red apple on a wooden table"]]]`, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseVideoOperationID(json.RawMessage(tc.payload)); got != tc.want {
				t.Fatalf("parseVideoOperationID() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseVideoStatus(t *testing.T) {
	tests := []struct {
		name      string
		payload   string
		wantDone  bool
		wantMedia string
		wantErr   bool
	}{
		{
			name:     "in progress",
			payload:  `[["op-1","project-1","IN_PROGRESS"]]`,
			wantDone: false,
		},
		{
			name:      "completed",
			payload:   `[["op-1","project-1","DONE","media-1/"]]`,
			wantDone:  true,
			wantMedia: "media-1",
		},
		{
			name:      "upstream successful status without explicit media id",
			payload:   `[["op-1","project-1","MEDIA_GENERATION_STATUS_SUCCESSFUL"]]`,
			wantDone:  true,
			wantMedia: "op-1",
		},
		{
			name:      "completed with nested video url and no media id",
			payload:   `[["op-1","project-1","MEDIA_GENERATION_STATUS_SUCCESSFUL",null,{"metadata":{"video":{"fifeUrl":"https://flow-content.google.com/video/media-2/file"}}}]]`,
			wantDone:  true,
			wantMedia: "media-2",
		},
		{
			name:     "failed",
			payload:  `[["op-1","project-1","FAILED"]]`,
			wantDone: true,
		},
		{
			name:    "missing operation",
			payload: `[["op-2","project-1","DONE","media-1"]]`,
			wantErr: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			status, err := parseVideoStatus(json.RawMessage(test.payload), "op-1")
			if test.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("parseVideoStatus() error = %v", err)
			}
			if status.Done != test.wantDone || status.MediaID != test.wantMedia {
				t.Fatalf("status = %+v, want done=%v media=%q", status, test.wantDone, test.wantMedia)
			}
		})
	}
}

func TestAddAccountReady(t *testing.T) {
	engine := New(config.FlowConfig{}, nil)
	creds := Credentials{Cookies: "OSID=session; SID=account"}
	if err := engine.AddAccount("1", "主号", creds); err != nil {
		t.Fatalf("AddAccount() error = %v", err)
	}
	states := engine.AccountStates()
	if len(states) != 1 {
		t.Fatalf("AccountStates() = %d 条, want 1", len(states))
	}
	if !states[0].Ready || states[0].Status != "ok" {
		t.Fatalf("新账号状态 = ready %v status %q, want ready 且 ok", states[0].Ready, states[0].Status)
	}
	if !engine.Ready() {
		t.Fatal("有可用账号时引擎未就绪")
	}

	if err := engine.ReplaceCredentials("1", Credentials{Cookies: "__Secure-OSID=session; HSID=account", ProjectID: "project-1"}); err != nil {
		t.Fatalf("ReplaceCredentials() error = %v", err)
	}
	states = engine.AccountStates()
	if !states[0].Ready || states[0].Status != "ok" {
		t.Fatalf("更新凭据后状态 = ready %v status %q, want ready 且 ok", states[0].Ready, states[0].Status)
	}
}
