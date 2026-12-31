package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/Ricaardo/nimbus-os/datasources/market"
	"github.com/Ricaardo/nimbus-os/news/internal/config"
	"github.com/Ricaardo/nimbus-os/news/internal/digest"
	"github.com/Ricaardo/nimbus-os/news/internal/event"
	"github.com/Ricaardo/nimbus-os/news/internal/filter"
	"github.com/Ricaardo/nimbus-os/news/internal/llm"
	"github.com/Ricaardo/nimbus-os/news/internal/metrics"
	"github.com/Ricaardo/nimbus-os/news/internal/model"
	"github.com/Ricaardo/nimbus-os/news/internal/source"
	"github.com/Ricaardo/nimbus-os/news/internal/store"
)

// sourceStateBucket 记录定时源已执行过的时间槽，用于避免进程重启后重复补推
const sourceStateBucket = "source_state"

// newsSourceInfo 存储新闻源信息用于调度
type newsSourceInfo struct {
	name            string
	interval        int      // 间隔调度（秒），0表示使用定时调度
	schedule        []string // 定时调度（HH:MM格式）
	channels        []string
	aiEnhance       bool
	tradingDaysOnly bool
	deliveryMode    string
	briefingTarget  digest.Briefing
	routing         *config.SourceRoutingConfig
	ctx             context.Context
}

type sourceOperationGate struct {
	mu sync.RWMutex
}

// SourceSchedule 定时源调度信息（导出给 API）
type SourceSchedule struct {
	Name     string   `json:"name"`
	Type     string   `json:"type"`
	Schedule []string `json:"schedule"`
}

// NewsEngine 新闻引擎
type NewsEngine struct {
	sources        map[string]source.Source
	sourceInfos    []newsSourceInfo
	fetchGates     sync.Map // name → *sync.Mutex,主动拉取并发门(防双跑 LLM/双租 digest 租约)
	filters        *filter.Chain
	store          store.Store
	digestStore    digest.Store
	newsStore      *store.NewsStore
	quoteStore     *store.QuoteStore
	enhancer       *llm.NewsEnhancer
	events         *event.Engine
	router         *Router
	mirrorChannels []string // 全量镜像渠道（追加到每个源的 channels）
	role           string   // active|standby|admin：非 active 不启动源调度与投递
	activeStarted  bool     // 是否已启动 active 专属后台协程（standby 可被 promote）

	// 补推队列
	retryQueue *filter.RetryQueue

	// 健康监控
	healthMonitor *source.HealthMonitor

	// 异步 AI 评估
	asyncEval *filter.AsyncEvaluator

	// 热更新：每个源独立的 cancel，允许动态启停
	sourceCancels       map[string]context.CancelFunc
	sourceDones         map[string]chan struct{}
	sourceMu            sync.Mutex
	sourceGenerations   map[string]uint64
	sourceGates         map[string]*sourceOperationGate
	llmProvider         llm.Provider
	marketService       market.Service
	beforeSourceEffects func()

	running    bool
	ctx        context.Context
	cancelFunc context.CancelFunc
	wg         sync.WaitGroup

	// Direct delivery has a separate graceful-shutdown lifetime. Source and
	// recovery scheduling use ctx and are cancelled first; a send that already
	// started keeps this context until its Bolt checkpoint has completed.
	directMu          sync.Mutex
	directAccepting   bool
	directInitialized bool
	directCtx         context.Context
	directCancel      context.CancelFunc
	directWG          sync.WaitGroup
}

var (
	ErrSourceNotFound   = errors.New("source not found")
	ErrSourceConflict   = errors.New("source registry changed")
	ErrSourceValidation = errors.New("invalid source configuration")
	ErrEngineStopped    = errors.New("news engine stopped")
)

// PreparedSourceChange owns a fully constructed, dependency-injected source
// until it is either atomically activated or aborted.
type PreparedSourceChange struct {
	engine     *NewsEngine
	cfg        SourceConfig
	src        source.Source
	info       newsSourceInfo
	old        source.Source
	generation uint64
	existed    bool
	activated  bool
	gate       *sourceOperationGate
}

// NewsEngineConfig 新闻引擎配置
type NewsEngineConfig struct {
	Sources        []SourceConfig
	FilterChain    *filter.Chain
	Store          store.Store
	DigestStore    digest.Store
	NewsStore      *store.NewsStore
	QuoteStore     *store.QuoteStore
	Enhancer       *llm.NewsEnhancer
	AsyncEval      *filter.AsyncEvaluator // 异步 AI 评估器（可选）
	Events         *event.Engine          // Story/Thread/Decision 事件模型（可选）
	Router         *Router
	HealthConfig   source.HealthConfig
	MirrorChannels []string // 全量镜像渠道（追加到每个源的 channels）
	Role           string   // active|standby|admin
}

