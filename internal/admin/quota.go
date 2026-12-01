package admin

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"web2api/internal/engine"
	"web2api/internal/engine/custom"
	"web2api/internal/model"
	providerpkg "web2api/internal/provider"
	"web2api/internal/store"
	"web2api/internal/version"
)

// KeyOptions 创建/修改 Key 时可选的额度与倍率字段。
type KeyOptions struct {
	Name       *string  `json:"name"`
	Enabled    *bool    `json:"enabled"`
	CostLimit  *int64   `json:"cost_limit"`
	Multiplier *float64 `json:"multiplier"`
	ResetUsage bool     `json:"reset_usage"`
	// ExpiresAt Unix 秒；0 清除过期时间。
	ExpiresAt     *int64    `json:"expires_at"`
	AllowedModels *[]string `json:"allowed_models"`
	RPMLimit      *int64    `json:"rpm_limit"`
}

func (o KeyOptions) update() store.KeyUpdate {
	return store.KeyUpdate{Name: o.Name, Enabled: o.Enabled, CostLimit: o.CostLimit, Multiplier: o.Multiplier, ResetUsage: o.ResetUsage,
		ExpiresAt: o.ExpiresAt, AllowedModels: o.AllowedModels, RPMLimit: o.RPMLimit}
}

func (o KeyOptions) validate() error {
	if o.CostLimit != nil && *o.CostLimit < 0 {
		return errors.New("cost_limit 不能为负数（0 表示不限）")
	}
	if o.Multiplier != nil {
		if err := store.ValidateMultiplier(*o.Multiplier); err != nil {
			return err
		}
	}
	if o.ExpiresAt != nil && *o.ExpiresAt < 0 {
		return errors.New("expires_at 不能为负数（0 表示永不过期）")
	}
	if o.RPMLimit != nil && (*o.RPMLimit < 0 || *o.RPMLimit > 1_000_000) {
		return errors.New("rpm_limit 必须在 0 到 1000000 之间（0 表示不单独限制）")
	}
	if o.Name != nil && len(*o.Name) > 200 {
		return errors.New("name 最长 200 字节")
	}
	return nil
}

func storeError(w http.ResponseWriter, err error) {
	status := http.StatusBadRequest
	switch {
	case errors.Is(err, store.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, store.ErrCodeRedeemed), errors.Is(err, store.ErrEmailTaken):
		status = http.StatusConflict
	}
	writeJSON(w, status, map[string]any{"error": err.Error()})
}

// usageWindow 解析 ?days=（1-90，默认 7）。
func usageWindow(r *http.Request) (int, int64) {
	days := 7
	if v := r.URL.Query().Get("days"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 90 {
			days = n
		}
	}
	return days, time.Now().AddDate(0, 0, -days).Unix()
}

func usageFilter(r *http.Request) (store.UsageFilter, int) {
	days, since := usageWindow(r)
	q := r.URL.Query()
	filter := store.UsageFilter{Since: since, Model: strings.TrimSpace(q.Get("model"))}
	filter.KeyID, _ = strconv.ParseInt(q.Get("key_id"), 10, 64)
	filter.UserID, _ = strconv.ParseInt(q.Get("user_id"), 10, 64)
	filter.Limit, _ = strconv.Atoi(q.Get("limit"))
	filter.Offset, _ = strconv.Atoi(q.Get("offset"))
	return filter, days
}

// handleUsageRecords 逐请求用量明细：GET /admin/api/usage/records?days&key_id&model&limit&offset
func (a *API) handleUsageRecords(w http.ResponseWriter, r *http.Request) {
	filter, days := usageFilter(r)
	records, total, err := a.st.ListUsageRecords(filter)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	limit := filter.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"days": days, "total": total, "limit": limit, "offset": filter.Offset,
		"records": usageRecordsWithDisplay(records, a.modelDisplayNames()),
	})
}

