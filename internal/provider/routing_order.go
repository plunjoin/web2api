// routing_order.go 管理台可配置的账号路由顺序。
//
// 顺序是一个全局账号 ID 列表：供应商之间、供应商内部账号之间都由这个列表
// 的先后决定。请求先走列表里最靠前、且声明了该模型的账号；该账号失败后
// 换下一个，同供应商账号都失败才轮到下一个供应商。没有保存过顺序时保持
// 各引擎原有的轮询 / 智能选号行为。
package provider

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"

	"web2api/internal/config"
	"web2api/internal/engine"
	"web2api/internal/model"
)

// ApplyRoutingOrder 保存路由顺序并立即下发到所有支持排序的引擎。
func (m *Manager) ApplyRoutingOrder(ids []string) error {
	if m.st != nil {
		if err := m.st.SetRoutingAccountOrder(ids); err != nil {
			return err
		}
	}
	m.applyRoutingOrder(ids)
	return nil
}

// ReloadRoutingOrder 从存储重新加载顺序（启动装配、账号增删后调用）。
func (m *Manager) ReloadRoutingOrder() {
	if m.st == nil {
		return
	}
	ids, err := m.st.RoutingAccountOrder()
	if err != nil {
		return
	}
	m.applyRoutingOrder(ids)
}

// RoutingOrder 返回当前生效果的账号顺序（只读快照）。
func (m *Manager) RoutingOrder() []string {
	m.routeMu.RLock()
	defer m.routeMu.RUnlock()
	out := make([]string, len(m.routeIDs))
	copy(out, m.routeIDs)
	return out
}

// applyRoutingOrder 把顺序下发给引擎并缓存供应商优先级。
// 列表里没出现的新账号按创建顺序追加到末尾，避免新增账号抢占既有顺序。
func (m *Manager) applyRoutingOrder(ids []string) {
	clean := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		clean = append(clean, id)
	}

	// 供应商优先级：取该供应商在顺序里最靠前的账号位置；没有账号的供应商
	// 按引擎注册顺序排在已配置的供应商之后。
	engineOf := map[string]string{}
	if m.st != nil {
		if accounts, err := m.st.ListAccounts(); err == nil {
			missing := make([]string, 0, len(accounts))
			for _, acc := range accounts {
				id := strconv.FormatInt(acc.ID, 10)
				engineOf[id] = config.NormalizeEngineName(acc.Engine)
				if len(clean) == 0 {
					continue // 未配置顺序时保持轮询，不把账号追加进列表
				}
				if _, ok := seen[id]; !ok {
					missing = append(missing, id)
				}
			}
			if len(clean) > 0 {
				// 新账号按创建顺序（自增 ID）追加到末尾。
				sort.Slice(missing, func(i, j int) bool {
					li, _ := strconv.ParseInt(missing[i], 10, 64)
					lj, _ := strconv.ParseInt(missing[j], 10, 64)
					return li < lj
				})
				for _, id := range missing {
					seen[id] = struct{}{}
					clean = append(clean, id)
				}
			}
		}
	}

	rank := map[string]int{}
	for i, id := range clean {
		eng, ok := engineOf[id]
		if !ok {
			continue
		}
		if r, exists := rank[eng]; !exists || i < r {
			rank[eng] = i
		}
	}

	for _, name := range m.engineOrder {
		if orderer, ok := m.engines[name].(engine.AccountOrderer); ok {
			orderer.SetAccountOrder(clean)
		}
	}

	m.routeMu.Lock()
	m.routeIDs = clean
	m.routeSupplier = rank
	m.routeEngine = engineOf
	m.routeMu.Unlock()
}

// engineForAccount 返回账号所属引擎；账号不在当前号池时返回空。
func (m *Manager) engineForAccount(id string) string {
	m.routeMu.RLock()
	defer m.routeMu.RUnlock()
	return m.routeEngine[id]
}

// routingConfigured 管理台是否保存过账号顺序。
func (m *Manager) routingConfigured() bool {
	m.routeMu.RLock()
	defer m.routeMu.RUnlock()
	return len(m.routeIDs) > 0
}

