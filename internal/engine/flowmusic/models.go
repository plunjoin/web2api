package flowmusic

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"web2api/internal/model"
)

// catalogModel 对外模型 ID ↔ 上游 selected_model（/__api/models 的 public_name）。
type catalogModel struct {
	ID          string
	PublicName  string
	Description string
	IsDefault   bool
}

// builtinModels 内置兜底目录（2026-12 实测 /__api/models 只有这两个）。
var builtinModels = []catalogModel{
	{ID: "flowmusic-lyria-3.5", PublicName: "Lyria 3.5", Description: "Top performing, flagship model", IsDefault: true},
	{ID: "flowmusic-lyria-3-pro", PublicName: "Lyria 3 Pro", Description: "Legacy model"},
}

const catalogTTL = 30 * time.Minute

var nonSlug = regexp.MustCompile(`[^a-z0-9.]+`)

// ModelIDFor public_name → 对外 ID：flowmusic- + 小写、空白换成 -（"Lyria 3 Pro" → flowmusic-lyria-3-pro）。
func ModelIDFor(publicName string) string {
	s := strings.ToLower(strings.TrimSpace(publicName))
	s = strings.Trim(nonSlug.ReplaceAllString(s, "-"), "-")
	if s == "" {
		return ""
	}
	return "flowmusic-" + s
}

func (e *Engine) models() []catalogModel {
	e.catalogMu.RLock()
	defer e.catalogMu.RUnlock()
	if len(e.catalog) > 0 {
		out := make([]catalogModel, len(e.catalog))
		copy(out, e.catalog)
		return out
	}
	return builtinModels
}

// selectedModel 对外 ID → 上游 public_name。未知 ID 返回 false。
func (e *Engine) selectedModel(id string) (string, bool) {
	id = model.CanonicalModelID(id)
	for _, m := range e.models() {
		if strings.EqualFold(m.ID, id) {
			return m.PublicName, true
		}
	}
	// 内置 ID 永远可用：动态目录短暂缺项时不让请求失败。
	for _, m := range builtinModels {
		if strings.EqualFold(m.ID, id) {
			return m.PublicName, true
		}
	}
	return "", false
}

// HasModel 声明归属（含内置 ID）。
func (e *Engine) HasModel(id string) bool {
	_, ok := e.selectedModel(id)
	return ok
}

// ListModels 模型目录（kind=music）。
func (e *Engine) ListModels() []model.ModelInfo {
	available := e.Ready()
	list := e.models()
	out := make([]model.ModelInfo, 0, len(list))
	for _, m := range list {
		out = append(out, model.ModelInfo{
			ID:          m.ID,
			Object:      "model",
			DisplayName: "Flow Music " + m.PublicName,
			Available:   available,
			Engine:      e.name,
			Kind:        model.KindMusic,
		})
	}
	return out
}

// RefreshCatalog 向 /__api/models 拉一次目录并缓存（管理台「获取模型」）。
func (e *Engine) RefreshCatalog(ctx context.Context) ([]model.ModelInfo, error) {
	if !e.hasEnabledAccount() {
		return nil, errors.New("flowmusic 没有可用账号，无法获取模型")
	}
	if err := e.fetchCatalog(ctx); err != nil {
		return nil, err
	}
	return e.ListModels(), nil
}

// maybeRefreshCatalog 目录过期时用当前账号顺手刷新（失败不影响生成）。
func (e *Engine) maybeRefreshCatalog(ctx context.Context, acc *account) {
	e.catalogMu.RLock()
	fresh := time.Since(e.catalogAt) < catalogTTL
	e.catalogMu.RUnlock()
	if fresh {
		return
	}
	_ = e.fetchCatalogWith(ctx, acc)
}

func (e *Engine) fetchCatalog(ctx context.Context) error {
	var lastErr error
	for _, acc := range e.candidates(ctx) {
		if err := e.fetchCatalogWith(ctx, acc); err != nil {
			lastErr = err
			continue
		}
		return nil
	}
	if lastErr == nil {
		lastErr = errors.New("flowmusic 没有可用账号")
	}
	return lastErr
}

func (e *Engine) fetchCatalogWith(ctx context.Context, acc *account) error {
	var out struct {
		Models []struct {
			PublicName  string `json:"public_name"`
			Description string `json:"description"`
			IsDefault   bool   `json:"is_default"`
		} `json:"models"`
	}
	if err := e.getJSON(ctx, acc, http.MethodGet, "/__api/models", nil, &out); err != nil {
		return err
	}
	var list []catalogModel
	seen := map[string]bool{}
	for _, m := range out.Models {
		id := ModelIDFor(m.PublicName)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		list = append(list, catalogModel{ID: id, PublicName: strings.TrimSpace(m.PublicName), Description: m.Description, IsDefault: m.IsDefault})
	}
	e.catalogMu.Lock()
	defer e.catalogMu.Unlock()
	e.catalogAt = time.Now()
	if len(list) > 0 {
		e.catalog = list
	}
	return nil
}