// handleListMultipliers GET /admin/api/multipliers
func (a *API) handleListMultipliers(w http.ResponseWriter, r *http.Request) {
	items, err := a.st.ListModelMultipliers()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	groups, err := a.st.ListGroupMultipliers()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	defaultMultiplier, _ := a.st.ModelMultiplierFor(store.DefaultModelKey)
	models := []string{}
	seen := map[string]bool{}
	if a.mgr != nil {
		for _, m := range a.mgr.ListModels() {
			if m.ID != "" && !seen[m.ID] {
				seen[m.ID] = true
				models = append(models, m.ID)
			}
		}
	}
	sort.Strings(models)
	writeJSON(w, http.StatusOK, map[string]any{
		"multipliers":        items,
		"groups":             groups,
		"default_multiplier": defaultMultiplier,
		"models":             models,
		"formula":            "cost_micros = ceil((未缓存输入 × 输入单价 + 缓存输入 × 缓存单价 + 输出 × 输出单价) × 模型倍率 × Key 倍率 × 用户倍率)，单价单位：元/百万 Token",
	})
}

// handlePutGroupMultiplier PUT /admin/api/multipliers/group {group, multiplier}
func (a *API) handlePutGroupMultiplier(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Group      string   `json:"group"`
		Multiplier *float64 `json:"multiplier"`
	}
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if req.Multiplier == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "multiplier 必填"})
		return
	}
	item, err := a.st.SetGroupMultiplier(req.Group, *req.Multiplier)
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"group": item})
}

// handleDeleteGroupMultiplier DELETE /admin/api/multipliers/group/{group}
func (a *API) handleDeleteGroupMultiplier(w http.ResponseWriter, r *http.Request) {
	if err := a.st.DeleteGroupMultiplier(r.PathValue("group")); err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handlePutMultiplier PUT /admin/api/multipliers {model, multiplier}；model="*" 为默认倍率。
func (a *API) handlePutMultiplier(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model      string   `json:"model"`
		Multiplier *float64 `json:"multiplier"`
	}
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if req.Multiplier == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "multiplier 必填"})
		return
	}
	item, err := a.st.SetModelMultiplier(req.Model, *req.Multiplier)
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"multiplier": item})
}

// handleDeleteMultiplier DELETE /admin/api/multipliers/{model}
func (a *API) handleDeleteMultiplier(w http.ResponseWriter, r *http.Request) {
	if err := a.st.DeleteModelMultiplier(r.PathValue("model")); err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleRegenerateKey POST /admin/api/keys/{id}/regenerate：换发新密钥，旧密钥立即失效，其余设置保留。
func (a *API) handleRegenerateKey(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "无效 ID"})
		return
	}
	key, err := a.st.RegenerateKey(id)
	if err != nil {
		storeError(w, err)
		return
	}
	setAudit(r, "key:"+strconv.FormatInt(id, 10)+" "+key.Name, "重新生成 API Key（旧密钥已失效）")
	writeJSON(w, http.StatusOK, map[string]any{"key": key})
}

// handleUsageTimeseries GET /admin/api/usage/timeseries?days&key_id&model
// days=1 按小时分桶，其余按本地自然日分桶。
func (a *API) handleUsageTimeseries(w http.ResponseWriter, r *http.Request) {
	filter, days := usageFilter(r)
	now := time.Now()
	_, offset := now.Zone()
	bucket, label := int64(86400), "day"
	if days <= 1 {
		bucket, label = 3600, "hour"
	}
	points, err := a.st.UsageTimeseries(filter, bucket, int64(offset), now.Unix())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"days": days, "bucket": label, "bucket_seconds": bucket, "points": points})
}

