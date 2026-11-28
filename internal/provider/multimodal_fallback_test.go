package provider

import (
	"context"
	"testing"

	"web2api/internal/model"
)

// TestMultimodalModelWithNoReadyOwnerKeepsDeclaredOwner 确认多模态模型在
// 「声明它的引擎暂时没有可用账号」时不会被悄悄改投别的引擎。
//
// 图片模型走 chatEnginePlan 的多模态分支：orderedServeEngines 只收「当前
// 能接单」的引擎，全都不行时如果直接回落到 aistudio，请求就被送给一个根本
// 不认识这个模型的引擎，报出与真实原因无关的错误。正确的做法是回到
// resolveChatEngineCtx：它按「声明归属」给出真实的那家引擎和它的真实错误。
func TestMultimodalModelWithNoReadyOwnerKeepsDeclaredOwner(t *testing.T) {
	flowEng := &fakeEngine{name: "flow", ready: false, models: []string{"gemini-3.1-flash-image"}}
	aiStudio := &fakeEngine{name: "aistudio", ready: true, models: []string{"gemini-2.5-flash"}}
	m := newTestManager(flowEng, aiStudio)

	_, _, err := m.chatEnginePlan(context.Background(), model.ChatRequest{Model: "gemini-3.1-flash-image"})
	if err == nil {
		t.Fatal("没有任何可接单的引擎时应当报错")
	}
	// 不能是「没有任何引擎声明该模型」——flow 的目录里明明有它。
	if got := err.Error(); !contains(got, "flow") {
		t.Errorf("错误应当指出声明该模型的引擎 flow, got %q", got)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}
