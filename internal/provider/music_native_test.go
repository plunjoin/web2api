package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"web2api/internal/engine"
)

type nativeMusicEngine struct {
	*fakeEngine
	served int
}

func (e *nativeMusicEngine) ServeMusicGeneration(_ context.Context, _ string, _ []byte, w engine.PassthroughWriter) error {
	e.served++
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"data":[{"index":0},{"index":1}]}`))
	return nil
}

func TestServeMusicGenerationRoutesToNativeEngine(t *testing.T) {
	fm := &nativeMusicEngine{fakeEngine: &fakeEngine{name: "flowmusic", ready: true, models: []string{"flowmusic-lyria-3.5"}}}
	other := &fakeEngine{name: "custom", ready: true, models: []string{"lyria-3.5"}}
	m := newTestManager(other, fm)
	ctx := context.Background()

	rec := httptest.NewRecorder()
	handled, err := m.ServeMusicGeneration(ctx, "flowmusic-lyria-3.5", "/v1/music/generations", []byte(`{}`), rec)
	if !handled || err != nil || fm.served != 1 || rec.Code != http.StatusOK {
		t.Fatalf("handled=%v err=%v served=%d code=%d", handled, err, fm.served, rec.Code)
	}
	// 非原生引擎的模型不认领，交回原有透传/Chat 回退链路。
	if handled, err := m.ServeMusicGeneration(ctx, "lyria-3.5", "/v1/music/generations", []byte(`{}`), httptest.NewRecorder()); handled || err != nil {
		t.Fatalf("lyria-3.5 不应被原生路径认领: handled=%v err=%v", handled, err)
	}
	// 引擎未就绪：认领但返回不可用，不回退到 Chat（避免重复扣费/误路由）。
	fm.ready = false
	handled, err = m.ServeMusicGeneration(ctx, "flowmusic-lyria-3.5", "/v1/music/generations", []byte(`{}`), httptest.NewRecorder())
	if !handled || err == nil || fm.served != 1 {
		t.Fatalf("未就绪时应返回错误: handled=%v err=%v served=%d", handled, err, fm.served)
	}
}