// handleUsageExport GET /admin/api/usage/export.csv?days&key_id&model：导出逐请求明细（最多 100000 行，Key 脱敏）。
func (a *API) handleUsageExport(w http.ResponseWriter, r *http.Request) {
	filter, days := usageFilter(r)
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="web2api-usage-%dd-%s.csv"`, days, time.Now().Format("20060102-150405")))
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte("\xEF\xBB\xBF")) // UTF-8 BOM，便于 Excel 正确识别中文
	out := csv.NewWriter(w)
	_ = out.Write([]string{"id", "time", "key_id", "key_name", "key_masked", "engine", "model", "actual_model", "endpoint", "stream", "success",
		"status_code", "client", "client_ip", "account_id", "account_label", "provider",
		"prompt_tokens", "cached_tokens", "completion_tokens", "total_tokens", "usage_source", "model_multiplier", "key_multiplier", "multiplier",
		"cost_micros", "ttft_ms", "latency_ms", "error"})
	const pageSize = 500
	for offset, written := 0, 0; written < 100000; offset += pageSize {
		filter.Limit, filter.Offset = pageSize, offset
		records, _, err := a.st.ListUsageRecords(filter)
		if err != nil || len(records) == 0 {
			break
		}
		for _, rec := range records {
			source := "upstream"
			if rec.Estimated {
				source = "estimated"
			}
			_ = out.Write([]string{
				strconv.FormatInt(rec.ID, 10), time.Unix(rec.TS, 0).Format(time.RFC3339), strconv.FormatInt(rec.KeyID, 10), rec.KeyName,
				rec.KeyMasked, rec.Engine, rec.Model, rec.ActualModel, rec.Endpoint, strconv.FormatBool(rec.Stream), strconv.FormatBool(rec.Success),
				strconv.FormatInt(rec.StatusCode, 10), rec.Client, rec.ClientIP, strconv.FormatInt(rec.AccountID, 10), rec.AccountLabel, rec.Provider,
				strconv.FormatInt(rec.PromptTokens, 10), strconv.FormatInt(rec.CachedTokens, 10), strconv.FormatInt(rec.CompletionTokens, 10), strconv.FormatInt(rec.TotalTokens, 10),
				source, strconv.FormatFloat(rec.ModelMultiplier, 'f', -1, 64), strconv.FormatFloat(rec.KeyMultiplier, 'f', -1, 64),
				strconv.FormatFloat(rec.Multiplier, 'f', -1, 64), strconv.FormatInt(rec.CostMicros, 10),
				strconv.FormatInt(rec.TTFTMs, 10), strconv.FormatInt(rec.LatencyMs, 10), rec.Error,
			})
			written++
		}
		if len(records) < pageSize {
			break
		}
	}
	out.Flush()
}

// handleRefreshModels POST /admin/api/models/refresh：向每个供应商重新拉取模型
// 目录，成功的供应商用新列表整表替换已保存的快照；失败的保留上次快照。
func (a *API) handleRefreshModels(w http.ResponseWriter, r *http.Request) {
	if a.mgr == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "引擎未初始化"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	type engineResult struct {
		Engine string `json:"engine"`
		Models int    `json:"models"`
		New    int    `json:"new"`
		Saved  bool   `json:"saved"`
		Error  string `json:"error,omitempty"`
	}
	// 各供应商同时拉取：慢的上游只拖慢自己，不挡住别的供应商。
	var (
		mu      sync.Mutex
		wg      sync.WaitGroup
		results []engineResult
		total   int
	)
	for name, eng := range a.mgr.Engines() {
		if _, ok := eng.(engine.CatalogRefresher); !ok {
			continue
		}
		wg.Add(1)
		go func(name string, eng engine.Engine) {
			defer wg.Done()
			// 第三方 Key 不是一个供应商：每个上游地址单独拉取、单独保存快照。
			// 慢的地址只拖慢自己，失败的地址保留上次快照。
			if ce, ok := eng.(*custom.Engine); ok {
				_ = a.st.DeleteEngineCatalog("custom")
				var inner sync.WaitGroup
				for _, base := range ce.ProviderBaseURLs() {
					inner.Add(1)
					go func(base string) {
						defer inner.Done()
						res := engineResult{Engine: "custom|" + base}
						got, err := ce.RefreshProviderCatalog(ctx, base)
						if err != nil {
							res.Error = err.Error()
							a.logger.Printf("[models] 供应商 %s 获取模型失败: %v", base, err)
						} else if catalog := a.catalogFromModelsDeclared(got); true {
							added, saveErr := a.st.ReplaceEngineCatalog(res.Engine, catalog)
							if saveErr != nil {
								res.Error = saveErr.Error()
							} else {
								res.Models = len(catalog)
								res.New = added
								res.Saved = true
							}
						}
						mu.Lock()
						results = append(results, res)
						if res.Saved {
							total += res.Models
						}
						mu.Unlock()
					}(base)
				}
				inner.Wait()
				return
			}
			res := engineResult{Engine: name}
			refresher, ok := eng.(engine.CatalogRefresher)
			if !ok {
				return
			}
			got, err := refresher.RefreshCatalog(ctx)
			if err != nil {
				res.Error = err.Error()
				a.logger.Printf("[models] 供应商 %s 获取模型失败: %v", name, err)
			} else if catalog := a.catalogFromModelsDeclared(got); true {
				added, saveErr := a.st.ReplaceEngineCatalog(name, catalog)
				if saveErr != nil {
					res.Error = saveErr.Error()
				} else {
					res.Models = len(catalog)
					res.New = added
					res.Saved = true
				}
			}
			mu.Lock()
			results = append(results, res)
			if res.Saved {
				total += res.Models
			}
			mu.Unlock()
		}(name, eng)
	}
	wg.Wait()
	sort.Slice(results, func(i, j int) bool { return results[i].Engine < results[j].Engine })
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "total": total, "engines": results})
}

// handleRefreshEngineModels POST /admin/api/engines/{engine}/models/refresh：
// 只向一个供应商拉取模型目录并整表替换它自己的快照，不影响其他供应商。
// 第三方 Key 不是一个供应商：body 里带 provider（上游 base_url）时只拉该地址的账号，
// 快照单独存为 "custom|<base_url>"。
func (a *API) handleRefreshEngineModels(w http.ResponseWriter, r *http.Request) {
	if a.mgr == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "引擎未初始化"})
		return
	}
	name := strings.TrimSpace(r.PathValue("engine"))
	var req struct {
		Provider string `json:"provider"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	provider := strings.TrimSpace(req.Provider)

	eng, ok := a.mgr.Engines()[name]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "供应商 " + name + " 未启用"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()

	var got []model.ModelInfo
	var err error
	if name == "custom" && provider != "" {
		ce, ok := eng.(*custom.Engine)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "供应商 " + name + " 不支持获取模型"})
			return
		}
		got, err = ce.RefreshProviderCatalog(ctx, provider)
	} else {
		refresher, ok := eng.(engine.CatalogRefresher)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "供应商 " + name + " 不支持获取模型"})
			return
		}
		got, err = refresher.RefreshCatalog(ctx)
	}
	if err != nil {
		a.logger.Printf("[models] 供应商 %s 获取模型失败: %v", name, err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error(), "engine": name})
		return
	}
	grouped := groupCatalog(name, a.catalogFromModelsDeclared(got))
	if name == "custom" {
		// 整包 "custom" 快照是按上游地址分桶前的旧键：单供应商刷新时清掉它，
		// 避免模型页把同一个模型同时标成「第三方 Key」和具体供应商；全量刷新
		// 若这次没拉到任何模型，也靠这次删除清空旧快照。
		_ = a.st.DeleteEngineCatalog("custom")
	}
	total, added := 0, 0
	for key, list := range grouped {
		n, saveErr := a.st.ReplaceEngineCatalog(key, list)
		if saveErr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": saveErr.Error()})
			return
		}
		total += len(list)
		added += n
	}
	key := name
	if len(grouped) == 1 {
		for k := range grouped {
			key = k
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "engine": key, "models": total, "new": added})
}

