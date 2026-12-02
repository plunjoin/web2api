package aistudio

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"web2api/internal/config"
	"web2api/internal/engine"
	"web2api/internal/model"
)

// NativeEngine AI Studio 原生模式：内置纯 Go 逆向（AI Studio 私有协议 + WAA go 后端）。
// 组装链：AccountStore → AccountPool → 固定出口头 → MakerSuiteHTTPTransport
// → 每账号懒启动 WAA Go Worker → WorkerProtectedTransport → Client → PooledService
type NativeEngine struct {
	name string
	cfg  config.EngineBConfig

	store     *AccountStore
	rootDir   string // 新账号创建根目录（auth_states 首路径）
	accounts  []*Account
	pool      *AccountPool
	headers   *nativeHeaderProvider
	transport *MakerSuiteHTTPTransport
	workers   *nativeWorkerManager
	protected *WorkerProtectedTransport
	client    *Client
	service   *PooledService

	idMu  sync.RWMutex
	idMap map[string]string // 管理层 ID → aistudio 账号 ID（邮箱）

	mu       sync.RWMutex
	models   []Model
	ready    bool
	lastErr  error
	stopCh   chan struct{}
	stopOnce sync.Once

	// 可用账号目录的短 TTL 缓存（ListModels 在路由热路径上被反复调用）。
	declMu     sync.Mutex
	declCache  map[string]bool
	declExpire time.Time
}

// NewNativeAIStudio 构建原生 AI Studio 引擎（不发起网络请求，Init 时才装配）。
func NewNative(cfg config.EngineBConfig) (*NativeEngine, error) {
	if !cfg.Enabled {
		return nil, nil
	}
	if strings.TrimSpace(cfg.AuthStates) == "" {
		cfg.AuthStates = "auth"
	}
	if cfg.PerAccountConcurrency <= 0 {
		cfg.PerAccountConcurrency = 2
	}
	if cfg.InitTimeoutSeconds <= 0 {
		cfg.InitTimeoutSeconds = 120
	}
	if cfg.RequestTimeoutSeconds <= 0 {
		cfg.RequestTimeoutSeconds = 300
	}
	if cfg.RefreshSeconds <= 0 {
		cfg.RefreshSeconds = 300
	}
	if cfg.UpstreamChannels == "" {
		cfg.UpstreamChannels = "playground,build"
	}
	if cfg.RoutingStrategy == "" {
		cfg.RoutingStrategy = "round-robin"
	}
	return &NativeEngine{name: "aistudio", cfg: cfg, stopCh: make(chan struct{}),
		idMap: map[string]string{}}, nil
}

// Init 装配运行时并拉取模型目录。
// 零账号时同样完成装配（空池），保证管理台加号可即时入池。
func (e *NativeEngine) Init(ctx context.Context) error {
	paths := splitAndTrim(e.cfg.AuthStates, ",")
	e.store = NewAccountStore(paths...)
	if len(paths) > 0 {
		e.rootDir = paths[0]
	}
	accounts, err := e.store.Load()
	if err != nil {
		e.setErr(fmt.Errorf("载入 AI Studio 账号失败: %w", err))
		return e.lastErr
	}
	emptyAccounts := len(accounts) == 0
	if emptyAccounts {
		// 空目录不算致命：记录提示，继续构建空池
		e.setErr(errors.New("AI Studio 账号目录为空（auth_states 未找到 storage-state.json，可在管理台添加）"))
		accounts = []*Account{}
	}
	e.accounts = accounts

	e.pool = NewAccountPool(accounts, e.cfg.PerAccountConcurrency)
	e.pool.SetRoutingStrategy(e.cfg.RoutingStrategy)
	e.pool.SetUpstreamChannels(parseChannels(e.cfg.UpstreamChannels))

	e.headers, err = newNativeHeaderProvider(accounts, e.cfg.Proxy)
	if err != nil {
		e.setErr(err)
		return err
	}
	e.transport, err = NewMakerSuiteHTTPTransport(HTTPTransportOptions{
		Pool: e.pool, Signer: NewSigner(), Headers: e.headers, GlobalProxy: e.cfg.Proxy,
	})
	if err != nil {
		e.headers.Close()
		e.setErr(err)
		return err
	}
	e.workers = newNativeWorkerManager(e.pool, e.cfg)
	e.protected, err = NewWorkerProtectedTransport(WorkerProtectedTransportOptions{
		Transport: e.transport, Workers: e.workers, SetupTimeout: time.Duration(e.cfg.InitTimeoutSeconds) * time.Second,
	})
	if err != nil {
		e.headers.Close()
		e.transport.CloseIdleConnections()
		e.setErr(err)
		return err
	}
	requestContext, err := NewPoolRequestContextProvider(e.pool)
	if err != nil {
		e.headers.Close()
		e.transport.CloseIdleConnections()
		e.setErr(err)
		return err
	}
	e.client, err = NewClient(ClientOptions{
		Transport:       e.transport,
		Protected:       e.protected,
		ContextProvider: requestContext,
	})
	if err != nil {
		e.headers.Close()
		e.transport.CloseIdleConnections()
		e.setErr(err)
		return err
	}
	e.service, err = NewPooledService(e.pool, e.client)
	if err != nil {
		e.headers.Close()
		e.transport.CloseIdleConnections()
		e.setErr(err)
		return err
	}

	// 拉取模型目录（失败不阻断启动，后续定时重试）
	e.refreshModels(ctx)

	// 后台模型目录刷新
	go e.modelRefreshLoop()

	e.mu.Lock()
	e.ready = true
	if emptyAccounts {
		e.lastErr = errors.New("AI Studio 账号目录为空（请在管理台添加账号，或检查 auth_states 配置）")
	}
	e.mu.Unlock()
	return nil
}

// refreshModels 拉取并缓存模型目录。
func (e *NativeEngine) refreshModels(ctx context.Context) {
	cctx, cancel := context.WithTimeout(ctx, time.Duration(e.cfg.InitTimeoutSeconds)*time.Second)
	defer cancel()
	models, err := e.service.Models(cctx)
	e.mu.Lock()
	if err != nil {
		e.lastErr = fmt.Errorf("拉取模型目录失败: %w", err)
	} else {
		e.models = models
		e.lastErr = nil
	}
	e.mu.Unlock()
}