// supplierRank 供应商在顺序里的优先级；未参与配置的供应商排在后面，
// 彼此按引擎注册顺序。
func (m *Manager) supplierRank(name string) int {
	m.routeMu.RLock()
	rank, ok := m.routeSupplier[name]
	m.routeMu.RUnlock()
	if ok {
		return rank
	}
	for i, engName := range m.engineOrder {
		if engName == name {
			return 1<<30 + i
		}
	}
	return 1 << 30
}

// engineCanServeModelNow 引擎当前是否有可用账号能接这个模型。
// 有逐模型可用性的引擎（custom）直接问引擎；其余按目录里的 Available 判断，
// 避免把「目录里有、账号都不可用」的引擎排到前面后白白失败一轮。
func engineCanServeModelNow(eng engine.Engine, modelName string) bool {
	if eng == nil {
		return false
	}
	if checker, ok := eng.(engine.ModelAvailability); ok {
		return checker.HasAvailableModel(modelName)
	}
	name := model.CanonicalModelID(modelName)
	if name == "" {
		return false
	}
	for _, mi := range eng.ListModels() {
		if model.CanonicalModelID(mi.ID) == name {
			return mi.Available
		}
	}
	return false
}

// orderedServeEngines 返回当前可承接该模型的引擎，按配置的供应商顺序排列。
func (m *Manager) orderedServeEngines(modelName string) []engine.Engine {
	var list []engine.Engine
	for _, engName := range m.engineOrder {
		eng, ok := m.engines[engName]
		if !ok || eng == nil || !eng.Ready() {
			continue
		}
		if engineCanServeModelNow(eng, modelName) {
			list = append(list, eng)
		}
	}
	if len(list) < 2 {
		return list
	}
	sort.SliceStable(list, func(i, j int) bool {
		return m.supplierRank(list[i].Name()) < m.supplierRank(list[j].Name())
	})
	return list
}

// explicitChatEngine 配置里点名要走的引擎（routing.engine_models 等）。
// 点名模型不参与跨供应商兜底：配置写的是「就该走它」，失败时返回它自己的错误。
func (m *Manager) explicitChatEngine(name string) (engine.Engine, bool) {
	if len(m.geminiWebModels) > 0 && matchAny(name, m.geminiWebModels) {
		if eng, ok := m.engines["geminiweb"]; ok {
			return eng, true
		}
	}
	if len(m.aiStudioModels) > 0 && matchAny(name, m.aiStudioModels) {
		if eng, ok := m.engines["aistudio"]; ok {
			return eng, true
		}
	}
	if eng, ok := m.matchConfiguredModels(name); ok {
		return eng, true
	}
	return nil, false
}