func catalogFromModels(models []model.ModelInfo) []store.CatalogModel {
	out := make([]store.CatalogModel, 0, len(models))
	for _, m := range models {
		out = append(out, store.CatalogModel{
			Engine: m.Engine, Model: model.PublicModelID(m.ID), DisplayName: m.DisplayName, Kind: m.Kind, Free: m.Free,
		})
	}
	return out
}

// catalogFromModelsDeclared 同 catalogFromModels，但把管理员声明过的用途写进快照。
//
// 引擎目录里的 kind 是按模型名猜出来的：第三方供应商的视频模型（sora、kling 之类）
// 名字里没有 veo/video/omni，猜出来是「对话」。快照是跨重启的持久记录，
// 存猜的用途等于把误判固化下来——声明过的模型存管理员认定的用途。
func (a *API) catalogFromModelsDeclared(models []model.ModelInfo) []store.CatalogModel {
	out := catalogFromModels(models)
	if a.mgr == nil {
		return out
	}
	for i := range out {
		if declared := a.mgr.DeclaredKind(out[i].Model); declared != "" {
			out[i].Kind = declared
		}
	}
	return out
}

// groupCatalog 把一次拉取的结果按快照键分组。第三方 Key 的模型自带上游地址
// （Engine 形如 "custom|<base_url>"），每个地址单独成组；其余引擎整组归到引擎名下。
func groupCatalog(engineName string, models []store.CatalogModel) map[string][]store.CatalogModel {
	out := map[string][]store.CatalogModel{}
	for _, item := range models {
		key := engineName
		if engineName == "custom" && strings.HasPrefix(item.Engine, "custom|") {
			key = item.Engine
		}
		out[key] = append(out[key], item)
	}
	return out
}

