package core

import (
	"context"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/Ricaardo/nimbus-os/news/internal/config"
	"github.com/Ricaardo/nimbus-os/news/internal/digest"
	"github.com/Ricaardo/nimbus-os/news/internal/event"
	"github.com/Ricaardo/nimbus-os/news/internal/filter"
	"github.com/Ricaardo/nimbus-os/news/internal/model"
)

type typedRouteDecision struct {
	lane        digest.RouteLane
	band        *config.RouteBand
	eval        filter.EvalResult
	critical    bool
	criticalMax int
}

func cloneMessageMetadata(metadata map[string]interface{}) map[string]interface{} {
	if metadata == nil {
		return make(map[string]interface{})
	}
	cloned := make(map[string]interface{}, len(metadata))
	for key, value := range metadata {
		cloned[key] = value
	}
	return cloned
}

func (e *NewsEngine) routeTypedMessages(ctx context.Context, sourceName string, info newsSourceInfo, messages []*model.Message) bool {
	routedStore, ok := e.digestStore.(digest.RoutedStore)
	if !ok {
		slog.Error("typed routing unavailable", "source", sourceName)
		return false
	}
	for _, msg := range messages {
		msg.SetMetadata("typed_routing", "1")
		observation := e.observeEventMessage(ctx, sourceName, msg)
		decision := e.decideTypedRoute(ctx, sourceName, info.routing, msg)
		if observation != nil && e.events.Active() {
			override, deliver := eventLaneDecision(observation.Decision)
			if !deliver {
				// 事件模型判定 archive/silent：不进直推也不进版次。
				msg.SetMetadata("routing_lane", string(digest.RouteSilent))
				msg.SetMetadata("event_override", "suppressed")
				continue
			}
			decision = override
			msg.SetMetadata("event_override", "1")
		}
		setTypedEvalMetadata(msg, decision.eval)
		if decision.critical {
			msg.SetMetadata("typed_routing_critical", "1")
		}

		if decision.lane == digest.RouteDirect {
			if peeker, ok := routedStore.(digest.RouteQuotaPeeker); ok {
				if peek, err := peeker.PeekRoute(ctx, routeRequest(sourceName, msg, decision, digest.RouteDirect)); err == nil {
					if peek.Existing {
						msg.SetMetadata("routing_lane", string(peek.Lane))
						if peek.Lane != digest.RouteDirect || peek.Completed {
							continue
						}
					} else if !peek.Admitted {
						if digestBandEligible(info.routing.Digest, decision.eval) || bypassDigestFallback(info.routing) {
							decision.lane = digest.RouteDigest
							decision.band = info.routing.Digest
							decision.critical = false
							msg.SetMetadata("routing_lane", string(decision.lane))
							if !e.enqueueTypedDigest(ctx, routedStore, sourceName, decision, msg) {
								return false
							}
						} else {
							msg.SetMetadata("routing_lane", string(digest.RouteSilent))
						}
						continue
					}
				}
			}
			passed, prepared := e.prepareTypedDirect(ctx, sourceName, info, msg)
			if !prepared {
				continue
			}
			request := routeRequest(sourceName, msg, decision, digest.RouteDirect)
			request.Channels = append([]string(nil), passed...)
			request.Payload = msg
			admission, err := routedStore.AdmitDirect(ctx, request)
			if err != nil {
				slog.Error("direct route admission failed", "source", sourceName, "error", err)
				return false
			}
			if admission.Admitted && admission.Existing && admission.Lane != digest.RouteDirect {
				// 同一条消息当天已进 digest 车道：direct 准入只是命中了既有记录，
				// 再 ClaimDirect 必然拿不到（记录 Lane 不匹配），消息会静默丢掉。
				// 保持既有车道，交给 digest 批次投递。
				msg.SetMetadata("routing_lane", string(admission.Lane))
				continue
			}
			if !admission.Admitted {
				if digestBandEligible(info.routing.Digest, decision.eval) || bypassDigestFallback(info.routing) {
					decision.lane = digest.RouteDigest
					decision.band = info.routing.Digest
					// 降级进 digest 后不再享受 critical 绕过，否则会击穿聚合配额。
					decision.critical = false
					msg.SetMetadata("routing_lane", string(decision.lane))
					if !e.admitTypedDigest(ctx, routedStore, sourceName, decision, msg) {
						return false
					}
				} else {
					decision.lane = digest.RouteSilent
				}
				continue
			}
			msg.SetMetadata("routing_lane", string(digest.RouteDirect))
			claim, err := routedStore.ClaimDirect(ctx, sourceName, msg.ID, time.Minute)
			if err != nil {
				slog.Error("claim direct route failed", "source", sourceName, "error", err)
				return false
			}
			if claim != nil {
				e.runDirectClaim(ctx, routedStore, *claim)
			}
			continue
		}

		msg.SetMetadata("routing_lane", string(decision.lane))
		switch decision.lane {
		case digest.RouteDigest:
			if !e.enqueueTypedDigest(ctx, routedStore, sourceName, decision, msg) {
				return false
			}
		}
	}
	return true
}