// SourceConfig 源配置
type SourceConfig struct {
	Name            string
	Type            string
	URL             string
	Interval        int      // 间隔调度（秒）
	Schedule        []string // 定时调度（HH:MM格式）
	Channels        []string
	AIEnhance       bool
	TradingDaysOnly bool
	DeliveryMode    string
	BriefingTarget  string
	Enabled         *bool
	Options         map[string]interface{}
	Routing         *config.SourceRoutingConfig
}

// withMirror 在渠道列表后追加全量镜像渠道（去重）。用于把所有新闻同时镜像到
// 额外渠道，并享受与正式渠道相同的过滤（去重/降噪）。
func (e *NewsEngine) withMirror(channels []string) []string {
	if len(e.mirrorChannels) == 0 {
		return channels
	}
	out := append([]string(nil), channels...)
	for _, m := range e.mirrorChannels {
		seen := false
		for _, c := range out {
			if c == m {
				seen = true
				break
			}
		}
		if !seen {
			out = append(out, m)
		}
	}
	return out
}

// NewNewsEngine 创建新闻引擎
func NewNewsEngine(cfg NewsEngineConfig) (*NewsEngine, error) {
	for _, srcCfg := range cfg.Sources {
		if srcCfg.Routing != nil {
			if _, ok := cfg.DigestStore.(digest.RoutedStore); !ok {
				return nil, fmt.Errorf("create source %s failed: typed routing requires routed digest store", srcCfg.Name)
			}
		}
	}
	// 初始化健康监控器
	var healthMonitor *source.HealthMonitor
	if cfg.HealthConfig.Enabled {
		healthMonitor = source.NewHealthMonitor(cfg.HealthConfig)
	}

	e := &NewsEngine{
		sources:           make(map[string]source.Source),
		filters:           cfg.FilterChain,
		store:             cfg.Store,
		digestStore:       cfg.DigestStore,
		newsStore:         cfg.NewsStore,
		quoteStore:        cfg.QuoteStore,
		enhancer:          cfg.Enhancer,
		asyncEval:         cfg.AsyncEval,
		events:            cfg.Events,
		router:            cfg.Router,
		mirrorChannels:    cfg.MirrorChannels,
		role:              cfg.Role,
		retryQueue:        filter.NewRetryQueue(500, 10), // 最多500条，最多重试10次
		healthMonitor:     healthMonitor,
		sourceCancels:     make(map[string]context.CancelFunc),
		sourceDones:       make(map[string]chan struct{}),
		sourceGenerations: make(map[string]uint64),
		sourceGates:       make(map[string]*sourceOperationGate),
	}

	// 初始化源
	for _, srcCfg := range cfg.Sources {
		src, err := e.constructSource(srcCfg)
		if err != nil {
			for _, created := range e.sources {
				closeSource(created)
			}
			return nil, fmt.Errorf("create source %s failed: %w", srcCfg.Name, err)
		}

		e.sources[srcCfg.Name] = src
		e.sourceGenerations[srcCfg.Name] = 1
		e.sourceGates[srcCfg.Name] = &sourceOperationGate{}
		e.sourceInfos = append(e.sourceInfos, newsSourceInfo{
			name:            srcCfg.Name,
			interval:        srcCfg.Interval,
			schedule:        srcCfg.Schedule,
			channels:        srcCfg.Channels,
			aiEnhance:       srcCfg.AIEnhance,
			tradingDaysOnly: srcCfg.TradingDaysOnly,
			deliveryMode:    deliveryMode(srcCfg.DeliveryMode),
			briefingTarget:  digest.Briefing(srcCfg.BriefingTarget),
			routing:         srcCfg.Routing.DeepCopy(),
		})

		e.registerSourceHealth(srcCfg)
	}

	// 事件版次成员在源构造完成后注入只读视图（session 会向成员转发）。
	if cfg.Events != nil {
		for _, src := range e.sources {
			if setter, ok := src.(source.EventReaderSetter); ok {
				setter.SetEventReader(cfg.Events)
			}
		}
	}

	return e, nil
}