// modelRefreshLoop 后台定期刷新模型目录。
func (e *NativeEngine) modelRefreshLoop() {
	interval := time.Duration(e.cfg.RefreshSeconds) * time.Second
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-e.stopCh:
			return
		case <-ticker.C:
			e.refreshModels(context.Background())
		}
	}
}

// Close 释放运行时资源。
func (e *NativeEngine) Close() {
	e.stopOnce.Do(func() { close(e.stopCh) })
	if e.workers != nil {
		e.workers.Close()
	}
	if e.transport != nil {
		e.transport.CloseIdleConnections()
	}
	if e.headers != nil {
		e.headers.Close()
	}
}

func (e *NativeEngine) setErr(err error) {
	e.mu.Lock()
	e.lastErr = err
	e.mu.Unlock()
}

// Name 引擎标识。
func (e *NativeEngine) Name() string { return e.name }

// Describe 引擎说明。
func (e *NativeEngine) Describe() string {
	return "google.com（内置纯 Go 逆向：WAA go 后端 + 私有协议，零浏览器依赖）"
}

// Ready 引擎是否真的能接单。
// 账号 ready 但 WAA Worker 一个都起不来时不再谎报可用：那种情况下每个请求
// 都会卡在 Worker 启动上，对外只表现为莫名其妙的失败。
// Worker 是懒启动的，所以「还没试过」允许接单（首个请求触发启动），
// 只有「试过且全部失败」才判为不可用。
func (e *NativeEngine) Ready() bool {
	e.mu.RLock()
	inited, accounts := e.ready, len(e.accounts)
	e.mu.RUnlock()
	if !inited || accounts == 0 {
		return false
	}
	if e.workers == nil {
		return true
	}
	readyN, failed := e.workers.Stats()
	if readyN > 0 {
		return true
	}
	return len(failed) < accounts
}

// ChatSupportsMedia 原生协议可以在 chat 响应里直接带回音频/图片（转 data URI），
// 所以音乐（Lyria）、生图这类模型可以走 /v1/chat/completions。
func (e *NativeEngine) ChatSupportsMedia() bool { return true }

// RefreshCatalog 立即重新拉取模型目录。
func (e *NativeEngine) RefreshCatalog(ctx context.Context) ([]model.ModelInfo, error) {
	e.refreshModels(ctx)
	e.mu.RLock()
	err := e.lastErr
	n := len(e.models)
	e.mu.RUnlock()
	if n == 0 && err != nil {
		return nil, err
	}
	return e.ListModels(), nil
}

// ListModels 模型列表。
// available 的口径：该模型至少出现在一个可用账号的目录里，且引擎当前可接单。
// 目录是各账号目录的并集，光「在并集里」不代表真有人能出这个模型。
func (e *NativeEngine) ListModels() []model.ModelInfo {
	e.mu.RLock()
	models := e.models
	e.mu.RUnlock()
	declared := e.declaredModels()
	canServe := e.Ready()
	out := make([]model.ModelInfo, 0, len(models))
	for _, m := range models {
		id := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(m.ID), "models/"))
		out = append(out, model.ModelInfo{
			ID:          m.ID,
			Object:      "model",
			DisplayName: m.Name,
			Available:   canServe && declared[id],
			Engine:      "aistudio",
			Kind:        model.ClassifyKind(m.ID, m.Name, m.Capabilities),
		})
	}
	return out
}

// declaredModels 汇总「可用账号」（启用且未停用）目录里的模型 ID。
// 带 3 秒缓存：ListModels 在每次请求的路由判定里都会被调用，
// 而账号目录本身变化很慢，没必要每次重算。
func (e *NativeEngine) declaredModels() map[string]bool {
	if e.pool == nil {
		return nil
	}
	e.declMu.Lock()
	defer e.declMu.Unlock()
	if e.declCache != nil && time.Now().Before(e.declExpire) {
		return e.declCache
	}
	out := map[string]bool{}
	for _, st := range e.pool.Status() {
		if !st.Enabled || st.State == AccountDisabled {
			continue
		}
		for _, id := range st.Models {
			out[strings.ToLower(strings.TrimPrefix(strings.TrimSpace(id), "models/"))] = true
		}
	}
	e.declCache = out
	e.declExpire = time.Now().Add(3 * time.Second)
	return out
}

// buildContents 将 OpenAI messages 转为 AI Studio contents + system。
func buildContents(messages []model.ChatMessage) (string, []Content) {
	var system []string
	contents := make([]Content, 0, len(messages))
	for _, m := range messages {
		text := m.Text()
		switch m.Role {
		case "system":
			system = append(system, text)
		case "assistant":
			parts := make([]Part, 0, len(m.ToolCalls)+1)
			if text != "" {
				parts = append(parts, Part{Text: text})
			}
			for _, call := range m.ToolCalls {
				arguments := json.RawMessage(call.Function.Arguments)
				if !json.Valid(arguments) || len(arguments) == 0 {
					arguments = json.RawMessage(`{}`)
				}
				parts = append(parts, Part{FunctionCall: &FunctionCall{
					ID:        call.ID,
					Name:      call.Function.Name,
					Arguments: arguments,
				}})
			}
			if len(parts) == 0 {
				continue
			}
			contents = append(contents, Content{Role: RoleAssistant, Parts: parts})
		case "tool":
			// 工具结果必须以 function_response 形式回给上游，否则模型
			// 看不到执行结果，会反复发起同一个调用。
			response, err := json.Marshal(map[string]string{"result": text})
			if err != nil {
				response = json.RawMessage(`{"result":""}`)
			}
			contents = append(contents, Content{
				Role: RoleUser,
				Parts: []Part{{FunctionResult: &FunctionResult{
					ID:      m.ToolCallID,
					Name:    m.Name,
					Content: response,
				}}},
			})
		default:
			contents = append(contents, Content{Role: RoleUser, Parts: []Part{{Text: text}}})
		}
	}
	return strings.Join(system, "\n"), contents
}