// observeEventMessage 把消息送进事件引擎。shadow/active 都观察；只有 active
// 会让判定接管车道。metadata 保留判定依据，便于线上核对误判。
func (e *NewsEngine) observeEventMessage(ctx context.Context, sourceName string, msg *model.Message) *event.Observation {
	if e.events == nil || !e.events.Enabled() {
		return nil
	}
	observation, err := e.events.Observe(ctx, sourceName, msg)
	if err != nil {
		slog.Warn("event observe failed", "source", sourceName, "title", truncateTitle(msg.Title, 60), "error", err)
		return nil
	}
	if observation == nil {
		return nil
	}
	msg.SetMetadata("event_story_id", observation.Story.ID)
	msg.SetMetadata("event_lane", observation.Decision.Lane)
	msg.SetMetadata("event_score", observation.Decision.Score)
	msg.SetMetadata("event_class", observation.Decision.Class)
	msg.SetMetadata("event_duplicate", observation.Duplicate)
	if len(observation.Decision.MatchedRules) > 0 {
		msg.SetMetadata("event_rules", strings.Join(observation.Decision.MatchedRules, ","))
	}
	return observation
}

// eventLaneDecision 把事件车道映射成一次 typed routing 决策：
// instant → 直推（预算已由事件引擎扣减，这里不再按日限额拦），
// defer → 聚合版次；archive/silent 不投递。
func eventLaneDecision(decision *event.Decision) (typedRouteDecision, bool) {
	if decision == nil {
		return typedRouteDecision{}, false
	}
	switch decision.Lane {
	case event.LaneInstant:
		return typedRouteDecision{
			lane:     digest.RouteDirect,
			band:     &config.RouteBand{MaxPerDay: 0, Priority: 80},
			critical: decision.Reason == "critical",
		}, true
	case event.LaneDefer:
		return typedRouteDecision{
			lane: digest.RouteDigest,
			band: &config.RouteBand{MaxPerDay: 0, Priority: 40, BriefingTarget: "news_aggregate"},
		}, true
	default:
		return typedRouteDecision{}, false
	}
}

func (e *NewsEngine) decideTypedRoute(ctx context.Context, sourceName string, routing *config.SourceRoutingConfig, msg *model.Message) typedRouteDecision {
	if routing.Critical || matchesCriticalKeyword(routing.CriticalKeywords, msg) {
		return typedRouteDecision{lane: digest.RouteDirect, band: routing.Direct, critical: true, criticalMax: routing.CriticalMaxPerDay}
	}
	if routing.AIPolicy != config.AIPolicyRequired {
		return defaultTypedRoute(routing, filter.EvalResult{})
	}

	result := e.evaluateTyped(ctx, sourceName, msg)
	if result.Status == filter.EvalDisabled {
		// AI 门禁被显式关闭：按无 AI 的默认路由走，不按「AI 失败」静默丢弃。
		return defaultTypedRoute(routing, result)
	}
	if result.Status != filter.EvalSuccess {
		if routing.OnAIFailure == config.RouteDefaultDigest {
			return typedRouteDecision{lane: digest.RouteDigest, band: routing.Digest, eval: result}
		}
		return typedRouteDecision{lane: digest.RouteSilent, eval: result}
	}
	if result.Blocked {
		return typedRouteDecision{lane: digest.RouteSilent, eval: result}
	}
	if bandMatches(routing.Direct, result.Score) {
		return typedRouteDecision{lane: digest.RouteDirect, band: routing.Direct, eval: result}
	}
	if bandMatches(routing.Digest, result.Score) {
		return typedRouteDecision{lane: digest.RouteDigest, band: routing.Digest, eval: result}
	}
	return defaultTypedRoute(routing, result)
}

func (e *NewsEngine) evaluateTyped(ctx context.Context, sourceName string, msg *model.Message) filter.EvalResult {
	if e.filters != nil {
		for _, candidate := range e.filters.GetFilters() {
			if evaluator, ok := candidate.(*filter.AIFilter); ok {
				return evaluator.EvaluateTyped(ctx, sourceName, msg)
			}
		}
	}
	return filter.EvalResult{Status: filter.EvalUnavailable, Reason: "AI评估器不可用"}
}

func defaultTypedRoute(routing *config.SourceRoutingConfig, result filter.EvalResult) typedRouteDecision {
	if routing.Default == config.RouteDefaultDirect {
		return typedRouteDecision{lane: digest.RouteDirect, band: routing.Direct, eval: result}
	}
	if routing.Default == config.RouteDefaultDigest {
		return typedRouteDecision{lane: digest.RouteDigest, band: routing.Digest, eval: result}
	}
	return typedRouteDecision{lane: digest.RouteSilent, eval: result}
}

