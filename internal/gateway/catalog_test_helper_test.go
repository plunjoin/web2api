package gateway

import (
	"net/http/httptest"
	"testing"

	"web2api/internal/config"
	"web2api/internal/engine/custom"
	"web2api/internal/provider"
)

// newPublicCatalogManager 为 /v1/models 单元测试提供固定模型目录。
// 用不可达的测试服务器保证异步刷新只会回退到手填的静态模型。
func newPublicCatalogManager(t *testing.T) *provider.Manager {
	t.Helper()
	srv := httptest.NewServer(nil)
	defer srv.Close()
	cfg := &config.Config{}
	cfg.Engines.Custom.Enabled = true
	m, err := provider.NewManager(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng := m.Engines()["custom"].(*custom.Engine)
	if err := eng.AddAccount("test", "test", custom.Credentials{
		BaseURL: srv.URL,
		APIKey:  "test",
		Models: []string{
			"gemini-3.1-flash-lite-image",
			"gemini-nano-banana-2.1",
			"hidden-model",
		},
	}); err != nil {
		t.Fatal(err)
	}
	return m
}
