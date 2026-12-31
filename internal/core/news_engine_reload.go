package core

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/Ricaardo/nimbus-os/datasources/market"
	"github.com/Ricaardo/nimbus-os/news/internal/config"
	"github.com/Ricaardo/nimbus-os/news/internal/digest"
	"github.com/Ricaardo/nimbus-os/news/internal/llm"
	"github.com/Ricaardo/nimbus-os/news/internal/source"
	"github.com/Ricaardo/nimbus-os/news/internal/store"
)

// === 热更新支持 ===

// IsSourceRunning 检查数据源是否在运行
func (e *NewsEngine) IsSourceRunning(name string) bool {
	e.sourceMu.Lock()
	defer e.sourceMu.Unlock()
	_, running := e.sourceCancels[name]
	return running
}

// EnableSource 启用数据源（恢复 goroutine）
func (e *NewsEngine) EnableSource(name string) error {
	e.sourceMu.Lock()
	defer e.sourceMu.Unlock()

	src, exists := e.sources[name]
	if !exists {
		return fmt.Errorf("source %s not found", name)
	}

	if _, running := e.sourceCancels[name]; running {
		return nil
	}

	// 找到对应的 info
	for _, info := range e.sourceInfos {
		if info.name == name {
			e.startSourceGoroutine(src, info, e.sourceGenerations[name])
			slog.Info("source enabled", "name", name)
			return nil
		}
	}
	return fmt.Errorf("source info not found for %s", name)
}

// DisableSource 禁用数据源（停止 goroutine）
func (e *NewsEngine) DisableSource(name string) error {
	e.sourceMu.Lock()
	defer e.sourceMu.Unlock()

	cancel, running := e.sourceCancels[name]
	if !running {
		return nil
	}

	cancel()
	delete(e.sourceCancels, name)
	slog.Info("source disabled", "name", name)
	return nil
}

// AddSource 热添加新数据源
func (e *NewsEngine) AddSource(cfg SourceConfig) error {
	change, err := e.PrepareSourceChange(cfg)
	if err != nil {
		return err
	}
	if change.existed {
		change.Abort()
		return fmt.Errorf("%w: source %s already exists", ErrSourceConflict, cfg.Name)
	}
	return change.Activate()
}

func (e *NewsEngine) constructSource(cfg SourceConfig) (source.Source, error) {
	return e.constructSourceWithProvider(cfg, e.llmProvider)
}

func (e *NewsEngine) constructSourceWithProvider(cfg SourceConfig, provider llm.Provider) (source.Source, error) {
	src, err := source.Create(source.Config{
		Name:     cfg.Name,
		Type:     cfg.Type,
		URL:      cfg.URL,
		Interval: cfg.Interval,
		Sinks:    cfg.Channels,
		Options:  cfg.Options,
	})
	if err != nil {
		return nil, err
	}
	if e.newsStore != nil {
		if ns, ok := src.(interface{ SetNewsStore(*store.NewsStore) }); ok {
			ns.SetNewsStore(e.newsStore)
		}
	}
	if e.digestStore != nil {
		if ds, ok := src.(interface{ SetDigestStore(digest.Store) }); ok {
			ds.SetDigestStore(e.digestStore)
		}
	}
	if provider != nil {
		if settable, ok := src.(source.LLMSettable); ok {
			settable.SetLLMProvider(provider)
		}
	}
	if e.events != nil {
		if setter, ok := src.(source.EventReaderSetter); ok {
			setter.SetEventReader(e.events)
		}
	}
	if e.marketService != nil {
		if setter, ok := src.(interface{ SetMarketService(market.Service) }); ok {
			setter.SetMarketService(e.marketService)
		}
	}
	return src, nil
}

func sourceInfoFromConfig(cfg SourceConfig) newsSourceInfo {
	return newsSourceInfo{
		name:            cfg.Name,
		interval:        cfg.Interval,
		schedule:        cfg.Schedule,
		channels:        cfg.Channels,
		aiEnhance:       cfg.AIEnhance,
		tradingDaysOnly: cfg.TradingDaysOnly,
		deliveryMode:    deliveryMode(cfg.DeliveryMode),
		briefingTarget:  digest.Briefing(cfg.BriefingTarget),
		routing:         cfg.Routing.DeepCopy(),
	}
}