func (e *NewsEngine) prepareTypedDirect(ctx context.Context, sourceName string, info newsSourceInfo, msg *model.Message) ([]string, bool) {
	channels := e.withMirror(info.channels)
	passed := make([]string, 0, len(channels))
	for _, channel := range channels {
		if e.filters == nil || !e.filters.ShouldFilter(sourceName, channel, msg) {
			passed = append(passed, channel)
		}
	}
	if len(passed) == 0 {
		return nil, false
	}
	if e.enhancer != nil {
		e.enhancer.EnhanceBatch(ctx, []*model.Message{msg}, 1)
	}
	if msg.GetStringMetadata("drop") == "1" || e.router == nil {
		return nil, false
	}
	return passed, true
}

func (e *NewsEngine) deliverDirectClaim(ctx context.Context, routedStore digest.RoutedStore, claim digest.DirectClaim) bool {
	if e.router == nil || claim.Message == nil {
		_ = routedStore.ReleaseDirect(ctx, claim.Source, claim.MessageID, claim.Token)
		return false
	}
	ok := true
	for _, channel := range claim.Channels {
		if manager := e.router.GetChannelManager(); manager == nil || !manager.Has(channel) {
			slog.Error("typed direct channel unavailable", "source", claim.Source, "channel", channel)
			checkpointCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = routedStore.FailDirectChannel(checkpointCtx, claim.Source, claim.MessageID, claim.Token, channel, "channel unavailable", true)
			cancel()
			ok = false
			continue
		}
		// 每个渠道独立计时：WeChat 带图消息要先下载图片，慢网络下会占满共享
		// 超时，导致排在后面的 Discord 等渠道被 context deadline 误杀。
		// 30s 覆盖“文本 + 首图下载”两次慢请求，保证消息能送达。
		dispatchCtx, cancelDispatch := context.WithTimeout(ctx, 30*time.Second)
		err := e.router.DispatchNews(dispatchCtx, claim.Message, []string{channel})
		cancelDispatch()
		if err != nil {
			slog.Error("typed direct dispatch error", "source", claim.Source, "channel", channel, "error", err)
			checkpointCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = routedStore.FailDirectChannel(checkpointCtx, claim.Source, claim.MessageID, claim.Token, channel, err.Error(), false)
			cancel()
			ok = false
			continue
		}
		// External send and the following Bolt checkpoint cannot be atomic. A
		// process crash in this window may resend the channel on recovery; direct
		// delivery therefore remains intentionally at-least-once.
		checkpointCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err = routedStore.CompleteDirectChannel(checkpointCtx, claim.Source, claim.MessageID, claim.Token, channel)
		cancel()
		if err != nil {
			slog.Error("complete direct channel failed", "source", claim.Source, "channel", channel, "error", err)
			ok = false
		}
	}
	releaseCtx, cancelRelease := context.WithTimeout(context.Background(), 2*time.Second)
	err := routedStore.ReleaseDirect(releaseCtx, claim.Source, claim.MessageID, claim.Token)
	cancelRelease()
	if err != nil {
		slog.Error("release direct claim failed", "source", claim.Source, "error", err)
		return false
	}
	return ok
}

func (e *NewsEngine) enqueueTypedDigest(ctx context.Context, routedStore digest.RoutedStore, sourceName string, decision typedRouteDecision, msg *model.Message) bool {
	if e.filters != nil && e.filters.ShouldFilter(sourceName, filter.DigestSinkName, msg) {
		return true
	}
	if peeker, ok := routedStore.(digest.RouteQuotaPeeker); ok {
		if peek, err := peeker.PeekRoute(ctx, routeRequest(sourceName, msg, decision, digest.RouteDigest)); err == nil {
			if peek.Existing {
				msg.SetMetadata("routing_lane", string(peek.Lane))
				return true
			}
			if !peek.Admitted {
				msg.SetMetadata("routing_lane", string(digest.RouteSilent))
				slog.Info("digest quota exhausted (skipped llm)", "source", sourceName, "lane", string(digest.RouteDigest),
					"title", truncateTitle(msg.Title, 60), "used", peek.Used, "limit", peek.Limit)
				return true
			}
		}
	}
	if e.enhancer != nil {
		e.enhancer.EnhanceBatch(ctx, []*model.Message{msg}, 1)
	}
	if msg.GetStringMetadata("drop") == "1" {
		return true
	}
	return e.admitTypedDigest(ctx, routedStore, sourceName, decision, msg)
}