// chatEnginePlan 返回本次对话按顺序尝试的引擎列表。
// 绝大多数模型可以跨供应商兜底；配置点名的模型保持单一归属。
// 多模态模型按同名路由组排序后同样保留全部候选，首选供应商失败可换下一位。
func (m *Manager) chatEnginePlan(ctx context.Context, req model.ChatRequest) ([]engine.Engine, model.ChatRequest, error) {
	name := model.CanonicalModelID(req.Model)
	probe := isProbeRequest(ctx)
	if !probe && m.modelDisabled(name) {
		return nil, req, engine.NewModelDisabled(req.Model)
	}
	if probe {
		eng, r, err := m.resolveChatEngineCtx(ctx, req)
		if err != nil {
			return nil, r, err
		}
		return []engine.Engine{eng}, r, nil
	}

	// 显式配置：单一归属，不做跨供应商重试。
	// 点名优先于目录：管理员写了「就该走它」，失败时返回它自己的错误。
	if eng, ok := m.explicitChatEngine(name); ok {
		if !eng.Ready() {
			return nil, req, engine.UnavailableError(eng)
		}
		return []engine.Engine{eng}, req, nil
	}

	// 目录命中优先于名字关键词。omni / veo 之类的名字会被判成视频，
	// 但只要有供应商的实时目录里有这个完整 ID、并且当前能接，就按供应商顺序
	// 和路由组打过去（Google API Key 目录里的 omni1.2 不再被死掉的 AI Studio 拦下）。
	// 上游拒绝就按上游的错误返回，不再换一家关键词引擎。
	list := m.orderedServeEngines(name)
	if len(list) > 0 {
		return m.applyGroupRouting(name, list), req, nil
	}

	// 没有任何目录认领。视频名字只有能在 chat 里出媒体的引擎就绪时才兜底；
	// 不就绪（零账号的 AI Studio）返回 400，告诉调用方改走 POST /v1/videos，
	// 而不是「没有符合条件的 AI Studio 账户」。
	if kind := m.kindOf(req.Model); model.ChatIncompatibleKind(kind) {
		if mediaEng, ok := m.chatMediaEngine(); ok && mediaEng.Ready() {
			return []engine.Engine{mediaEng}, req, nil
		}
		return nil, req, engine.NewUnsupportedEndpoint(req.Model, kind)
	}

	// 当前没有能接单的引擎。归属要按「谁声明了它」来定，而不是一律丢给
	// aistudio：Flow 声明了 gemini-3.1-flash-image 但账号不可用时，把
	// 请求送给不认识这个模型的 aistudio，报出来的会是与真实原因无关的
	// 错误。resolveChatEngineCtx 按「声明归属」保留归属并返回那家引擎
	// 的真实错误（没有引擎声明时才回落到 aistudio）。多模态模型同样走
	// 这条路径，保留声明的供应商。
	eng, r, err := m.resolveChatEngineCtx(ctx, req)
	if err != nil {
		return nil, r, err
	}
	return []engine.Engine{eng}, r, nil
}

func moveEngineFirst(list []engine.Engine, target engine.Engine) []engine.Engine {
	for i, eng := range list {
		if eng == target {
			copy(list[1:i+1], list[:i])
			list[0] = target
			return list
		}
	}
	return list
}

// shouldFailover 失败是否值得换下一个供应商。业务语义错误（模型不存在、
// 已下架、端点不匹配）换一家也一样，直接返回；其余按「这家不通换下家」处理。
func shouldFailover(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if ctx.Err() != nil {
		return false
	}
	switch {
	case engine.IsModelNotFound(err), engine.IsModelDisabled(err),
		engine.IsUnsupportedEndpoint(err), engine.IsToolsNotSupported(err):
		return false
	}
	// 参数问题（引擎已明确判定请求无效）换供应商也一样失败。
	if errors.Is(err, engine.ErrInvalidRequest) {
		return false
	}
	// 参数/格式类 4xx 是「这次请求」的问题，换供应商也一样。
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "http 400") || strings.Contains(msg, "http 422") {
		return false
	}
	return true
}

// streamGate 记录本次流式请求是否已经向客户端写过增量。
// 已经写出内容后不能再换供应商，否则客户端会收到两份拼接的回复。
type streamGate struct {
	inner model.StreamSink
	wrote atomic.Bool
}

func (g *streamGate) Text(delta string) error {
	g.wrote.Store(true)
	return g.inner.Text(delta)
}

func (g *streamGate) ToolCall(delta model.ToolCallDelta) error {
	g.wrote.Store(true)
	return g.inner.ToolCall(delta)
}

// Reasoning 思考增量也算已经写出，避免换供应商后把两段思考拼到一起。
// 内层没有实现 ReasoningSink 时只记「已写出」，增量本身丢弃。
func (g *streamGate) Reasoning(delta string) error {
	if delta != "" {
		g.wrote.Store(true)
	}
	if r, ok := g.inner.(model.ReasoningSink); ok {
		return r.Reasoning(delta)
	}
	return nil
}

func (g *streamGate) Wrote() bool { return g.wrote.Load() }

// 保证 streamGate 满足 model.StreamSink。
var _ model.StreamSink = (*streamGate)(nil)