// handleModels GET /admin/api/models：读已保存的模型快照（含不可用），附带生效倍率与
// 检查状态。还没点过「获取模型」时快照为空，页面上提示去获取，而不是展示引擎写死
// 的默认目录。
func (a *API) handleModels(w http.ResponseWriter, r *http.Request) {
	type modelView struct {
		ID              string  `json:"id"`
		DisplayName     string  `json:"display_name,omitempty"`
		Engine          string  `json:"engine,omitempty"`
		Available       bool    `json:"available"`
		Enabled         bool    `json:"enabled"`
		Kind            string  `json:"kind,omitempty"`
		// DeclaredKind 管理员显式声明的用途；为空表示没声明，
		// 前端此时显示的是按名字猜出来的那份。
		DeclaredKind    string  `json:"declared_kind,omitempty"`
		Free            bool    `json:"free,omitempty"`
		Multiplier      float64 `json:"multiplier"`
		LastCheckAt     int64   `json:"last_check_at,omitempty"`
		LastCheckOK     bool    `json:"last_check_ok"`
		LastCheckDetail string  `json:"last_check_detail,omitempty"`
	}
	settings := map[string]store.ModelSetting{}
	if list, err := a.st.ListModelSettings(); err == nil {
		for _, s := range list {
			// 快照里的模型 ID 保留上游原始写法（如 models/gemini-2.5-flash），
			// 上下架设置却按归一化裸名存。按裸名建索引，两种写法才能对上。
			settings[model.CanonicalModelID(s.Model)] = s
		}
	}
	// 只展示当前仍有承接方的供应商：模型快照会跨账号删除保留（方便回加），
	// 但「路由」页不该再列出已经没有任何账号、引擎也没就绪的供应商的模型。
	// 引擎未初始化（测试或降级启动）时照常展示快照。
	active := a.activeProviders()
	out := []modelView{}
	var fetchedAt int64
	if catalog, err := a.st.CatalogModels(); err == nil {
		for _, m := range catalog {
			if active != nil {
				if _, ok := active[m.Engine]; !ok {
					continue
				}
			}
			// 第三方供应商的模型快照是账号并集：某个账号停用后，只由它声明的
			// 模型也不该继续出现在路由页（重新启用账号后会自动回来）。
			if a.mgr != nil && !a.mgr.ProviderServesModel(m.Engine, m.Model) {
				continue
			}
			if m.FetchedAt > fetchedAt {
				fetchedAt = m.FetchedAt
			}
			multiplier, _ := a.st.ModelMultiplierFor(m.Model)
			view := modelView{
				ID: model.PublicModelID(m.Model), DisplayName: m.DisplayName, Engine: m.Engine,
				Available: true, Enabled: true, Kind: m.Kind, Free: m.Free, Multiplier: multiplier,
			}
			if !hasDistinctModelDisplayName(m.Model, view.DisplayName) {
				if name := modelDisplayName(a.modelDisplayNames(), m.Model); name != "" {
					view.DisplayName = name
				} else {
					view.DisplayName = ""
				}
			}
			if s, ok := settings[model.CanonicalModelID(m.Model)]; ok {
				view.Enabled = s.Enabled
				view.LastCheckAt = s.LastCheckAt
				view.LastCheckOK = s.LastCheckOK
				view.LastCheckDetail = s.LastCheckDetail
				view.DeclaredKind = model.NormalizeKind(s.Kind)
			}
			out = append(out, view)
		}
	}
	// 已单独设置过上下架/检查、但不在已保存快照中的模型：只有实时目录里仍有
	// 引擎声明它时才展示，并按该引擎归组（找不到归属的孤儿一律不展示）。
	// 历史上检查过的模型（旧目录版本、已下线的别名等）会在 model_settings 里
	// 留下大量死记录；全部塞进「未归类」组会让路由页出现一个 40 多个模型的
	// 假供应商组，且点检查只会得到与真实归属无关的错误。记录保留在库里：
	// 模型若回归目录，原来的上下架开关与检查历史仍然生效。
	// 去重同样按归一化裸名：否则 models/xxx 是快照行、xxx 是设置行，会重复展示。
	seen := map[string]struct{}{}
	for _, m := range out {
		seen[model.CanonicalModelID(m.ID)] = struct{}{}
	}
	orphanKeys := make([]string, 0, len(settings))
	for key := range settings {
		if _, ok := seen[key]; !ok {
			orphanKeys = append(orphanKeys, key)
		}
	}
	if len(orphanKeys) > 0 {
		// 只有真存在「设置行不在快照里」时才扫实时目录（常见情况下没有孤儿）。
		liveEngine := map[string]string{}
		liveAvailable := map[string]bool{}
		liveDisplay := a.modelDisplayNames()
		if a.mgr != nil {
			for _, mi := range a.mgr.ListAllModels() {
				key := model.CanonicalModelID(mi.ID)
				if key == "" {
					continue
				}
				if _, ok := liveEngine[key]; ok {
					continue // 引擎注册顺序优先，与公开目录的合并规则一致
				}
				liveEngine[key] = mi.Engine
				liveAvailable[key] = mi.Available
			}
		}
		for _, key := range orphanKeys {
			eng, live := liveEngine[key]
			if !live {
				continue // 所有引擎都不再声明：死记录，不展示
			}
			if active != nil {
				if _, ok := active[eng]; !ok {
					continue // 引擎/供应商当前没有账号：不展示
				}
			}
			s := settings[key]
			multiplier, _ := a.st.ModelMultiplierFor(s.Model)
			out = append(out, modelView{
				ID: s.Model, DisplayName: modelDisplayName(liveDisplay, s.Model), Engine: eng,
				Available: liveAvailable[key], Enabled: s.Enabled, Multiplier: multiplier,
				Kind: model.NormalizeKind(s.Kind),
				LastCheckAt: s.LastCheckAt, LastCheckOK: s.LastCheckOK, LastCheckDetail: s.LastCheckDetail,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	writeJSON(w, http.StatusOK, map[string]any{"models": out, "fetched_at": fetchedAt})
}

// handlePatchModel PATCH /admin/api/models/{model...}：设置模型是否对下游开放，
// 以及显式声明模型用途（kind）。
//
// enabled 与 kind 都是可选的：只传 enabled 就是单纯上下架；只传 kind 就是
// 声明用途（第三方供应商的模型名猜不出用途时靠它纠正）；两个都传就一起改。
func (a *API) handlePatchModel(w http.ResponseWriter, r *http.Request) {
	modelID := strings.TrimSpace(r.PathValue("model"))
	if modelID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "model 不能为空"})
		return
	}
	var req struct {
		Enabled *bool   `json:"enabled"`
		Kind    *string `json:"kind"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "无效 JSON"})
		return
	}
	if req.Enabled == nil && req.Kind == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请提供 enabled 或 kind"})
		return
	}
	if req.Kind != nil {
		// 空串表示取消声明（回到按能力标记与关键词推断），不算非法值；
		// 只有填了非空内容却认不出来的用途才报错。
		if strings.TrimSpace(*req.Kind) != "" && model.NormalizeKind(*req.Kind) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": "kind 不合法（可选：chat、image、video、music、speech、embedding、other；传空字符串取消声明）"})
			return
		}
	}
	setting, err := a.st.ModelSettingFor(modelID)
	if err != nil {
		storeError(w, err)
		return
	}
	if req.Enabled != nil {
		setting, err = a.st.SetModelEnabled(modelID, *req.Enabled)
		if err != nil {
			storeError(w, err)
			return
		}
	}
	if req.Kind != nil {
		setting, err = a.st.SetModelKind(modelID, *req.Kind)
		if err != nil {
			storeError(w, err)
			return
		}
		// 路由层的用途缓存要立刻失效，否则声明要等 TTL 到期才生效。
		if a.mgr != nil {
			a.mgr.ReloadDeclaredKinds()
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "model": setting})
}

// handleBatchModels POST /admin/api/models/batch：批量上下架。
// body: {models: [model...], enabled: bool}；去重后单事务写入，最多 500 个。
func (a *API) handleBatchModels(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Models  []string `json:"models"`
		Enabled *bool    `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "无效 JSON"})
		return
	}
	if req.Enabled == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请提供 enabled"})
		return
	}
	if len(req.Models) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请提供 models"})
		return
	}
	if len(req.Models) > 500 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "单次最多 500 个模型"})
		return
	}
	updated, err := a.st.SetModelsEnabled(req.Models, *req.Enabled)
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "total": updated, "enabled": *req.Enabled})
}

