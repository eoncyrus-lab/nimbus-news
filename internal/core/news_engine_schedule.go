package core

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/Ricaardo/nimbus-os/news/internal/digest"
	"github.com/Ricaardo/nimbus-os/news/internal/filter"
	"github.com/Ricaardo/nimbus-os/news/internal/model"
	"github.com/Ricaardo/nimbus-os/news/internal/source"
)

func (e *NewsEngine) runDirectRecovery() {
	defer e.wg.Done()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		e.recoverPendingDirect()
		select {
		case <-e.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (e *NewsEngine) recoverPendingDirect() {
	routedStore, ok := e.digestStore.(digest.RoutedStore)
	if !ok || e.ctx == nil {
		return
	}
	for processed := 0; processed < 100 && e.ctx.Err() == nil; processed++ {
		claims, err := routedStore.ClaimPendingDirect(e.ctx, 1, time.Minute)
		if err != nil {
			if e.ctx.Err() == nil {
				slog.Error("claim pending direct routes failed", "error", err)
			}
			return
		}
		if len(claims) == 0 {
			return
		}
		claim := claims[0]
		ok := e.runDirectClaim(e.ctx, routedStore, claim)
		// 成功发送本身不打日志（渠道只在失败时 Warn），补发尤其需要一行可自证
		// 记录：否则「投递失败后到底补发没有」只能靠翻 Bolt 状态。
		if claim.Attempts > 0 {
			slog.Info("direct claim recovery result",
				"source", claim.Source,
				"message_id", claim.MessageID,
				"channels", claim.Channels,
				"attempt", claim.Attempts,
				"delivered", ok)
		}
	}
}

func (e *NewsEngine) runDirectClaim(fallback context.Context, routedStore digest.RoutedStore, claim digest.DirectClaim) bool {
	e.directMu.Lock()
	if e.directInitialized && !e.directAccepting {
		e.directMu.Unlock()
		releaseCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := routedStore.ReleaseDirect(releaseCtx, claim.Source, claim.MessageID, claim.Token)
		cancel()
		if err != nil {
			slog.Error("release fenced direct claim failed", "source", claim.Source, "error", err)
		}
		return false
	}
	e.directWG.Add(1)
	ctx := e.directCtx
	if ctx == nil {
		ctx = fallback
	}
	e.directMu.Unlock()
	defer e.directWG.Done()
	return e.deliverDirectClaim(ctx, routedStore, claim)
}

// runIntervalSourceWithCtx 运行间隔调度的源（使用独立 context）
func (e *NewsEngine) runIntervalSourceWithCtx(ctx context.Context, src source.Source, info newsSourceInfo, generation uint64, done chan struct{}) {
	defer e.wg.Done()
	defer close(done)

	interval := time.Duration(info.interval) * time.Second
	if interval <= 0 {
		interval = 120 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	slog.Info("source scheduled", "name", info.name, "interval", interval)

	// 首次执行
	e.fetchAndDispatchGeneration(src, info, generation)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.fetchAndDispatchGeneration(src, info, generation)
		}
	}
}

// runScheduledSourceWithCtx 运行定时调度的源（使用独立 context）
func (e *NewsEngine) runScheduledSourceWithCtx(ctx context.Context, src source.Source, info newsSourceInfo, generation uint64, done chan struct{}) {
	defer e.wg.Done()
	defer close(done)

	slog.Info("source scheduled by time", "name", info.name, "schedule", info.schedule)

	// 跳过非交易日（仅对设置了 trading_days_only 的源生效）
	if info.tradingDaysOnly && isNonTradingDay(time.Now()) {
		slog.Debug("source skipped: non-trading day", "source", info.name)
		return
	}

	// 启动时做补推判断：仅当今天存在已过去且尚未记录运行过的时间槽时才补跑一次，
	// 避免进程重启导致同一时间槽被重复推送
	e.runScheduleCatchUpGeneration(src, info, generation)

	for {
		nextRun, slot := e.calculateNextScheduledTime(info.schedule)
		waitDuration := time.Until(nextRun)

		slog.Debug("source next run", "name", info.name, "next_run", nextRun.Format("15:04:05"), "in", waitDuration)

		select {
		case <-ctx.Done():
			return
		case <-time.After(waitDuration):
			// 过了午夜可能滚入非交易日，再次检查
			if info.tradingDaysOnly && isNonTradingDay(time.Now()) {
				slog.Debug("source skipped: non-trading day", "source", info.name)
				continue
			}
			if e.fetchAndDispatchGeneration(src, info, generation) {
				e.markScheduleRun(info.name, nextRun, slot)
			}
		}
	}
}

// isNonTradingDay 判断是否为非交易日（简化：仅判周末）
func isNonTradingDay(t time.Time) bool {
	wd := t.Weekday()
	return wd == time.Saturday || wd == time.Sunday
}

// runScheduleCatchUp 启动时的补推逻辑。若无可用 store（如测试环境），退化为旧行为：
// 启动时总是抓取一次。否则只在今天存在已过去且尚未标记运行过的最近时间槽时补跑一次。
func (e *NewsEngine) runScheduleCatchUp(src source.Source, info newsSourceInfo) {
	e.runScheduleCatchUpGeneration(src, info, 0)
}

func (e *NewsEngine) runScheduleCatchUpGeneration(src source.Source, info newsSourceInfo, generation uint64) {
	if e.store == nil {
		slog.Info("source initial fetch", "name", info.name)
		e.fetchAndDispatchGeneration(src, info, generation)
		return
	}

	slot, has := e.mostRecentPastSlot(info.schedule)
	if !has {
		slog.Info("schedule catch-up skipped", "name", info.name)
		return
	}

	dateStr := time.Now().Format("2006-01-02")
	key := e.scheduleRunKey(info.name, dateStr, slot)
	already, err := e.store.Exists(sourceStateBucket, key)
	if err != nil {
		slog.Warn("schedule catch-up check failed", "name", info.name, "error", err)
	}
	if already {
		slog.Info("schedule catch-up skipped", "name", info.name)
		return
	}

	// 补推只回放「今天已过去的最近一个」时间槽（见 mostRecentPastSlot），更早的
	// 时段不会单独重跑：定时源抓的是 time.Now() 的当前快照，回放历史 slot 会
	// 生成贴着旧标签的当前数据。这里把被放弃的 slot 显式列出来，让「漏推了哪些」
	// 在日志里可查，而不是无声消失。仅在确实要补跑时打，避免每次重启都误报。
	if past := pastSlotsAt(info.schedule, time.Now()); len(past) > 1 {
		skipped := make([]string, 0, len(past)-1)
		for _, p := range past {
			if p != slot {
				skipped = append(skipped, p)
			}
		}
		slog.Warn("schedule catch-up skips earlier slots",
			"name", info.name,
			"replayed", slot,
			"skipped", skipped,
			"hint", "这些今日已过的时段不会单独补推；定时简报按当前快照生成，请勿手工回放")
	}

	slog.Info("schedule catch-up run", "name", info.name, "slot", slot)
	if e.fetchAndDispatchGeneration(src, info, generation) {
		if err := e.store.Set(sourceStateBucket, key, 24*time.Hour); err != nil {
			slog.Warn("mark schedule run failed", "name", info.name, "error", err)
		}
	}
}

// scheduleRunKey 生成定时源某个日期、某个时间槽的存储键
func (e *NewsEngine) scheduleRunKey(sourceName, date, slot string) string {
	return fmt.Sprintf("s|%s|%s|%s", sourceName, date, slot)
}

// markScheduleRun 标记某个定时源的时间槽已完成一次运行（成功抓取，即便0条消息也算）
func (e *NewsEngine) markScheduleRun(sourceName string, at time.Time, slot string) {
	if e.store == nil || slot == "" {
		return
	}
	key := e.scheduleRunKey(sourceName, at.Format("2006-01-02"), slot)
	if err := e.store.Set(sourceStateBucket, key, 24*time.Hour); err != nil {
		slog.Warn("mark schedule run failed", "name", sourceName, "error", err)
	}
}

// mostRecentPastSlot 返回今天已过去的时间槽中最近的一个（HH:MM 格式）
func (e *NewsEngine) mostRecentPastSlot(schedule []string) (string, bool) {
	return mostRecentPastSlotAt(schedule, time.Now())
}

// pastSlotsAt 返回今天已过去的时间槽（HH:MM，按时间升序），供补推日志列明
// 哪些时段被放弃。解析规则与 mostRecentPastSlotAt 保持一致。
func pastSlotsAt(schedule []string, now time.Time) []string {
	type slotTime struct {
		label string
		at    time.Time
	}
	loc := now.Location()
	var past []slotTime
	for _, t := range schedule {
		var hour, minute int
		if _, err := fmt.Sscanf(t, "%d:%d", &hour, &minute); err != nil {
			continue
		}
		scheduled := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, loc)
		if scheduled.After(now) {
			continue
		}
		past = append(past, slotTime{label: fmt.Sprintf("%02d:%02d", hour, minute), at: scheduled})
	}
	sort.Slice(past, func(i, j int) bool { return past[i].at.Before(past[j].at) })
	labels := make([]string, 0, len(past))
	for _, p := range past {
		labels = append(labels, p.label)
	}
	return labels
}