// buildNativeTools 把 OpenAI 工具定义转成 AI Studio 的 function declarations。
//
// AI Studio 的 JSON Schema 子集比 OpenAI 窄（例如不认识 $defs / const /
// title）。单个工具的参数编码失败不该让整个请求 400，降级成「无参数函数」，
// 至少保留函数名与说明，模型仍能发起调用。
func buildNativeTools(tools []model.Tool) Tools {
	out := Tools{}
	for _, tool := range tools {
		if tool.Function == nil || strings.TrimSpace(tool.Function.Name) == "" {
			continue
		}
		decl := FunctionDeclaration{
			Name:        tool.Function.Name,
			Description: tool.Function.Description,
			Parameters:  tool.Function.Parameters,
		}
		if len(decl.Parameters) == 0 || string(decl.Parameters) == "null" {
			decl.Parameters = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out.Functions = append(out.Functions, decl)
	}
	return out
}

// buildGenerateRequest 组装协议请求。
func (e *NativeEngine) buildGenerateRequest(req model.ChatRequest) (GenerateRequest, error) {
	system, contents := buildContents(req.Messages)
	gen := GenerateRequest{
		ID:       "web2api-" + model.NewID(8),
		Model:    req.Model,
		System:   system,
		Contents: contents,
		Tools:    buildNativeTools(req.Tools),
	}
	if req.Temperature != nil {
		gen.Config.Temperature = req.Temperature
	}
	if req.TopP != nil {
		gen.Config.TopP = req.TopP
	}
	if req.MaxTokens != nil {
		value := int64(*req.MaxTokens)
		gen.Config.MaxOutputTokens = &value
	}
	if size := strings.TrimSpace(req.ImageSize); size != "" {
		switch size {
		case "512", "1K", "2K", "4K":
			gen.Config.ImageConfig = &ImageConfig{ImageSize: size}
		default:
			return GenerateRequest{}, fmt.Errorf("image_size 必须是 512、1K、2K 或 4K")
		}
	}
	if resolution := strings.ToLower(strings.TrimSpace(req.Resolution)); resolution != "" {
		switch resolution {
		case "360p", "720p", "1080p", "4k":
			gen.Config.VideoResolution = resolution
		default:
			return GenerateRequest{}, fmt.Errorf("resolution 必须是 360p、720p、1080p 或 4k")
		}
	}
	return gen, nil
}

// generate 执行一次生成并消费事件流。
func (e *NativeEngine) generate(ctx context.Context, req model.ChatRequest, sink model.StreamSink) (*model.ChatResult, error) {
	if e.service == nil {
		return nil, errors.New("AI Studio 未初始化")
	}
	if sink == nil {
		sink = model.TextSink(nil)
	}
	genReq, err := e.buildGenerateRequest(req)
	if err != nil {
		return nil, err
	}
	timeout := time.Duration(e.cfg.RequestTimeoutSeconds) * time.Second
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// 会话粘性：把上次接单的账号（管理 ID）解析成池内账号 ID 后钉住。
	// 钉住的账号不可用时 Generate 会直接报错，此时清掉 AccountID 再试一次，
	// 交回账号池按正常策略选号——粘性只是偏好，不阻断故障切换。
	if preferred := engine.PreferredAccount(ctx); preferred != "" {
		if poolID := e.poolAccountID(preferred); poolID != "" {
			genReq.AccountID = poolID
		}
	}
	// 记录本次真正选中的池内账号，成功后再换算回管理 ID 上报给网关。
	var (
		chosenMu sync.Mutex
		chosen   string
	)
	cctx = ContextWithAccountSelectionObserver(cctx, func(acc *Account) {
		if acc == nil {
			return
		}
		chosenMu.Lock()
		chosen = acc.ID
		chosenMu.Unlock()
	})

	// 必须通过 PooledService 生成请求：它负责从账号池取得租约、填充
	// GenerateRequest.AccountID，并把同一租约传给协议上下文和传输层。
	// 直接调用 Client.Generate 会遗漏账户 ID，最终报“请求上下文缺少账户 ID”。
	events, err := e.service.Generate(cctx, genReq)
	if err != nil && genReq.AccountID != "" {
		genReq.AccountID = ""
		events, err = e.service.Generate(cctx, genReq)
	}
	if err != nil {
		e.setErr(err)
		return nil, err
	}
	var (
		full         strings.Builder
		usage        *model.TokenUsage
		toolCalls    []model.ToolCall
		finishReason string
		finished     bool
	)
	for event := range events {
		if event.Err != nil {
			e.setErr(event.Err)
			return nil, event.Err
		}
		switch event.Kind {
		case EventText:
			full.WriteString(event.Text)
			if err := sink.Text(event.Text); err != nil {
				e.setErr(err)
				return nil, err
			}
		case EventToolCall:
			// AI Studio 的 function call 是一次性给全的（不像 OpenAI 那样
			// 分块），所以这里直接发一个完整增量。
			if event.ToolCall == nil || strings.TrimSpace(event.ToolCall.Name) == "" {
				break
			}
			call := model.ToolCall{
				ID:   strings.TrimSpace(event.ToolCall.ID),
				Type: "function",
				Function: model.ToolFunction{
					Name:      event.ToolCall.Name,
					Arguments: string(event.ToolCall.Arguments),
				},
			}
			if call.ID == "" {
				call.ID = "call_" + model.NewID(16)
			}
			if call.Function.Arguments == "" {
				call.Function.Arguments = "{}"
			}
			index := len(toolCalls)
			toolCalls = append(toolCalls, call)
			if err := sink.ToolCall(model.ToolCallDelta{
				Index: index, ID: call.ID, Type: "function",
				Function: model.ToolFunctionDelta{
					Name:      call.Function.Name,
					Arguments: call.Function.Arguments,
				},
			}); err != nil {
				e.setErr(err)
				return nil, err
			}
		case EventMedia:
			// 图片/音媒体：以 Markdown 形式附加。AI Studio 原生协议通常
			// 返回 inline data，没有 URL；必须转成 data URI 才能通过
			// OpenAI 的纯文本 content 传回调用方。
			if event.Media != nil {
				mediaURL := strings.TrimSpace(event.Media.URL)
				if mediaURL == "" && len(event.Media.Data) > 0 {
					mime := strings.TrimSpace(event.Media.MIME)
					if mime == "" {
						mime = "application/octet-stream"
					}
					mediaURL = "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(event.Media.Data)
				}
				if mediaURL == "" {
					break
				}
				segment := "\n![media](" + mediaURL + ")\n"
				full.WriteString(segment)
				if err := sink.Text(segment); err != nil {
					e.setErr(err)
					return nil, err
				}
			}
		case EventUsage:
			if event.Usage != nil {
				converted := nativeTokenUsage(*event.Usage)
				usage = &converted
			}
		case EventFinish:
			finished = true
			switch strings.ToUpper(event.FinishReason) {
			case "MAX_TOKENS":
				finishReason = "length"
			case "", "STOP":
			default:
				finishReason = "stop"
			}
		case EventError:
			if event.Err != nil {
				e.setErr(event.Err)
				return nil, event.Err
			}
			err := errors.New("AI Studio 返回未知错误事件")
			e.setErr(err)
			return nil, err
		}
	}
	_ = finished
	// 有工具调用时结束原因必须是 tool_calls：客户端据此决定是继续
	// 生成还是执行工具。
	if len(toolCalls) > 0 {
		finishReason = "tool_calls"
	}
	chosenMu.Lock()
	served := chosen
	chosenMu.Unlock()
	if managed := e.managedAccountID(served); managed != "" {
		engine.NoteServedAccount(ctx, managed)
	}
	return &model.ChatResult{
		Text:         full.String(),
		Engine:       "aistudio",
		Model:        req.Model,
		Usage:        usage,
		ToolCalls:    toolCalls,
		FinishReason: finishReason,
	}, nil
}

// nativeTokenUsage 把 AI Studio usage metadata 映射为 OpenAI 口径：
// prompt = 输入 + 工具输入，completion = 可见输出 + 思考，total 以上游为准。
func nativeTokenUsage(u Usage) model.TokenUsage {
	out := model.TokenUsage{
		PromptTokens:     u.InputTokens + u.ToolTokens,
		CompletionTokens: u.OutputTokens + u.ReasoningTokens,
		TotalTokens:      u.TotalTokens,
		ReasoningTokens:  u.ReasoningTokens,
		Estimated:        u.Estimated,
	}
	return out.Normalize()
}

// Chat 非流式对话。
func (e *NativeEngine) Chat(ctx context.Context, req model.ChatRequest) (*model.ChatResult, error) {
	return e.generate(ctx, req, nil)
}

// ChatStream 流式对话。
func (e *NativeEngine) ChatStream(ctx context.Context, req model.ChatRequest, onDelta model.ChatStreamFunc) (*model.ChatResult, error) {
	return e.generate(ctx, req, model.TextSink(onDelta))
}

// ChatStreamSink 流式对话（支持工具调用增量）。
func (e *NativeEngine) ChatStreamSink(ctx context.Context, req model.ChatRequest, sink model.StreamSink) (*model.ChatResult, error) {
	return e.generate(ctx, req, sink)
}

// GenerateMusic 实现 engine.MusicEngine：按统一规范生成音乐。
//
// AI Studio 的音乐模型（Lyria）走对话协议，只是把响应模态设为 AUDIO，
// 音频以 inline data 回来。这里把统一规范翻译成一次对话请求，
// 再把返回的媒体事件翻译成统一的 MusicClip。
func (e *NativeEngine) GenerateMusic(ctx context.Context, request engine.MusicRequest) (*engine.MusicResult, error) {
	media, err := e.CollectMusicMedia(ctx, request)
	if err != nil {
		return nil, err
	}
	if len(media.Clips) == 0 {
		return nil, fmt.Errorf("AI Studio 未返回音频内容")
	}
	for i := range media.Clips {
		if media.Clips[i].Title == "" {
			media.Clips[i].Title = request.Title
		}
		if media.Clips[i].Lyrics == "" {
			media.Clips[i].Lyrics = request.Lyrics
			media.Clips[i].Text = request.Lyrics
		}
	}
	return &engine.MusicResult{
		Clips:       media.Clips,
		ActualModel: request.Model,
		Engine:      e.name,
		Usage:       media.Usage,
	}, nil
}

// CollectMusicMedia 实现 engine.MusicMediaCollector：跑一次对话协议，
// 把媒体事件直接收集成统一规范的片段（不走 Markdown 中转）。
func (e *NativeEngine) CollectMusicMedia(ctx context.Context, request engine.MusicRequest) (engine.MusicMedia, error) {
	prompt := strings.TrimSpace(request.SoundPrompt())
	if prompt == "" {
		return engine.MusicMedia{}, engine.InvalidRequest("缺少 prompt（风格描述）")
	}
	if strings.TrimSpace(request.Model) == "" {
		return engine.MusicMedia{}, engine.InvalidRequest("缺少 model")
	}
	text := prompt
	if lyrics := strings.TrimSpace(request.Lyrics); lyrics != "" {
		text += "\n" + lyrics
	}
	chatReq := model.ChatRequest{
		Model:    request.Model,
		Messages: []model.ChatMessage{{Role: "user", Content: text}},
	}
	media, err := e.generateMedia(ctx, chatReq)
	if err != nil {
		return engine.MusicMedia{}, err
	}
	return media, nil
}

// generateMedia 跑一次生成，只收集媒体产物与用量（不拼 Markdown）。
func (e *NativeEngine) generateMedia(ctx context.Context, req model.ChatRequest) (engine.MusicMedia, error) {
	if e.service == nil {
		return engine.MusicMedia{}, errors.New("AI Studio 未初始化")
	}
	genReq, err := e.buildGenerateRequest(req)
	if err != nil {
		return engine.MusicMedia{}, err
	}
	timeout := time.Duration(e.cfg.RequestTimeoutSeconds) * time.Second
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if preferred := engine.PreferredAccount(ctx); preferred != "" {
		if poolID := e.poolAccountID(preferred); poolID != "" {
			genReq.AccountID = poolID
		}
	}
	var (
		chosenMu sync.Mutex
		chosen   string
	)
	cctx = ContextWithAccountSelectionObserver(cctx, func(acc *Account) {
		if acc == nil {
			return
		}
		chosenMu.Lock()
		chosen = acc.ID
		chosenMu.Unlock()
	})

	events, err := e.service.Generate(cctx, genReq)
	if err != nil && genReq.AccountID != "" {
		genReq.AccountID = ""
		events, err = e.service.Generate(cctx, genReq)
	}
	if err != nil {
		e.setErr(err)
		return engine.MusicMedia{}, err
	}
	var (
		clips []engine.MusicClip
		text  strings.Builder
		usage *model.TokenUsage
	)
	for event := range events {
		if event.Err != nil {
			e.setErr(event.Err)
			return engine.MusicMedia{}, event.Err
		}
		switch event.Kind {
		case EventText:
			text.WriteString(event.Text)
		case EventMedia:
			if event.Media == nil {
				break
			}
			clip, ok := mediaClip(event.Media, len(clips))
			if !ok {
				break
			}
			clips = append(clips, clip)
		case EventUsage:
			if event.Usage != nil {
				converted := nativeTokenUsage(*event.Usage)
				usage = &converted
			}
		case EventError:
			if event.Err != nil {
				e.setErr(event.Err)
				return engine.MusicMedia{}, event.Err
			}
			return engine.MusicMedia{}, errors.New("AI Studio 返回未知错误事件")
		}
	}
	chosenMu.Lock()
	served := chosen
	chosenMu.Unlock()
	if managed := e.managedAccountID(served); managed != "" {
		engine.NoteServedAccount(ctx, managed)
	}
	return engine.MusicMedia{Clips: clips, Text: text.String(), Usage: usage}, nil
}

// mediaClip 把一个媒体事件翻译成统一规范的片段。
func mediaClip(media *Media, index int) (engine.MusicClip, bool) {
	url := strings.TrimSpace(media.URL)
	clip := engine.MusicClip{Index: index, URL: url}
	if url != "" {
		clip.AudioURL = url
	}
	if len(media.Data) > 0 {
		clip.B64JSON = base64.StdEncoding.EncodeToString(media.Data)
	}
	mime := strings.TrimSpace(media.MIME)
	if mime == "" {
		mime = "application/octet-stream"
	}
	clip.MIMEType = mime
	if media.Duration > 0 {
		clip.Duration = float64(media.Duration) / 1000
	}
	if clip.URL == "" && clip.B64JSON == "" {
		return engine.MusicClip{}, false
	}
	return clip, true
}

// FetchMusicAudio 实现 engine.MusicBinaryFetcher：返回内联音频字节。
//
// AI Studio 原生协议只给 inline data，没有可下载的直链，
// 所以直接把内联音频的字节交出去。
func (e *NativeEngine) FetchMusicAudio(ctx context.Context, request engine.MusicRequest, result *engine.MusicResult, index int) (engine.MusicAudio, error) {
	if result == nil || len(result.Clips) == 0 {
		return engine.MusicAudio{}, fmt.Errorf("没有可返回的音频")
	}
	if index < 0 || index >= len(result.Clips) {
		index = 0
	}
	clip := result.Clips[index]
	if clip.B64JSON == "" {
		return engine.MusicAudio{}, fmt.Errorf("该引擎只提供内联音频，无法按索引下载")
	}
	raw, err := base64.StdEncoding.DecodeString(clip.B64JSON)
	if err != nil {
		return engine.MusicAudio{}, fmt.Errorf("解析内联音频失败: %w", err)
	}
	mime := strings.TrimSpace(clip.MIMEType)
	if mime == "" {
		mime = "audio/mpeg"
	}
	return engine.MusicAudio{
		Data:      raw,
		MIME:      mime,
		Name:      "music." + audioExtensionForMIME(mime),
		ClipCount: len(result.Clips),
	}, nil
}

// audioExtensionForMIME 按 MIME 推断文件扩展名。
func audioExtensionForMIME(mime string) string {
	switch strings.ToLower(strings.TrimSpace(mime)) {
	case "audio/wav", "audio/x-wav", "audio/wave":
		return "wav"
	case "audio/mp4", "audio/m4a", "audio/x-m4a":
		return "m4a"
	case "audio/mpeg", "audio/mp3":
		return "mp3"
	default:
		return "bin"
	}
}

// GenerateVideo 创建视频长任务。视频协议与聊天 GenerateContent 是两套
// 独立的 AI Studio RPC，必须通过 PooledService 取得账号租约后调用。
func (e *NativeEngine) GenerateVideo(ctx context.Context, request VideoRequest) (VideoOperation, error) {
	if e.service == nil {
		return VideoOperation{}, errors.New("AI Studio 未初始化")
	}
	return e.service.GenerateVideo(ctx, request)
}

// GetGenerateVideoOperation 查询视频长任务状态。
func (e *NativeEngine) GetGenerateVideoOperation(ctx context.Context, operationID string) (VideoOperation, error) {
	if e.service == nil {
		return VideoOperation{}, errors.New("AI Studio 未初始化")
	}
	return e.service.GetGenerateVideoOperation(ctx, operationID)
}

// DownloadVideoFile 下载已完成视频任务绑定的媒体文件。
func (e *NativeEngine) DownloadVideoFile(ctx context.Context, fileID string) (MediaStream, error) {
	if e.service == nil {
		return MediaStream{}, errors.New("AI Studio 未初始化")
	}
	return e.service.DownloadFile(ctx, fileID)
}

// Passthrough 原生模式不透传（多模态能力已内置于对话协议）。
func (e *NativeEngine) Passthrough() bool { return false }

// ServePassthrough 原生模式不支持透传。
func (e *NativeEngine) ServePassthrough(ctx context.Context, method, path string, body io.Reader, contentType string, w engine.PassthroughWriter) error {
	return errors.New("AI Studio 原生模式不使用透传：图片模型走 /v1/chat/completions（模型见 /v1/models）")
}

// Status 引擎与账号状态。
func (e *NativeEngine) Status() map[string]any {
	e.mu.RLock()
	models := len(e.models)
	errMsg := ""
	if e.lastErr != nil {
		errMsg = e.lastErr.Error()
	}
	e.mu.RUnlock()
	accounts := make([]map[string]any, 0, len(e.accounts))
	for _, acc := range e.accounts {
		accounts = append(accounts, map[string]any{
			"id":     acc.ID,
			"label":  acc.Config.Label,
			"state":  string(acc.State),
			"tier":   strconv.FormatInt(int64(acc.BenefitTier), 10),
			"models": len(acc.Models),
		})
	}
	workerReady := 0
	workerErr := ""
	if e.workers != nil {
		var failed map[string]string
		workerReady, failed = e.workers.Stats()
		// 只报第一条失败原因，够定位是哪类问题（代理 / 凭据 / WAA 启动）。
		for _, msg := range failed {
			workerErr = msg
			break
		}
	}
	return map[string]any{
		"engine":       "aistudio",
		"mode":         "native",
		"ready":        e.Ready(),
		"auth_states":  e.cfg.AuthStates,
		"accounts":     accounts,
		"worker_ready": workerReady,
		"worker_error": workerErr,
		"models":       models,
		"routing":      e.cfg.RoutingStrategy,
		"channels":     e.cfg.UpstreamChannels,
		"error":        errMsg,
	}
}

func splitAndTrim(s, sep string) []string {
	parts := strings.Split(s, sep)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// ==================== 动态号池管理 ====================

// RegisterAccountID 登记管理 ID ↔ aistudio 账号 ID（邮箱）的映射（启动装配已有账号时用）。
func (e *NativeEngine) RegisterAccountID(managedID, aistudioID string) {
	e.idMu.Lock()
	e.idMap[managedID] = aistudioID
	e.idMu.Unlock()
}

// EnsureManaged 保证管理 ID 有映射：若尚未登记而池中已有同名（邮箱）账号，
// 则补登记映射。启动装配不完整（凭据损坏、目录冲突、反向导入残留）时，
// 管理台仍能对该账号执行删除 / 启停，而不是报「不在管理范围」。
func (e *NativeEngine) EnsureManaged(managedID, poolID string) bool {
	managedID = strings.TrimSpace(managedID)
	poolID = strings.TrimSpace(poolID)
	if managedID == "" || poolID == "" || e.pool == nil {
		return false
	}
	e.idMu.RLock()
	_, ok := e.idMap[managedID]
	e.idMu.RUnlock()
	if ok {
		return true
	}
	for _, id := range e.PoolAccountIDs() {
		if strings.EqualFold(id, poolID) {
			e.RegisterAccountID(managedID, id)
			return true
		}
	}
	return false
}

// poolAccountID 管理 ID → 池内账号 ID（邮箱）；没有映射时返回空。
func (e *NativeEngine) poolAccountID(managedID string) string {
	e.idMu.RLock()
	defer e.idMu.RUnlock()
	return e.idMap[strings.TrimSpace(managedID)]
}

// managedAccountID 池内账号 ID → 管理 ID；没有映射时返回空。
func (e *NativeEngine) managedAccountID(aistudioID string) string {
	aistudioID = strings.TrimSpace(aistudioID)
	if aistudioID == "" {
		return ""
	}
	e.idMu.RLock()
	defer e.idMu.RUnlock()
	for managed, poolID := range e.idMap {
		if strings.EqualFold(poolID, aistudioID) {
			return managed
		}
	}
	return ""
}

// PoolAccountIDs 池内账号 ID（邮箱）列表。
func (e *NativeEngine) PoolAccountIDs() []string {
	statuses := e.pool.Status()
	ids := make([]string, 0, len(statuses))
	for _, s := range statuses {
		ids = append(ids, s.ID)
	}
	return ids
}

// AttachOrAdd 池中已有该邮箱则仅登记映射，否则用给定凭据创建并入池。
func (e *NativeEngine) AttachOrAdd(id, email, storageJSON, locale, timezone, proxy string) error {
	for _, poolID := range e.PoolAccountIDs() {
		if strings.EqualFold(poolID, email) {
			e.RegisterAccountID(id, poolID)
			return nil
		}
	}
	return e.AddAccount(id, email, storageJSON, locale, timezone, proxy)
}

// RefreshAccountModels 刷新指定账号的模型目录（健康检查用）。
func (e *NativeEngine) RefreshAccountModels(ctx context.Context, accountID string) ([]Model, error) {
	if e.service == nil {
		return nil, errors.New("AI Studio 未初始化")
	}
	models, err := e.service.RefreshAccountModels(ctx, accountID)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	e.models = models
	e.mu.Unlock()
	return models, nil
}

// AddAccount 添加 AI Studio 账号（凭据为 storage-state JSON 文本）。
func (e *NativeEngine) AddAccount(id, email, storageJSON, locale, timezone, proxy string) error {
	if e.rootDir == "" {
		return errors.New("engine_aistudio.auth_states 未配置")
	}
	var state StorageState
	if err := json.Unmarshal([]byte(storageJSON), &state); err != nil {
		return fmt.Errorf("storage-state 不是合法 JSON: %w", err)
	}
	if err := state.Validate(); err != nil {
		return fmt.Errorf("storage-state 无效: %w", err)
	}
	cfg := DefaultAccountConfig(email)
	if locale != "" {
		cfg.Locale = locale
	}
	if timezone != "" {
		cfg.Timezone = timezone
	}
	if proxy != "" {
		cfg.Proxy = proxy
	}
	createStore := NewAccountStore(e.rootDir)
	acc, lease, err := createStore.Create(cfg, state)
	if err != nil {
		return fmt.Errorf("创建账号目录失败: %w", err)
	}
	if err := lease.Release(); err != nil {
		_ = createStore.Delete(acc)
		return fmt.Errorf("发布账号失败: %w", err)
	}
	if err := e.pool.Add(acc); err != nil {
		_ = createStore.Delete(acc)
		return fmt.Errorf("账号入池失败: %w", err)
	}
	if err := e.headers.Add(acc); err != nil {
		_, _ = e.pool.Remove(acc.ID, func(*Account) error { return nil })
		_ = createStore.Delete(acc)
		return err
	}
	e.idMu.Lock()
	e.idMap[id] = acc.ID
	e.idMu.Unlock()
	// 账号可以在空池启动后通过管理台热添加；同步更新就绪状态，
	// 否则 Ready 仍会依据启动时的空账号快照拒绝请求。
	e.mu.Lock()
	e.accounts = append(e.accounts, acc)
	e.lastErr = nil
	e.mu.Unlock()
	// 新账号加入后异步刷新模型目录，不阻塞管理台添加请求。
	go e.refreshModels(context.Background())
	return nil
}

// removeWithRetry 从池中移除账号；遇 ErrAccountLeased（活跃请求/后台 auth 刷新占用）时带重试。
func (e *NativeEngine) removeWithRetry(accountID string, wait time.Duration) (*Account, error) {
	deadline := time.Now().Add(wait)
	for {
		acc, err := e.pool.Remove(accountID, func(*Account) error { return nil })
		if err == nil {
			return acc, nil
		}
		if !errors.Is(err, ErrAccountLeased) {
			return nil, err
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("账号正被后台刷新或活跃请求占用（已等待 %.0f 秒）: %w", wait.Seconds(), err)
		}
		time.Sleep(time.Second)
	}
}

// RemoveAccount 删除账号（移出池 + 删除目录与凭据文件）。
// 池原生语义下禁用账号仍在池中，可直接 Remove；占用中则最多等 30 秒重试。
func (e *NativeEngine) RemoveAccount(id string) error {
	e.idMu.Lock()
	accountID, ok := e.idMap[id]
	if ok {
		delete(e.idMap, id)
	}
	e.idMu.Unlock()
	if !ok {
		return fmt.Errorf("账号 %s %w", id, ErrAccountNotManaged)
	}

	acc, removeErr := e.removeWithRetry(accountID, 30*time.Second)
	if removeErr != nil && !errors.Is(removeErr, ErrAccountNotFound) {
		// 出池失败（被占用）：回滚映射，交还上层提示重试
		e.idMu.Lock()
		e.idMap[id] = accountID
		e.idMu.Unlock()
		return removeErr
	}
	_ = e.headers.Remove(accountID)
	e.workers.CloseAccount(accountID)
	if acc != nil {
		if err := e.store.Delete(acc); err != nil {
			return fmt.Errorf("删除账号目录失败: %w", err)
		}
		e.mu.Lock()
		remaining := e.accounts[:0]
		for _, loaded := range e.accounts {
			if loaded.ID != acc.ID {
				remaining = append(remaining, loaded)
			}
		}
		e.accounts = remaining
		if len(e.accounts) == 0 {
			e.lastErr = errors.New("AI Studio 账号目录为空（请在管理台添加账号，或检查 auth_states 配置）")
		}
		e.mu.Unlock()
		return nil
	}
	// 账号不在池中（历史遗留）：按目录约定 root/<邮箱> 直接清理磁盘
	if e.rootDir == "" {
		return fmt.Errorf("账号 %s 不在池中且未配置 auth_states，无法清理目录", accountID)
	}
	if err := os.RemoveAll(filepath.Join(e.rootDir, accountID)); err != nil {
		return fmt.Errorf("清理账号目录失败: %w", err)
	}
	return nil
}

// SetAccountOrder 实现 engine.AccountOrderer：把管理台保存的账号顺序下发给账号池。
func (e *NativeEngine) SetAccountOrder(ids []string) {
	if e.pool != nil {
		e.pool.SetAccountOrder(ids)
	}
}

// SetEnabled 启停账号：池原生管理通道（AcquireAccount 按 ID 取租约、不受 ready 状态限制，
// 租约内 SaveConfig 持久化 account.json 并迁移状态；账号留在池中，调度自动跳过）。
// 占用中最多等 3 秒，超时报"稍后重试"。
func (e *NativeEngine) SetEnabled(id string, enabled bool) error {
	e.idMu.RLock()
	accountID, ok := e.idMap[id]
	e.idMu.RUnlock()
	if !ok {
		return fmt.Errorf("账号 %s %w", id, ErrAccountNotManaged)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	lease, err := e.pool.AcquireAccount(ctx, accountID)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return errors.New("账号正被活跃请求或后台任务占用，请稍后重试")
		}
		if errors.Is(err, ErrAccountNotFound) {
			return fmt.Errorf("账号不在池中（可能装配失败，删除后重新添加）: %w", err)
		}
		return err
	}
	defer func() { _ = lease.Release() }()
	newCfg := lease.Account().Config
	newCfg.Enabled = enabled
	if err := lease.SaveConfig(newCfg); err != nil {
		return fmt.Errorf("更新账号配置失败: %w", err)
	}
	if !enabled {
		e.workers.CloseAccount(accountID)
	}
	return nil
}

// AccountStates 池内账号实时状态（禁用账号保留在池中，状态由池回报）。
func (e *NativeEngine) AccountStates() []engine.AccountState {
	e.idMu.RLock()
	idByAistudio := make(map[string]string, len(e.idMap))
	for managed, aistudioID := range e.idMap {
		idByAistudio[aistudioID] = managed
	}
	e.idMu.RUnlock()

	var out []engine.AccountState
	for _, status := range e.pool.Status() {
		state := engine.AccountState{
			ID:        status.ID,
			Label:     status.Label,
			Enabled:   status.Enabled,
			Models:    len(status.Models),
			Tier:      status.BenefitTier,
			Cooldowns: activeCooldowns(status.Cooldowns),
		}
		switch {
		case !status.Enabled || status.State == AccountDisabled:
			state.Status = "disabled"
		case status.State == AccountReady:
			state.Status = "ok"
			state.Ready = true
		case status.State == AccountAuthRequired:
			state.Status = "error"
			state.Detail = "登录态失效"
		case status.State == AccountBusy:
			state.Status = "busy"
			state.Detail = "有进行中的请求或后台任务"
		case status.State == AccountCooldown:
			state.Status = "cooldown"
			state.Detail = status.Message
		default:
			state.Status = "error"
			state.Detail = status.Message
		}
		if managed, ok := idByAistudio[status.ID]; ok {
			state.ID = managed
		}
		out = append(out, state)
	}
	return out
}

// activeCooldowns 只保留尚未到期的冷却，并按恢复时间排序。
func activeCooldowns(cooldowns map[string]CooldownState) []engine.AccountCooldown {
	if len(cooldowns) == 0 {
		return nil
	}
	now := time.Now()
	out := make([]engine.AccountCooldown, 0, len(cooldowns))
	for scope, cooldown := range cooldowns {
		if !cooldown.Active(now) {
			continue
		}
		out = append(out, engine.AccountCooldown{
			Scope:  scope,
			Until:  cooldown.Until.Unix(),
			Reason: cooldown.Reason,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Until == out[j].Until {
			return out[i].Scope < out[j].Scope
		}
		return out[i].Until < out[j].Until
	})
	return out
}

func parseChannels(s string) []Channel {
	var out []Channel
	for _, name := range splitAndTrim(s, ",") {
		switch strings.ToLower(name) {
		case "playground":
			out = append(out, ChannelPlayground)
		case "build":
			out = append(out, ChannelBuild)
		}
	}
	if len(out) == 0 {
		out = []Channel{ChannelPlayground, ChannelBuild}
	}
	return out
}

// ==================== 固定出口与公共协议头 ====================

type nativeHeaderState struct {
	mu      sync.Mutex
	client  *http.Client
	headers http.Header
}

// nativeHeaderProvider 每账号固定出口 HTTP 客户端 + 协议公共头缓存。
type nativeHeaderProvider struct {
	mu          sync.RWMutex
	globalProxy string
	states      map[string]*nativeHeaderState
}

func newNativeHeaderProvider(accounts []*Account, globalProxy string) (*nativeHeaderProvider, error) {
	provider := &nativeHeaderProvider{
		globalProxy: strings.TrimSpace(globalProxy),
		states:      make(map[string]*nativeHeaderState, len(accounts)),
	}
	for _, account := range accounts {
		if account == nil {
			continue
		}
		if err := provider.Add(account); err != nil {
			provider.Close()
			return nil, err
		}
	}
	return provider, nil
}

// Add 注册账号固定出口。
func (p *nativeHeaderProvider) Add(account *Account) error {
	client, err := NewProxyHTTPClient(account.EffectiveProxy(p.globalProxy))
	if err != nil {
		return fmt.Errorf("创建账号 %s 的固定出口: %w", account.ID, err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, exists := p.states[account.ID]; exists {
		client.CloseIdleConnections()
		return fmt.Errorf("账号固定出口已存在: %s", account.ID)
	}
	p.states[account.ID] = &nativeHeaderState{client: client}
	return nil
}

// ProtocolHeaders 返回账号的公共协议头（首次请求时发现并缓存）。
func (p *nativeHeaderProvider) ProtocolHeaders(ctx context.Context, accountID string) (http.Header, error) {
	p.mu.RLock()
	state := p.states[accountID]
	p.mu.RUnlock()
	if state == nil {
		return nil, fmt.Errorf("账号不存在: %s", accountID)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if len(state.headers) == 0 {
		headers, err := DiscoverPublicHeaders(ctx, state.client)
		if err != nil {
			return nil, err
		}
		state.headers = headers.Clone()
	}
	return state.headers.Clone(), nil
}

// Remove 删除账号的固定出口。
func (p *nativeHeaderProvider) Remove(accountID string) error {
	p.mu.Lock()
	state := p.states[accountID]
	if state != nil {
		delete(p.states, accountID)
	}
	p.mu.Unlock()
	if state == nil {
		return fmt.Errorf("账号固定出口不存在: %s", accountID)
	}
	state.client.CloseIdleConnections()
	return nil
}

// Close 关闭全部固定出口。
func (p *nativeHeaderProvider) Close() {
	p.mu.Lock()
	states := p.states
	p.states = nil
	p.mu.Unlock()
	for _, state := range states {
		state.client.CloseIdleConnections()
	}
}

// ==================== WAA Go Worker 池 ====================

// nativeWorkerManager 每账号懒启动纯 Go WAA Worker。
type nativeWorkerManager struct {
	pool *AccountPool
	cfg  config.EngineBConfig

	mu      sync.Mutex
	workers map[string]*NativeWorker
	booting map[string]struct{}
	failed  map[string]string // accountID → 最近一次启动失败原因（启动成功后清除）
}

func newNativeWorkerManager(pool *AccountPool, cfg config.EngineBConfig) *nativeWorkerManager {
	return &nativeWorkerManager{
		pool:    pool,
		cfg:     cfg,
		workers: map[string]*NativeWorker{},
		booting: map[string]struct{}{},
		failed:  map[string]string{},
	}
}

// noteFailure 记录某账号 Worker 启动失败（仅用于健康判定，不阻塞重试）。
func (m *nativeWorkerManager) noteFailure(accountID string, err error) {
	if err == nil {
		return
	}
	m.mu.Lock()
	m.failed[accountID] = err.Error()
	m.mu.Unlock()
}

// Worker 实现 ProtectedPreparerProvider：按账号懒启动（复用已就绪实例）。
func (m *nativeWorkerManager) Worker(ctx context.Context, accountID string, modelID string) (ProtectedPreparer, error) {
	m.mu.Lock()
	if worker, ok := m.workers[accountID]; ok {
		phase := worker.State().Phase
		if phase == WorkerReady || phase == WorkerBusy {
			m.mu.Unlock()
			return worker, nil
		}
		// 失效实例：清理后重建
		delete(m.workers, accountID)
		_ = worker.Close()
	} else if _, booting := m.booting[accountID]; booting {
		m.mu.Unlock()
		return nil, fmt.Errorf("账号 %s 的 WAA Worker 正在启动", accountID)
	}
	m.booting[accountID] = struct{}{}
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		delete(m.booting, accountID)
		m.mu.Unlock()
	}()

	account, err := m.pool.Account(accountID)
	if err != nil {
		m.noteFailure(accountID, err)
		return nil, err
	}
	proxy := strings.TrimSpace(account.Config.Proxy)
	if proxy == "" {
		proxy = strings.TrimSpace(m.cfg.Proxy)
	}
	options := Options{
		StorageStatePath: account.StoragePath,
		Model:            modelID,
		Locale:           account.Config.Locale,
		Timezone:         account.Config.Timezone,
		Proxy:            proxy,
		TemporaryChat:    m.cfg.TemporaryChat,
	}
	worker, err := NewGoWorker(ctx, accountID, options)
	if err != nil {
		bootErr := fmt.Errorf("启动账号 %s 的 WAA Go Worker 失败: %w", accountID, err)
		m.noteFailure(accountID, bootErr)
		return nil, bootErr
	}
	m.mu.Lock()
	m.workers[accountID] = worker
	delete(m.failed, accountID)
	m.mu.Unlock()
	return worker, nil
}

// Stats 就绪 Worker 数 + 各账号最近一次启动失败原因。
// Ready() 用这两个数判断「账号 ready 但工人全崩」的假可用状态。
func (m *nativeWorkerManager) Stats() (ready int, failed map[string]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ready = 0
	for _, worker := range m.workers {
		phase := worker.State().Phase
		if phase == WorkerReady || phase == WorkerBusy {
			ready++
		}
	}
	failed = make(map[string]string, len(m.failed))
	for id, msg := range m.failed {
		failed[id] = msg
	}
	return ready, failed
}

// CloseAccount 关闭单个账号的 Worker（账号移除/禁用时调用）。
func (m *nativeWorkerManager) CloseAccount(accountID string) {
	m.mu.Lock()
	worker := m.workers[accountID]
	if worker != nil {
		delete(m.workers, accountID)
	}
	delete(m.failed, accountID)
	m.mu.Unlock()
	if worker != nil {
		_ = worker.Close()
	}
}

// Close 关闭全部 Worker。
func (m *nativeWorkerManager) Close() {
	m.mu.Lock()
	workers := m.workers
	m.workers = map[string]*NativeWorker{}
	m.mu.Unlock()
	for _, worker := range workers {
		_ = worker.Close()
	}
}