func (e *NewsEngine) admitTypedDigest(ctx context.Context, routedStore digest.RoutedStore, sourceName string, decision typedRouteDecision, msg *model.Message) bool {
	admission, err := routedStore.EnqueueRoutedDigest(ctx, routeRequest(sourceName, msg, decision, digest.RouteDigest), msg)
	if err != nil {
		slog.Error("digest route admission failed", "source", sourceName, "error", err)
		return false
	}
	if admission.Admitted && admission.Existing && admission.Lane != digest.RouteDigest {
		// 既有 direct 记录：按记录的真实车道处理，不能假装已进 digest。
		msg.SetMetadata("routing_lane", string(admission.Lane))
		return true
	}
	if !admission.Admitted {
		msg.SetMetadata("routing_lane", string(digest.RouteSilent))
		// 可观测性:高分新闻被每日配额拦截时留痕,便于发现配额过早耗尽。
		slog.Info("digest quota exhausted", "source", sourceName, "lane", string(digest.RouteDigest),
			"title", truncateTitle(msg.Title, 60), "used", admission.Used, "limit", admission.Limit,
			"completed", admission.Completed)
	}
	return true
}

func truncateTitle(title string, maxRunes int) string {
	runes := []rune(title)
	if len(runes) <= maxRunes {
		return title
	}
	return string(runes[:maxRunes]) + "…"
}

func routeRequest(sourceName string, msg *model.Message, decision typedRouteDecision, lane digest.RouteLane) digest.RouteRequest {
	request := digest.RouteRequest{Source: sourceName, MessageID: msg.ID, Lane: lane, Critical: decision.critical,
		CriticalMaxPerDay: decision.criticalMax}
	if decision.band != nil {
		request.MaxPerDay = decision.band.MaxPerDay
		request.Priority = routedPriority(decision.band.Priority, decision.eval)
		request.Briefing = digest.Briefing(decision.band.BriefingTarget)
	}
	return request
}

func setTypedEvalMetadata(msg *model.Message, result filter.EvalResult) {
	if result.Status == "" {
		return
	}
	msg.SetMetadata("ai_eval_status", string(result.Status))
	msg.SetMetadata("ai_reason", result.Reason)
	if result.Status == filter.EvalSuccess {
		msg.SetMetadata("ai_score", result.Score)
		msg.SetMetadata("ai_category", result.Category)
	}
}

func matchesCriticalKeyword(keywords []string, msg *model.Message) bool {
	text := normalizedRouteText(msg.Title + " " + msg.Content)
	for _, keyword := range keywords {
		if normalized := normalizedRouteText(keyword); normalized != "" && routePhraseMatches(text, normalized) {
			return true
		}
	}
	return false
}

func routePhraseMatches(text, phrase string) bool {
	if !isASCIIWordPhrase(phrase) {
		return strings.Contains(text, phrase)
	}
	for offset := 0; offset <= len(text)-len(phrase); {
		index := strings.Index(text[offset:], phrase)
		if index < 0 {
			return false
		}
		index += offset
		leftOK := index == 0 || !isASCIIWordByte(text[index-1])
		right := index + len(phrase)
		rightOK := right == len(text) || !isASCIIWordByte(text[right])
		if leftOK && rightOK {
			return true
		}
		offset = index + 1
	}
	return false
}

func isASCIIWordPhrase(value string) bool {
	hasWord := false
	for i := 0; i < len(value); i++ {
		if isASCIIWordByte(value[i]) {
			hasWord = true
			continue
		}
		if value[i] != ' ' {
			return false
		}
	}
	return hasWord
}

func isASCIIWordByte(value byte) bool {
	return value >= 'a' && value <= 'z' || value >= '0' && value <= '9' || value == '_'
}

func normalizedRouteText(value string) string {
	return strings.ToLower(strings.Join(strings.Fields(value), " "))
}

func bandMatches(band *config.RouteBand, score float64) bool {
	return band != nil && band.MinScore != nil && score >= *band.MinScore
}

func digestBandEligible(band *config.RouteBand, result filter.EvalResult) bool {
	return result.Status == filter.EvalSuccess && bandMatches(band, result.Score)
}

// bypassDigestFallback 处理无 AI 评分时的直推配额溢出。ai_policy: bypass 没有
// 分数可用于比较 digest 的 min_score，因此直推配额用尽后统一回落到 digest 带；
// 是否真正入队由 digest 自己的每日配额决定，避免消息被静默丢弃。
func bypassDigestFallback(routing *config.SourceRoutingConfig) bool {
	return routing != nil && routing.AIPolicy == config.AIPolicyBypass && routing.Digest != nil
}

func routedPriority(base int, result filter.EvalResult) int {
	if result.Status == filter.EvalSuccess {
		base += int(math.Round(result.Score)) - 5
	}
	return max(-100, min(100, base))
}
