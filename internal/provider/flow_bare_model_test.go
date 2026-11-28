package provider

import "testing"

// flowBareImageIDs Flow 声明的裸名图片模型。
//
// 与 internal/engine/flow 的目录保持一致（那边有单测守着目录本身）。
var flowBareImageIDs = []string{
	"gemini-3.1-flash-image",
	"gemini-3.1-flash-lite-image",
}

// TestFlowBareImageModelOutranksCustom 确认裸名图片模型判给 Flow 而不是 custom。
//
// 裸名（gemini-3.1-flash-image / gemini-3.1-flash-lite-image）在第三方 Key
// 目录里也有，custom 抢到就会把请求发给那条连不通的上游——表现是请求挂住、
// 没有日志、最后才报错。Flow 排在 custom 之前注册，且自己声明了裸名，
// 路由必须落到 Flow。
func TestFlowBareImageModelOutranksCustom(t *testing.T) {
	flowEng := &fakeEngine{name: "flow", ready: true, models: flowBareImageIDs}
	customEng := &fakeEngine{name: "custom", ready: true, models: []string{
		"gemini-3.1-flash-image",
		"gemini-3.1-flash-lite-image",
	}}
	m := newTestManager(flowEng, customEng)

	for _, id := range flowBareImageIDs {
		eng, owned := m.pickEngine(id)
		if eng == nil {
			t.Errorf("%s 没有匹配到引擎", id)
			continue
		}
		if eng.Name() != "flow" {
			t.Errorf("%s 路由到了 %q, want flow", id, eng.Name())
		}
		if !owned {
			t.Errorf("%s 应当是模型专属路由, owned=false", id)
		}
	}
}