// PrepareSourceChange constructs and injects a source without mutating runtime state.
func (e *NewsEngine) PrepareSourceChange(cfg SourceConfig) (*PreparedSourceChange, error) {
	if cfg.Name == "" || (sourceConfigEnabled(cfg) && !knownSourceType(cfg.Type)) {
		return nil, fmt.Errorf("%w: source name or type", ErrSourceValidation)
	}
	if cfg.Routing != nil {
		if _, ok := e.digestStore.(digest.RoutedStore); !ok {
			return nil, fmt.Errorf("%w: typed routing requires routed digest store", ErrSourceValidation)
		}
	}
	var src source.Source
	var err error
	if sourceConfigEnabled(cfg) {
		e.sourceMu.Lock()
		provider := e.llmProvider
		e.sourceMu.Unlock()
		src, err = e.constructSourceWithProvider(cfg, provider)
		if err != nil {
			return nil, fmt.Errorf("create source %s failed: %w", cfg.Name, err)
		}
	}
	e.sourceMu.Lock()
	if e.sourceGates == nil {
		e.sourceGates = make(map[string]*sourceOperationGate)
	}
	gate := e.sourceGates[cfg.Name]
	if gate == nil {
		gate = &sourceOperationGate{}
		if e.sources[cfg.Name] != nil {
			e.sourceGates[cfg.Name] = gate
		}
	}
	change := &PreparedSourceChange{
		engine: e, cfg: cfg, src: src, info: sourceInfoFromConfig(cfg),
		old: e.sources[cfg.Name], generation: e.sourceGenerations[cfg.Name],
		gate: gate,
	}
	change.existed = change.old != nil
	e.sourceMu.Unlock()
	return change, nil
}

func knownSourceType(sourceType string) bool {
	for _, registered := range source.ListTypes() {
		if registered == sourceType {
			return true
		}
	}
	return false
}

func (c *PreparedSourceChange) Activate() error {
	if c == nil || c.engine == nil || (sourceConfigEnabled(c.cfg) && c.src == nil) || c.activated {
		return fmt.Errorf("%w: invalid prepared source change", ErrSourceConflict)
	}
	e := c.engine
	e.sourceMu.Lock()
	current, exists := e.sources[c.cfg.Name]
	if exists != c.existed || current != c.old || e.sourceGenerations[c.cfg.Name] != c.generation {
		e.sourceMu.Unlock()
		return fmt.Errorf("%w: source %s", ErrSourceConflict, c.cfg.Name)
	}
	oldCancel := e.sourceCancels[c.cfg.Name]
	e.sourceMu.Unlock()
	if oldCancel != nil {
		oldCancel()
	}

	c.gate.mu.Lock()
	e.sourceMu.Lock()
	current, exists = e.sources[c.cfg.Name]
	if exists != c.existed || current != c.old || e.sourceGenerations[c.cfg.Name] != c.generation {
		e.sourceMu.Unlock()
		c.gate.mu.Unlock()
		return fmt.Errorf("%w: source %s", ErrSourceConflict, c.cfg.Name)
	}
	oldCancel, oldRunning := e.sourceCancels[c.cfg.Name]
	oldDone := e.sourceDones[c.cfg.Name]
	e.sourceGenerations[c.cfg.Name] = c.generation + 1
	e.sourceGates[c.cfg.Name] = c.gate
	if sourceConfigEnabled(c.cfg) {
		e.sources[c.cfg.Name] = c.src
	} else {
		delete(e.sources, c.cfg.Name)
	}
	replaced := false
	for i := range e.sourceInfos {
		if e.sourceInfos[i].name == c.cfg.Name {
			if sourceConfigEnabled(c.cfg) {
				e.sourceInfos[i] = c.info
			} else {
				e.sourceInfos = append(e.sourceInfos[:i], e.sourceInfos[i+1:]...)
			}
			replaced = true
			break
		}
	}
	if !replaced && sourceConfigEnabled(c.cfg) {
		e.sourceInfos = append(e.sourceInfos, c.info)
	}
	if oldRunning {
		delete(e.sourceCancels, c.cfg.Name)
		delete(e.sourceDones, c.cfg.Name)
	}
	e.registerSourceHealth(c.cfg)
	if sourceConfigEnabled(c.cfg) && e.running && e.runtimeRole() == config.RoleActive && (!c.existed || oldRunning) {
		e.startSourceGoroutine(c.src, c.info, e.sourceGenerations[c.cfg.Name])
	}
	c.activated = true
	e.sourceMu.Unlock()
	c.gate.mu.Unlock()
	closeSourceAfter(c.old, oldDone)
	slog.Info("source activated", "name", c.cfg.Name)
	return nil
}

func (c *PreparedSourceChange) Abort() {
	if c == nil || c.activated || c.src == nil {
		return
	}
	closeSource(c.src)
	c.src = nil
}

func closeSource(src source.Source) {
	if closer, ok := src.(interface{ Close() error }); ok {
		_ = closer.Close()
	}
}

func closeSourceAfter(src source.Source, done <-chan struct{}) {
	if src == nil {
		return
	}
	if done == nil {
		closeSource(src)
		return
	}
	go func() {
		<-done
		closeSource(src)
	}()
}

func sourceConfigEnabled(cfg SourceConfig) bool {
	return cfg.Enabled == nil || *cfg.Enabled
}