// FetchOnly 同步拉取指定源并返回消息(不推送)。主动拉取入口:
// 用户随时查看某个源当前会产出什么,不等定时调度。
// 跳过健康 ShouldSkip 与 generation fence——主动拉取即执行。
// ctx 用于调用方限时(如 API handler 90s);源内部有自身的超时控制。
func (e *NewsEngine) FetchOnly(ctx context.Context, name string) ([]*model.Message, error) {
	e.sourceMu.Lock()
	if !e.running {
		e.sourceMu.Unlock()
		return nil, ErrEngineStopped
	}
	src, ok := e.sources[name]
	if !ok {
		e.sourceMu.Unlock()
		return nil, fmt.Errorf("source not found: %s", name)
	}
	srcGate := e.sourceGates[name]
	var selected newsSourceInfo
	for _, info := range e.sourceInfos {
		if info.name == name {
			selected = info
			break
		}
	}
	e.sourceMu.Unlock()
	if selected.name == "" {
		return nil, fmt.Errorf("source info not found: %s", name)
	}

	// 并发门:同一源同时只允许一个主动拉取(简报源含 LLM 调用与 digest 租约,
	// 双跑会双倍消耗并争用租约)。同时持有 srcGate 读锁防止并发 RemoveSource/Reload 关闭源。
	gate, _ := e.fetchGates.LoadOrStore(name, &sync.Mutex{})
	gate.(*sync.Mutex).Lock()
	defer gate.(*sync.Mutex).Unlock()
	if srcGate != nil {
		srcGate.mu.RLock()
		defer srcGate.mu.RUnlock()
	}

	startTime := time.Now()
	fetchCtx := ctx
	if fetchCtx == nil {
		fetchCtx = selected.ctx
	}
	if fetchCtx == nil {
		fetchCtx = e.ctx
	}
	if fetchCtx == nil {
		fetchCtx = context.Background()
	}
	var messages []*model.Message
	var err error
	if fetcher, ok := src.(source.ContextFetcher); ok {
		messages, err = fetcher.FetchContext(fetchCtx)
	} else {
		messages, err = src.Fetch()
	}
	latency := time.Since(startTime)

	if err != nil {
		if e.healthMonitor != nil {
			e.healthMonitor.RecordFailure(src.Name(), err)
		}
		metrics.SourceFetchTotal.WithLabelValues(src.Name(), "error").Inc()
		metrics.SourceFetchDuration.WithLabelValues(src.Name()).Observe(latency.Seconds())
		return nil, err
	}
	// 健康语义:有产出才算成功;0 条(304/空源)不更新成功率，
	// 但高频源连续空转要单独计数（上游停更/过滤过严不会报错）。
	if e.healthMonitor != nil {
		if len(messages) > 0 {
			e.healthMonitor.RecordSuccess(src.Name(), latency, len(messages))
		} else {
			e.healthMonitor.RecordEmpty(src.Name())
		}
	}
	metrics.SourceFetchTotal.WithLabelValues(src.Name(), "success").Inc()
	metrics.SourceFetchDuration.WithLabelValues(src.Name()).Observe(latency.Seconds())
	metrics.SourceMessagesTotal.WithLabelValues(src.Name()).Add(float64(len(messages)))
	return messages, nil
}

// TriggerSource 手动触发指定源（测试用）
func (e *NewsEngine) TriggerSource(name string) error {
	e.sourceMu.Lock()
	if !e.running {
		e.sourceMu.Unlock()
		return ErrEngineStopped
	}
	src, ok := e.sources[name]
	if !ok {
		e.sourceMu.Unlock()
		return fmt.Errorf("source not found: %s", name)
	}
	var selected newsSourceInfo
	for _, info := range e.sourceInfos {
		if info.name == name {
			selected = info
			break
		}
	}
	if selected.name == "" {
		e.sourceMu.Unlock()
		return fmt.Errorf("source info not found: %s", name)
	}
	selected.ctx = e.ctx
	generation := e.sourceGenerations[name]
	e.wg.Add(1)
	e.sourceMu.Unlock()
	go func() {
		defer e.wg.Done()
		e.fetchAndDispatchGeneration(src, selected, generation)
	}()
	return nil
}

// GetQuoteStore 获取行情存储
func (e *NewsEngine) GetQuoteStore() *store.QuoteStore {
	return e.quoteStore
}

// InjectLLM 向所有实现 LLMSettable 接口的源注入 LLM Provider
// 在 bootstrap 阶段由 InitLLM 调用, 聚合报告源通过此机制启用 AI 总结
func (e *NewsEngine) InjectLLM(provider llm.Provider) {
	if provider == nil {
		return
	}
	count := 0
	e.sourceMu.Lock()
	e.llmProvider = provider
	for name, src := range e.sources {
		if settable, ok := src.(source.LLMSettable); ok {
			settable.SetLLMProvider(provider)
			count++
			slog.Debug("llm injected", "source", name)
		}
	}
	e.sourceMu.Unlock()
	if count > 0 {
		slog.Info("llm injected to sources", "count", count)
	}
}