// mostRecentPastSlotAt 是 mostRecentPastSlot 的可测试版本，接受 now 作为参数
func mostRecentPastSlotAt(schedule []string, now time.Time) (string, bool) {
	past := pastSlotsAt(schedule, now)
	if len(past) == 0 {
		return "", false
	}
	return past[len(past)-1], true
}

// calculateNextScheduledTime 计算下一个定时执行时间及其对应的时间槽（HH:MM）
func (e *NewsEngine) calculateNextScheduledTime(schedule []string) (time.Time, string) {
	return calculateNextScheduledTimeAt(schedule, time.Now())
}

// calculateNextScheduledTimeAt 是 calculateNextScheduledTime 的可测试版本，接受 now 作为参数
func calculateNextScheduledTimeAt(schedule []string, now time.Time) (time.Time, string) {
	loc := now.Location()

	type slotEntry struct {
		t    time.Time
		slot string
	}

	var todaySlots []slotEntry
	for _, t := range schedule {
		var hour, minute int
		if _, err := fmt.Sscanf(t, "%d:%d", &hour, &minute); err != nil {
			continue
		}
		scheduled := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, loc)
		todaySlots = append(todaySlots, slotEntry{t: scheduled, slot: fmt.Sprintf("%02d:%02d", hour, minute)})
	}

	sort.Slice(todaySlots, func(i, j int) bool {
		return todaySlots[i].t.Before(todaySlots[j].t)
	})

	// 找到今天下一个时间点
	for _, s := range todaySlots {
		if s.t.After(now) {
			return s.t, s.slot
		}
	}

	// 没有找到，返回明天第一个时间点
	if len(todaySlots) > 0 {
		return todaySlots[0].t.Add(24 * time.Hour), todaySlots[0].slot
	}

	return now.Add(24 * time.Hour), ""
}

// runRetryProcessor 运行补推处理器
func (e *NewsEngine) runRetryProcessor() {
	defer e.wg.Done()

	ticker := time.NewTicker(30 * time.Second) // 每30秒检查一次
	defer ticker.Stop()

	for {
		select {
		case <-e.ctx.Done():
			return
		case <-ticker.C:
			e.processRetryQueue()
		}
	}
}

// processRetryQueue 处理补推队列
func (e *NewsEngine) processRetryQueue() {
	if e.retryQueue == nil || e.filters == nil {
		return
	}

	// 找到频控过滤器
	var ratelimitFilter *filter.RatelimitFilter
	for _, f := range e.filters.GetFilters() {
		if rf, ok := f.(*filter.RatelimitFilter); ok {
			ratelimitFilter = rf
			break
		}
	}

	if ratelimitFilter == nil {
		return
	}

	// 使用不入队的检查方法
	e.retryQueue.ProcessRetries(e.ctx, func(source, sink string, msg *model.Message) bool {
		return ratelimitFilter.ShouldFilterWithoutQueue(source, sink, msg)
	})
}

