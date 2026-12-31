package core

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/Ricaardo/nimbus-os/news/internal/filter"
	"github.com/Ricaardo/nimbus-os/news/internal/metrics"
	"github.com/Ricaardo/nimbus-os/news/internal/model"
	"github.com/Ricaardo/nimbus-os/news/internal/source"
)

// fetchAndDispatch 抓取并分发消息。返回值表示本次是否完成了一次有效抓取
// （Fetch 未报错即视为完成，即便返回0条消息；不健康跳过或 Fetch 出错均为 false）。
func (e *NewsEngine) fetchAndDispatch(src source.Source, info newsSourceInfo) bool {
	return e.fetchAndDispatchGeneration(src, info, 0)
}

func (e *NewsEngine) fetchAndDispatchGeneration(src source.Source, info newsSourceInfo, generation uint64) bool {
	// 检查是否应该跳过（不健康源的探活间隔）
	if e.healthMonitor != nil && e.healthMonitor.ShouldSkip(src.Name()) {
		slog.Warn("skipping unhealthy source", "name", src.Name())
		return false
	}

	slog.Debug("fetching from source", "name", src.Name(), "time", time.Now().Format("15:04:05"))

	// 记录开始时间
	startTime := time.Now()

	// 抓取消息
	fetchCtx := info.ctx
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

	// 计算延迟
	latency := time.Since(startTime)
	if generation != 0 && !e.isCurrentSource(info.name, src, generation) {
		slog.Debug("discarding stale source fetch", "source", info.name)
		return false
	}
	if e.beforeSourceEffects != nil {
		e.beforeSourceEffects()
	}
	releaseEffects, current := e.beginSourceEffects(info.name, src, generation)
	if !current {
		slog.Debug("discarding stale source effects", "source", info.name)
		return false
	}
	defer releaseEffects()
	effectCtx := info.ctx
	if effectCtx == nil {
		effectCtx = e.ctx
	}
	if effectCtx == nil {
		effectCtx = context.Background()
	}

	if err != nil {
		slog.Error("fetch error", "source", src.Name(), "error", err)
		// 记录失败
		if e.healthMonitor != nil {
			e.healthMonitor.RecordFailure(src.Name(), err)
		}
		// 记录指标
		metrics.SourceFetchTotal.WithLabelValues(src.Name(), "error").Inc()
		metrics.SourceFetchDuration.WithLabelValues(src.Name()).Observe(latency.Seconds())
		return false
	}

	digestBriefing := hasDigestLease(messages)
	// A leased briefing is only a successful source run after its rendered
	// payload has been durably prepared for delivery.
	if !digestBriefing {
		if e.healthMonitor != nil {
			if len(messages) > 0 {
				e.healthMonitor.RecordSuccess(src.Name(), latency, len(messages))
			} else {
				e.healthMonitor.RecordEmpty(src.Name())
			}
		}
		metrics.SourceFetchTotal.WithLabelValues(src.Name(), "success").Inc()
	}
	metrics.SourceFetchDuration.WithLabelValues(src.Name()).Observe(latency.Seconds())
	metrics.SourceMessagesTotal.WithLabelValues(src.Name()).Add(float64(len(messages)))

	if len(messages) == 0 {
		slog.Debug("no messages from source", "name", src.Name())
		return true
	}

	slog.Info("fetched messages", "count", len(messages), "source", src.Name(), "latency", latency)

	// 转换为新的消息格式
	var allMessages []*model.Message
	for _, oldMsg := range messages {
		msg := &model.Message{
			ID:           oldMsg.ID,
			Type:         model.TypeNews,
			Title:        oldMsg.Title,
			Content:      oldMsg.Content,
			ShortContent: oldMsg.ShortContent,
			Source:       oldMsg.Source,
			SourceType:   oldMsg.SourceType,
			Link:         oldMsg.Link,
			ImageURL:     oldMsg.ImageURL,
			ImageURLs:    oldMsg.ImageURLs,
			VideoURL:     oldMsg.VideoURL,
			Tags:         oldMsg.Tags,
			CreateTime:   oldMsg.CreateTime,
			FetchTime:    oldMsg.FetchTime,
			Metadata:     oldMsg.Metadata,
		}
		allMessages = append(allMessages, msg)
	}

	// 先存储所有原始消息（供调试和 Agent 查询）
	if e.newsStore != nil {
		for _, msg := range allMessages {
			news := model.NewsFromMessage(msg)
			if err := e.newsStore.Save(effectCtx, news); err != nil {
				stats := e.newsStore.WriteStats()
				slog.Warn("news persistence failed",
					"source", src.Name(),
					"news_id", news.ID,
					"write_failures", stats.WriteFailures,
					"last_write_failed", stats.LastWriteFailed,
					"error", err,
				)
				continue
			}
			metrics.NewsStoreSize.Set(float64(e.newsStore.Count()))
		}
	}

	if info.deliveryMode == "silent" {
		return true
	}

	// A briefing containing a leased digest has already passed filtering and
	// enhancement when its items were enqueued. Check across all chunks because
	// multi-chunk session briefings attach the lease to the chunk holding aggregate.
	if hasDigestLease(allMessages) {
		if e.router == nil {
			err := fmt.Errorf("digest delivery router unavailable")
			slog.Error("digest delivery preparation failed", "error", err)
			if e.healthMonitor != nil {
				e.healthMonitor.RecordFailure(src.Name(), err)
			}
			metrics.SourceFetchTotal.WithLabelValues(src.Name(), "error").Inc()
			return false
		}
		// 镜像渠道同样作用于定时简报（digest 版次）：否则 mirror_channels 只覆盖直推，
		// 简报类消息永远少了这份全量副本。
		digestChannels := e.withMirror(info.channels)
		for _, msg := range allMessages {
			if err := e.router.DispatchNews(effectCtx, msg, digestChannels); err != nil {
				slog.Error("digest delivery preparation failed", "error", err)
				if e.healthMonitor != nil {
					e.healthMonitor.RecordFailure(src.Name(), err)
				}
				metrics.SourceFetchTotal.WithLabelValues(src.Name(), "error").Inc()
				return false
			}
		}
		if e.healthMonitor != nil {
			e.healthMonitor.RecordSuccess(src.Name(), latency, len(messages))
		}
		metrics.SourceFetchTotal.WithLabelValues(src.Name(), "success").Inc()
		return true
	}

	if info.routing != nil {
		// NewsStore is the pre-evaluation raw archive. Detach the runtime map so
		// routing metadata does not mutate the in-memory archive entry by alias.
		for _, msg := range allMessages {
			msg.Metadata = cloneMessageMetadata(msg.Metadata)
		}
		return e.routeTypedMessages(effectCtx, src.Name(), info, allMessages)
	}

	if info.deliveryMode == "digest" {
		var accepted []*model.Message
		for i, msg := range allMessages {
			shouldFilter := e.filters != nil && e.filters.ShouldFilter(src.Name(), filter.DigestSinkName, messages[i])
			if !shouldFilter {
				accepted = append(accepted, msg)
			}
		}
		if e.enhancer != nil {
			e.enhancer.EnhanceBatch(effectCtx, accepted, 5)
		}
		for _, msg := range accepted {
			if msg.GetStringMetadata("drop") == "1" {
				continue
			}
			if e.digestStore == nil {
				slog.Error("digest enqueue failed", "source", src.Name(), "error", "digest store unavailable")
				return false
			}
			if err := e.digestStore.Enqueue(effectCtx, src.Name(), info.briefingTarget, msg); err != nil {
				slog.Error("digest enqueue failed", "source", src.Name(), "error", err)
				return false
			}
		}
		return true
	}

	// 应用过滤器
	var filtered []*model.Message
	for i, msg := range allMessages {
		oldMsg := messages[i]
		channelsForMsg := e.withMirror(info.channels)
		passedChannels := make([]string, 0, len(channelsForMsg))
		for _, chName := range channelsForMsg {
			shouldFilter := e.filters != nil && e.filters.ShouldFilter(src.Name(), chName, oldMsg)
			slog.Debug("filter check", "source", src.Name(), "channel", chName, "should_filter", shouldFilter, "title", truncateRunesCore(msg.Title, 30))
			if !shouldFilter {
				passedChannels = append(passedChannels, chName)
			}
		}

		if len(passedChannels) > 0 {
			msg.SetMetadata("target_channels", passedChannels)
			filtered = append(filtered, msg)
		}
	}

	slog.Info("after filtering", "count", len(filtered))

	// AI 增强（并发处理 + 缓存）
	if e.enhancer != nil {
		e.enhancer.EnhanceBatch(effectCtx, filtered, 5) // 并发数 5
	}

	// 分发到渠道（只发送到通过过滤的渠道）
	if e.router != nil {
		for _, msg := range filtered {
			// 跳过被 AI 增强器标记为非财经噪音的消息（全渠道丢弃）
			if msg.GetStringMetadata("drop") == "1" {
				continue
			}
			// 使用过滤后的目标渠道列表
			targetChannels := info.channels
			if channels, ok := msg.GetMetadata("target_channels"); ok {
				if ch, ok := channels.([]string); ok {
					targetChannels = ch
				}
			}
			if failed, err := e.router.DispatchNewsDetailed(effectCtx, msg, targetChannels); err != nil {
				slog.Error("dispatch error", "source", src.Name(), "failed_channels", failed, "error", err)
				// 直推失败不能只打日志：只把失败的渠道放进补推队列，避免整条消息静默丢失。
				if e.retryQueue != nil {
					for _, chName := range failed {
						e.retryQueue.Enqueue(msg, src.Name(), chName, err.Error())
					}
				}
			}

			// 异步 AI 评估（不阻塞推送）
			if e.asyncEval != nil {
				e.asyncEval.Submit(msg)
			}

			select {
			case <-effectCtx.Done():
				return true
			case <-time.After(150 * time.Millisecond):
			}
		}
	}

	return true
}

func hasDigestLease(messages []*model.Message) bool {
	for _, msg := range messages {
		if msg != nil && msg.GetStringMetadata("digest_lease_id") != "" {
			return true
		}
	}
	return false
}

func truncateRunesCore(s string, max int) string {
	r := []rune(s)
	if max <= 0 || len(r) <= max {
		return s
	}
	return string(r[:max])
}