// InjectMarketService 向所有实现 SetMarketService 接口的源注入平台共享的带缓存行情服务。
func (e *NewsEngine) InjectMarketService(svc market.Service) {
	if svc == nil {
		return
	}
	count := 0
	e.sourceMu.Lock()
	e.marketService = svc
	for name, src := range e.sources {
		if setter, ok := src.(interface{ SetMarketService(market.Service) }); ok {
			setter.SetMarketService(svc)
			count++
			slog.Debug("market service injected", "source", name)
		}
	}
	e.sourceMu.Unlock()
	if count > 0 {
		slog.Info("market service injected to sources", "count", count)
	}
}

// Start 启动引擎
func (e *NewsEngine) Start(ctx context.Context) {
	e.sourceMu.Lock()
	defer e.sourceMu.Unlock()
	e.ctx, e.cancelFunc = context.WithCancel(ctx)
	e.directMu.Lock()
	e.directCtx, e.directCancel = context.WithCancel(context.WithoutCancel(ctx))
	e.directInitialized = true
	e.directAccepting = true
	e.directMu.Unlock()
	e.running = true
	e.sourceCancels = make(map[string]context.CancelFunc)
	e.sourceDones = make(map[string]chan struct{})

	slog.Info("newsengine starting", "role", e.runtimeRole())
	if role := e.runtimeRole(); role != config.RoleActive {
		// standby/admin 只读：不摄入、不投递、不生成简报。进程仍在 running，
		// launchd 与健康探针都看不出异常——曾因启动脚本注入 standby 静默一整天
		// 零推送。显式告警，避免「启动了但没推送」再次无声发生。
		slog.Warn("news engine is NOT active: ingestion and delivery are disabled",
			"role", role,
			"hint", "需要本机推送时设 NIMBUS_RUNTIME_ROLE=active 或 runtime.role: active 并重启；同一时刻只能有一个 active 实例")
	}

	// 设置补推队列的分发函数
	e.retryQueue.SetDispatcher(func(ctx context.Context, msg *model.Message, sinks []string) error {
		if e.router != nil {
			return e.router.DispatchNews(ctx, msg, sinks)
		}
		return nil
	})

	// 为频控过滤器设置补推队列
	if e.filters != nil {
		for _, f := range e.filters.GetFilters() {
			if rf, ok := f.(*filter.RatelimitFilter); ok {
				rf.SetRetryQueue(e.retryQueue)
			}
		}
	}

	e.startActiveWorkersLocked()

	slog.Info("newsengine started", "sources", len(e.sources), "role", e.runtimeRole())
}

// runtimeRole 返回生效角色，空值按 active 处理（老配置无 runtime 段）。
func (e *NewsEngine) runtimeRole() string {
	if e.role == "" {
		return config.RoleActive
	}
	return e.role
}

// Role 返回当前运行角色，供 API 判定只读/可触发。
func (e *NewsEngine) Role() string { return e.runtimeRole() }

// startActiveWorkersLocked 启动仅 active 角色才需要的后台工作。
// standby/admin 只保留 FetchOnly 所需的状态，不摄入、不投递、不生成版次。
func (e *NewsEngine) startActiveWorkersLocked() {
	if e.runtimeRole() != config.RoleActive || e.activeStarted {
		return
	}
	e.activeStarted = true

	// 启动源调度（每个源使用独立 context，支持热启停）
	for _, info := range e.sourceInfos {
		src := e.sources[info.name]
		e.startSourceGoroutine(src, info, e.sourceGenerations[info.name])
	}

	// 启动补推处理协程
	e.wg.Add(1)
	go e.runRetryProcessor()
	if _, ok := e.digestStore.(digest.RoutedStore); ok {
		e.wg.Add(1)
		go e.runDirectRecovery()
	}

	// 启动异步 AI 评估器
	if e.asyncEval != nil {
		e.asyncEval.Start(e.ctx)
	}
}

// Promote 把 standby 提升为 active：开始摄入与投递。只允许人工触发（无自动选主）。
// 返回 false 表示当前不是可提升的 standby 状态。
func (e *NewsEngine) Promote() bool {
	e.sourceMu.Lock()
	defer e.sourceMu.Unlock()
	if !e.running || e.runtimeRole() != config.RoleStandby {
		return false
	}
	e.role = config.RoleActive
	e.startActiveWorkersLocked()
	slog.Info("newsengine promoted to active", "sources", len(e.sources))
	return true
}