func (e *NewsEngine) registerSourceHealth(cfg SourceConfig) {
	if e.healthMonitor == nil {
		return
	}
	if !sourceConfigEnabled(cfg) {
		e.healthMonitor.RegisterSource(cfg.Name)
		_ = e.healthMonitor.SetSourceStatus(cfg.Name, source.StatusDisabled)
		return
	}
	if len(cfg.Schedule) > 0 {
		e.healthMonitor.RegisterScheduledSource(cfg.Name)
		return
	}
	e.healthMonitor.RegisterSourceWithInterval(cfg.Name, time.Duration(cfg.Interval)*time.Second)
	health := e.healthMonitor.GetHealth(cfg.Name)
	if health != nil && (health.Status == source.StatusAwaitingSchedule || health.Status == source.StatusDisabled) {
		_ = e.healthMonitor.SetSourceStatus(cfg.Name, source.StatusHealthy)
	}
}

func (e *NewsEngine) isCurrentSource(name string, src source.Source, generation uint64) bool {
	e.sourceMu.Lock()
	defer e.sourceMu.Unlock()
	return e.sources[name] == src && e.sourceGenerations[name] == generation
}

func (e *NewsEngine) beginSourceEffects(name string, src source.Source, generation uint64) (func(), bool) {
	if generation == 0 {
		return func() {}, true
	}
	e.sourceMu.Lock()
	gate := e.sourceGates[name]
	if gate == nil {
		if e.sourceGates == nil {
			e.sourceGates = make(map[string]*sourceOperationGate)
		}
		gate = &sourceOperationGate{}
		e.sourceGates[name] = gate
	}
	e.sourceMu.Unlock()

	gate.mu.RLock()
	e.sourceMu.Lock()
	current := e.sources[name] == src && e.sourceGenerations[name] == generation
	e.sourceMu.Unlock()
	if !current {
		gate.mu.RUnlock()
		return func() {}, false
	}
	return gate.mu.RUnlock, true
}

func deliveryMode(mode string) string {
	if mode == "" {
		return "direct"
	}
	return mode
}

// RemoveSource 热移除数据源
func (e *NewsEngine) RemoveSource(name string) error {
	e.sourceMu.Lock()
	old := e.sources[name]
	generation := e.sourceGenerations[name]
	gate := e.sourceGates[name]
	if gate == nil {
		gate = &sourceOperationGate{}
	}
	cancel := e.sourceCancels[name]
	e.sourceMu.Unlock()
	if cancel != nil {
		cancel()
	}

	gate.mu.Lock()
	e.sourceMu.Lock()
	if e.sources[name] != old || e.sourceGenerations[name] != generation {
		e.sourceMu.Unlock()
		gate.mu.Unlock()
		return fmt.Errorf("%w: source %s", ErrSourceConflict, name)
	}
	delete(e.sourceCancels, name)
	done := e.sourceDones[name]
	delete(e.sourceDones, name)
	e.sourceGenerations[name]++
	if e.sourceGates == nil {
		e.sourceGates = make(map[string]*sourceOperationGate)
	}
	e.sourceGates[name] = gate
	delete(e.sources, name)

	// 从 sourceInfos 移除
	for i, info := range e.sourceInfos {
		if info.name == name {
			e.sourceInfos = append(e.sourceInfos[:i], e.sourceInfos[i+1:]...)
			break
		}
	}
	e.sourceMu.Unlock()
	gate.mu.Unlock()
	closeSourceAfter(old, done)

	slog.Info("source removed", "name", name)
	return nil
}

// ReloadSource 热重载数据源（停止旧→创建新→启动）
func (e *NewsEngine) ReloadSource(cfg SourceConfig) error {
	change, err := e.PrepareSourceChange(cfg)
	if err != nil {
		return err
	}
	if !change.existed {
		change.Abort()
		return fmt.Errorf("%w: source %s", ErrSourceNotFound, cfg.Name)
	}
	return change.Activate()
}

// startSourceGoroutine 为单个源启动调度 goroutine（需持有 sourceMu）
func (e *NewsEngine) startSourceGoroutine(src source.Source, info newsSourceInfo, generation uint64) {
	srcCtx, cancel := context.WithCancel(e.ctx)
	info.ctx = srcCtx
	if e.sourceDones == nil {
		e.sourceDones = make(map[string]chan struct{})
	}
	e.sourceCancels[info.name] = cancel
	done := make(chan struct{})
	e.sourceDones[info.name] = done

	e.wg.Add(1)
	if len(info.schedule) > 0 {
		go e.runScheduledSourceWithCtx(srcCtx, src, info, generation, done)
	} else {
		go e.runIntervalSourceWithCtx(srcCtx, src, info, generation, done)
	}
}