// handleCheckModel POST /admin/api/models/check：探测单个或多个模型。
// body: { model?, models?, engine?, provider?, sync_status? }；sync_status 默认 true（检查通过则开放，
// 失败只记录、不改上下架——临时故障不该把模型永久关掉）。
func (a *API) handleCheckModel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model      string   `json:"model"`
		Models     []string `json:"models"`
		Engine     string   `json:"engine"`
		Provider   string   `json:"provider"`
		SyncStatus *bool    `json:"sync_status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "无效 JSON"})
		return
	}
	ids := make([]string, 0, len(req.Models)+1)
	seen := map[string]struct{}{}
	for _, id := range append(req.Models, req.Model) {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请提供 model 或 models"})
		return
	}
	if a.mgr == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "引擎未就绪"})
		return
	}
	syncStatus := true
	if req.SyncStatus != nil {
		syncStatus = *req.SyncStatus
	}

	results := make([]modelCheckResult, 0, len(ids))
	passed, failed := 0, 0
	for _, modelID := range ids {
		if err := r.Context().Err(); err != nil {
			break
		}
		item := a.probeModel(r.Context(), modelID, syncStatus, req.Engine, req.Provider)
		results = append(results, item)
		if item.OK {
			passed++
		} else {
			failed++
		}
	}
	out := map[string]any{
		"ok":      failed == 0,
		"total":   len(results),
		"passed":  passed,
		"failed":  failed,
		"results": results,
	}
	if len(results) == 1 {
		out["model"] = results[0].Setting
		out["detail"] = results[0].Detail
		if !results[0].OK {
			out["error"] = results[0].Detail
			writeJSON(w, http.StatusBadGateway, out)
			return
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// displayTarget 把空的 engine/provider 显示成 auto，避免日志里出现空引号。
func displayTarget(v string) string {
	if strings.TrimSpace(v) == "" {
		return "auto"
	}
	return v
}

type modelCheckResult struct {
	Model   string             `json:"model"`
	OK      bool               `json:"ok"`
	Detail  string             `json:"detail,omitempty"`
	Enabled bool               `json:"enabled"`
	Setting store.ModelSetting `json:"setting"`
}

func (a *API) probeModel(parent context.Context, modelID string, syncStatus bool, engineName, provider string) modelCheckResult {
	out := modelCheckResult{Model: modelID, Enabled: true}
	ctx, cancel := context.WithTimeout(parent, 90*time.Second)
	defer cancel()
	detail, err := a.mgr.ProbeModelForTarget(ctx, modelID, engineName, provider)
	ok := err == nil
	if err != nil {
		detail = err.Error()
		// 上游模型测试失败必须留痕：批量检查时管理台只看到总失败数，
		// 具体是模型未声明、账号未就绪还是上游报错，需要日志里能查到。
		a.logger.Warnf("[models] 上游模型测试失败 model=%q engine=%q provider=%q kind=%s: %v",
			modelID, displayTarget(engineName), displayTarget(provider), providerpkg.ErrorKind(err), err)
	} else if strings.TrimSpace(detail) == "" {
		detail = "响应正常"
	}
	setting, saveErr := a.st.RecordModelCheck(modelID, ok, detail)
	if saveErr != nil {
		a.logger.Printf("[models] 保存检查结果失败 model=%q: %v", modelID, saveErr)
		// 检查结果没写进去，也不能返回零值 ModelSetting（Enabled=false）：
		// 前端会据此把开关显示成「已下架」，而实际状态根本没变。
		if current, err := a.st.ModelSettingFor(modelID); err == nil {
			setting = current
		}
	}
	// 只有检查通过才同步为开放。失败可能只是上游超时、限流、账号冷却等临时故障，
	// 不能据此下架：一旦下架，探测会被入口拦成「已下架」，一次「批量检查」就能
	// 把全部模型关死，而且再也测不通、无法恢复。失败只记录检查结果，不动开关。
	if syncStatus && ok {
		if synced, err := a.st.SetModelEnabled(modelID, true); err == nil {
			setting = synced
		} else {
			a.logger.Printf("[models] 同步上下架失败 model=%q: %v", modelID, err)
		}
	}
	out.OK = ok
	out.Detail = detail
	out.Enabled = setting.Enabled
	out.Setting = setting
	return out
}

// handleVersion GET /admin/api/version
func (a *API) handleVersion(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, version.Get())
}