// Stop 停止引擎
func (e *NewsEngine) Stop() {
	slog.Info("newsengine stopping")
	// Fence new direct sends before stopping source/recovery scheduling. Add and
	// Wait are serialized by directMu, so no direct work can join after the
	// graceful drain begins.
	e.directMu.Lock()
	e.directAccepting = false
	e.directMu.Unlock()

	e.sourceMu.Lock()
	e.running = false
	cancel := e.cancelFunc
	sources := make([]source.Source, 0, len(e.sources))
	for _, src := range e.sources {
		sources = append(sources, src)
	}
	e.sourceMu.Unlock()

	if cancel != nil {
		cancel()
	}

	directDone := make(chan struct{})
	go func() {
		e.directWG.Wait()
		close(directDone)
	}()
	select {
	case <-directDone:
	case <-time.After(500 * time.Millisecond):
		e.directMu.Lock()
		if e.directCancel != nil {
			e.directCancel()
		}
		e.directMu.Unlock()
		// All production Source and Channel implementations must honor their
		// context or internal timeout. Resource owners close channels and Bolt
		// immediately after Stop, so tracked work must drain before we return.
		<-directDone
	}
	e.directMu.Lock()
	if e.directCancel != nil {
		e.directCancel()
	}
	e.directCtx = nil
	e.directCancel = nil
	e.directMu.Unlock()

	// Direct recovery is part of the main group. Guarantee the drain before
	// stopping asyncEval and closing sources so no goroutine can Submit() to a
	// closed queue or access closed channels/BoltDB.
	e.wg.Wait()
	if e.asyncEval != nil {
		e.asyncEval.Stop()
	}
	for _, src := range sources {
		closeSource(src)
	}

	slog.Info("newsengine stopped")
}

// GetNewsStore 获取新闻存储
func (e *NewsEngine) GetNewsStore() *store.NewsStore {
	return e.newsStore
}

// GetHealthMonitor 获取健康监控器
func (e *NewsEngine) GetHealthMonitor() *source.HealthMonitor {
	return e.healthMonitor
}

// EventEngine 返回事件模型引擎（未启用时为 nil）。
func (e *NewsEngine) EventEngine() *event.Engine {
	return e.events
}

// SetHealthNotifier 设置健康通知器
func (e *NewsEngine) SetHealthNotifier(notifier source.HealthNotifier) {
	if e.healthMonitor != nil {
		e.healthMonitor.SetNotifier(notifier)
	}
}

// GetRetryQueueStats 获取补推队列统计
func (e *NewsEngine) GetRetryQueueStats() filter.RetryQueueStats {
	if e.retryQueue != nil {
		return e.retryQueue.GetStats()
	}
	return filter.RetryQueueStats{}
}

// GetDigestDeliverySnapshot exposes delivery health separately from fetch health.
func (e *NewsEngine) GetDigestDeliverySnapshot() DigestDeliverySnapshot {
	if e.router == nil {
		return DigestDeliverySnapshot{}
	}
	return e.router.DigestDeliverySnapshot()
}

func (e *NewsEngine) GetDigestAdminStore() digest.AdminStore {
	if e.router == nil {
		return nil
	}
	return e.router.DigestAdminStore()
}

func (e *NewsEngine) WakeDigestDelivery() {
	if e.router != nil {
		e.router.WakeDigestDelivery()
	}
}

// GetRatelimitStats 获取频控统计
func (e *NewsEngine) GetRatelimitStats() map[string]interface{} {
	if e.filters == nil {
		return nil
	}

	for _, f := range e.filters.GetFilters() {
		if rf, ok := f.(*filter.RatelimitFilter); ok {
			return rf.GetRatelimitStats().GetSummary()
		}
	}
	return nil
}

// GetSchedule 返回所有定时调度源的调度信息
func (e *NewsEngine) GetSchedule() []SourceSchedule {
	e.sourceMu.Lock()
	defer e.sourceMu.Unlock()
	var result []SourceSchedule
	for _, info := range e.sourceInfos {
		if len(info.schedule) == 0 {
			continue
		}
		src, ok := e.sources[info.name]
		if !ok {
			continue
		}
		result = append(result, SourceSchedule{
			Name:     info.name,
			Type:     src.Type(),
			Schedule: info.schedule,
		})
	}
	return result
}

