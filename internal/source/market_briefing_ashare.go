package source

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Ricaardo/nimbus-os/news/internal/model"
)

var us2cnSector = map[string][]string{
	"SOXX":  {"半导体", "芯片"},
	"NVDA":  {"AI", "人工智能", "半导体"},
	"AMD":   {"AI", "半导体"},
	"TSLA":  {"新能源车", "锂电池"},
	"LCID":  {"新能源车"},
	"TAN":   {"光伏"},
	"XBI":   {"创新药", "生物医药", "医药"},
	"IBB":   {"创新药", "医药"},
	"KWEB":  {"互联网", "平台经济"},
	"BABA":  {"互联网", "电商"},
	"GDX":   {"贵金属", "黄金"},
	"GC=F":  {"贵金属", "黄金"},
	"XLE":   {"能源", "石油"},
	"XLF":   {"金融", "银行"},
	"XLY":   {"消费"},
	"XLI":   {"工业"},
	"MSFT":  {"云计算", "AI"},
	"GOOGL": {"云计算", "AI"},
}

type overseasSignal struct {
	Ticker    string
	ChangePct float64
	Sectors   []string
}

// ── pre_market: 盘前全景 (08:45) ──
// 海外隔夜行情 + 今日日历 + AI 叙事

// preMarketSession returns the trading session phase based on Asia/Shanghai time.
func preMarketSession(t time.Time) string {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		shanghai = time.FixedZone("Asia/Shanghai", 8*60*60)
	}
	local := t.In(shanghai)
	minutes := local.Hour()*60 + local.Minute()
	switch {
	case minutes < 9*60+15:
		return "pre_market"
	case minutes < 9*60+30:
		return "auction" // 09:15–09:30 集合竞价
	case minutes < 10*60:
		return "open" // 09:30–10:00 开盘
	case minutes < 11*60+30:
		return "morning_session" // 10:00–11:30 盘中
	case minutes < 13*60:
		return "midday" // 11:30–13:00 午盘
	case minutes < 14*60:
		return "afternoon_open" // 13:00–14:00 午后开盘
	case minutes < 15*60:
		return "late_session" // 14:00–15:00 尾盘
	case minutes < 15*60+30:
		return "afternoon_close" // 15:00–15:30 收盘（含收盘集合竞价）
	default:
		return "after_hours" // 15:30 之后盘后固定价交易
	}
}

type preMarketSessionMeta struct {
	session      string
	emoji        string
	titleLabel   string
	sectionLabel string
	aiLabel      string
	aiRole       string
	aiMaxWords   string
	triggers     bool
}

func preMarketMeta(session string) preMarketSessionMeta {
	switch session {
	case "auction":
		return preMarketSessionMeta{
			session: "auction", emoji: "⏰", titleLabel: "集合竞价",
			sectionLabel: "隔夜行情", aiLabel: "AI 竞价研判",
			aiRole: "A 股竞价分析师", aiMaxWords: "200",
			triggers: false,
		}
	case "open":
		return preMarketSessionMeta{
			session: "open", emoji: "🔔", titleLabel: "开盘",
			sectionLabel: "实时行情", aiLabel: "AI 开盘研判",
			aiRole: "A 股开盘分析师", aiMaxWords: "200",
			triggers: false,
		}
	case "morning_session":
		return preMarketSessionMeta{
			session: "morning_session", emoji: "📈", titleLabel: "盘中",
			sectionLabel: "实时行情", aiLabel: "AI 盘中点评",
			aiRole: "A 股盘中分析师", aiMaxWords: "200",
			triggers: false,
		}
	case "midday":
		return preMarketSessionMeta{
			session: "midday", emoji: "🌆", titleLabel: "午盘",
			sectionLabel: "实时行情", aiLabel: "AI 午盘点评",
			aiRole: "A 股午间分析师", aiMaxWords: "200",
			triggers: false,
		}
	case "afternoon_open":
		return preMarketSessionMeta{
			session: "afternoon_open", emoji: "🏙", titleLabel: "午后开盘",
			sectionLabel: "实时行情", aiLabel: "AI 午后研判",
			aiRole: "A 股午后分析师", aiMaxWords: "200",
			triggers: false,
		}
	case "late_session":
		return preMarketSessionMeta{
			session: "late_session", emoji: "🌇", titleLabel: "尾盘",
			sectionLabel: "实时行情", aiLabel: "AI 尾盘研判",
			aiRole: "A 股尾盘分析师", aiMaxWords: "200",
			triggers: false,
		}
	case "after_hours":
		return preMarketSessionMeta{
			session: "after_hours", emoji: "🌃", titleLabel: "盘后",
			sectionLabel: "实时行情", aiLabel: "AI 盘后点评",
			aiRole: "A 股盘后分析师", aiMaxWords: "200",
			triggers: false,
		}
	case "afternoon_close":
		return preMarketSessionMeta{
			session: "afternoon_close", emoji: "🌇", titleLabel: "收盘行情",
			sectionLabel: "实时行情", aiLabel: "AI 收盘点评",
			aiRole: "A 股收盘分析师", aiMaxWords: "200",
			triggers: false,
		}
	default: // pre_market
		return preMarketSessionMeta{
			session: "pre_market", emoji: "🌅", titleLabel: "盘前全景",
			sectionLabel: "隔夜行情", aiLabel: "AI 盘前研判",
			aiRole: "A 股盘前分析师", aiMaxWords: "200",
			triggers: true,
		}
	}
}

func (s *MarketBriefingSource) fetchPreMarket(parent context.Context) ([]*model.Message, error) {
	if !IsAShareBroadlyActive(time.Now()) {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(parent, 4*time.Minute)
	defer cancel()

	now := time.Now()
	session := preMarketSession(now)
	meta := preMarketMeta(session)

	// 1. 行情 quotes（海外 + 商品 + A股大盘）
	overseasSymbols := []string{"SPY", "QQQ", "^VIX", "^HSI", "^HSTECH", "CL=F", "GC=F", "SI=F", "BTC-USD", "000001.SS", "399001.SZ", "399006.SZ"}
	overseasData := s.fetchQuotesBlock(ctx, overseasSymbols)

	// 2. 隔夜异动触发（仅盘前时段）
	var triggerSignals []overseasSignal
	if meta.triggers {
		triggerSignals = s.overseasTriggerCheck(ctx)
	}

	goldSilverLine := s.fetchGoldSilverRatio(ctx)
	forexLines := s.fetchForexLines(ctx)

	// 4. AI 叙事
	narrative := s.preMarketNarrative(ctx, session, overseasData)
	if len(overseasData) == 0 && len(triggerSignals) == 0 && strings.TrimSpace(narrative) == "" {
		return nil, nil
	}

	// 5. 渲染
	content := s.renderPreMarket(meta, overseasData, triggerSignals, goldSilverLine, forexLines, narrative)
	// ID 含运行时刻 HHMM:冷启动 catch-up 补跑旧槽时 session 由 time.Now() 判定会漂移,
	// 若只用 session+日期,补跑消息会与后续真实槽位 ID 撞车被 Stage1 去重误杀;
	// 带 HHMM 后补跑与真实槽各得唯一 ID(补跑消息标签可能偏差,但真实推送不被吞)。
	id := fmt.Sprintf("pre_market_%s_%s_%s", session, now.Format("20060102"), now.Format("1504"))
	tags := []string{"A股", meta.titleLabel}
	msg := &model.Message{
		Type:       model.TypeAnalysis,
		ID:         id,
		Title:      fmt.Sprintf("%s %s · %s", meta.emoji, meta.titleLabel, now.Format("01-02")),
		Content:    content,
		Source:     s.name,
		SourceType: "market-briefing",
		CreateTime: now,
		FetchTime:  now,
		Tags:       tags,
	}
	msg.SetMetadata("display_source", meta.titleLabel)
	return []*model.Message{msg}, nil
}

func (s *MarketBriefingSource) renderPreMarket(
	meta preMarketSessionMeta,
	overseas []string,
	triggerSignals []overseasSignal,
	goldSilverLine string,
	forexLines []string,
	narrative string,
) string {
	var b strings.Builder

	// 行情块（隔夜/实时）
	b.WriteString(fmt.Sprintf("── %s ──\n", meta.sectionLabel))
	if len(overseas) > 0 {
		for _, line := range overseas {
			b.WriteString(line + "\n")
		}
	} else {
		b.WriteString("暂无数据\n")
	}
	b.WriteString("\n")

	// 隔夜异动触发（仅盘前有数据,自然过滤）
	if len(triggerSignals) > 0 {
		b.WriteString("── 隔夜异动触发 ──\n")
		for _, sig := range triggerSignals {
			icon := "🟢"
			if sig.ChangePct < 0 {
				icon = "🔴"
			}
			b.WriteString(fmt.Sprintf("%s %s %+.2f%% → %s\n",
				icon, sig.Ticker, sig.ChangePct, strings.Join(sig.Sectors, ", ")))
		}
		b.WriteString("\n")
	}

	// 金银比 + 汇率

	if goldSilverLine != "" {
		b.WriteString(goldSilverLine + "\n")
	}
	if len(forexLines) > 0 {
		for _, l := range forexLines {
			b.WriteString(l + "\n")
		}
	}
	b.WriteString("\n")

	if narrative != "" {
		b.WriteString(FormatLLMSection("🤖 "+meta.aiLabel, narrative))
	}
	return b.String()
}

func (s *MarketBriefingSource) preMarketNarrative(
	ctx context.Context,
	session string,
	overseas []string,
) string {
	if s.llmProvider == nil {
		return ""
	}

	meta := preMarketMeta(session)

	var lines []string
	if session == "pre_market" {
		lines = append(lines, "【隔夜海外行情】")
	} else {
		lines = append(lines, "【实时行情】")
	}
	lines = append(lines, overseas...)

	var prompt string
	if session == "pre_market" {
		prompt = fmt.Sprintf(`你是资深 A 股盘前分析师，请基于以下数据做 %s 字以内盘前研判:

%s

要求:
1) 隔夜海外对 A 股的影响判断 (利好/中性/压力)
2) 今日关键日历事件对大盘的影响
3) 今日重点关注方向和风险提示
4) 直接输出，不要前置寒暄。`, meta.aiMaxWords, strings.Join(lines, "\n"))
	} else {
		prompt = fmt.Sprintf(`你是资深%s，请基于以下实时行情数据做%s字以内%s:

%s

要求:
1) 当前行情概览与主要走向
2) 板块与风格特征
3) 下午/次日关键观察和风险提示
4) 直接输出，不要前置寒暄。`, meta.aiRole, meta.aiMaxWords, meta.aiLabel, strings.Join(lines, "\n"))
	}

	return LLMSummarizeWithSource(ctx, s.llmProvider, s.name, prompt, "thinking", 40*time.Second)
}

// ── closing: 收盘总览 (16:10) ──
// 市场总览 + 板块轮动 + 资金面 + 龙虎榜 + 情绪 + AI 复盘

func (s *MarketBriefingSource) fetchClosing(parent context.Context) ([]*model.Message, error) {
	if !IsAShareBroadlyActive(time.Now()) {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
	defer cancel()

	var specs []ScriptSpec
	if s.sectionEnabled("sentiment") {
		specs = append(specs, ScriptSpec{Key: "sentiment", Cmd: s.pythonCmd,
			Args:    []string{s.scriptsDir + "/market_sentiment.py", "--json-only"},
			Timeout: 3 * time.Minute, Optional: true})
	}
	if s.sectionEnabled("hot_sector") {
		specs = append(specs, ScriptSpec{Key: "hot_sector", Cmd: s.pythonCmd,
			Args:    []string{s.scriptsDir + "/hot_sector_push.py", "--json-only", "--top", "5"},
			Timeout: 3 * time.Minute, Optional: true})
	}
	if s.sectionEnabled("capital_flow") {
		specs = append(specs, ScriptSpec{Key: "capital_flow", Cmd: s.pythonCmd,
			Args:    []string{s.scriptsDir + "/capital_flow.py", "--json-only"},
			Timeout: 2 * time.Minute, Optional: true})
	}
	if s.sectionEnabled("lhb") {
		specs = append(specs, ScriptSpec{Key: "lhb", Cmd: s.pythonCmd,
			Args:    []string{s.scriptsDir + "/lhb.py", "--json-only"},
			Timeout: 2 * time.Minute, Optional: true})
	}
	results := RunScripts(ctx, SetSpecsSourceName(specs, s.name))

	var sentiment marketSentimentReport
	var hotSector hotSectorEveningReport
	var capFlow capitalFlowEveningReport
	var lhb lhbEveningReport

	_ = GetJSON(results, "sentiment", &sentiment)
	_ = GetJSON(results, "hot_sector", &hotSector)
	_ = GetJSON(results, "capital_flow", &capFlow)
	_ = GetJSON(results, "lhb", &lhb)

	// A/H 恐慌温度：官方波指缺位，用 20 日已实现波动率自算
	panicLines := s.renderPanic(ctx)

	// AI 收盘叙事
	narrative := s.closingNarrative(ctx, &sentiment, &hotSector, &lhb, &capFlow)
	if len(sentiment.Indices) == 0 && sentiment.Breadth.UpCount == 0 &&
		sentiment.Breadth.DownCount == 0 && sentiment.Volume.Total == 0 &&
		sentiment.Sentiment.Level == "" && len(hotSector.Sectors) == 0 &&
		len(lhb.Stocks) == 0 && capFlow.Margin == nil && len(capFlow.MainCapitalInflow) == 0 &&
		len(panicLines) == 0 && strings.TrimSpace(narrative) == "" {
		return nil, nil
	}

	// 可选段脚本失败不能静默：明确标出哪一段缺数据，避免误读为"今天没行情"。
	var failedSections []string
	for _, key := range []string{"sentiment", "hot_sector", "capital_flow", "lhb"} {
		if r, ok := results[key]; ok && r.Err != nil {
			failedSections = append(failedSections, key)
			slog.Warn("closing section failed", "source", s.name, "section", key,
				"latency", r.Latency.Round(time.Millisecond), "error", r.Err)
		}
	}
	content := s.renderClosing(&sentiment, &hotSector, &lhb, &capFlow, panicLines, narrative, failedSections)
	now := time.Now()
	id := fmt.Sprintf("closing_briefing_%s", now.Format("20060102"))
	msg := &model.Message{
		Type:       model.TypeAnalysis,
		ID:         id,
		Title:      fmt.Sprintf("📊 收盘总览 · %s", now.Format("01-02")),
		Content:    content,
		Source:     s.name,
		SourceType: "market-briefing",
		CreateTime: now,
		FetchTime:  now,
		Tags:       []string{"A股", "收盘", "总览", "复盘"},
	}
	msg.SetMetadata("display_source", "收盘总览")
	return []*model.Message{msg}, nil
}

func (s *MarketBriefingSource) renderClosing(
	sen *marketSentimentReport,
	hs *hotSectorEveningReport,
	lhb *lhbEveningReport,
	cf *capitalFlowEveningReport,
	panicLines []string,
	narrative string,
	failedSections []string,
) string {
	var b strings.Builder

	// 市场总览（脚本失败时整段省略，不留空标题）
	hasOverview := len(sen.Indices) > 0 || sen.Breadth.UpCount > 0 || sen.Breadth.DownCount > 0 ||
		sen.Volume.Total > 0 || sen.Sentiment.Level != ""
	if hasOverview {
		b.WriteString("── 市场总览 ──\n")
	}
	if len(sen.Indices) > 0 {
		parts := make([]string, 0, len(sen.Indices))
		for _, ix := range sen.Indices {
			parts = append(parts, fmt.Sprintf("%s %+.2f%%", ix.Name, ix.ChangePct))
		}
		b.WriteString("指数: " + strings.Join(parts, " / ") + "\n")
	}
	if sen.Breadth.UpCount > 0 || sen.Breadth.DownCount > 0 {
		b.WriteString(fmt.Sprintf("涨跌比: %d / %d | 涨停 %d / 跌停 %d | 炸板率 %.0f%%\n",
			sen.Breadth.UpCount, sen.Breadth.DownCount,
			sen.Limits.ZtCount, sen.Limits.DtCount, sen.Limits.ZbRate))
	}
	if sen.Volume.Total > 0 {
		b.WriteString(fmt.Sprintf("成交额: %.0f亿 (%+.1f%%)\n", sen.Volume.Total, sen.Volume.ChangePct))
	}
	if sen.Sentiment.Level != "" {
		b.WriteString(fmt.Sprintf("情绪: %s (%.1f)\n", sen.Sentiment.Level, sen.Sentiment.Score))
	}
	if hasOverview {
		b.WriteString("\n")
	}

	// 热门板块
	if len(hs.Sectors) > 0 {
		b.WriteString("── 板块轮动 ──\n")
		for i, sec := range hs.Sectors {
			if i >= 5 {
				break
			}
			b.WriteString(fmt.Sprintf("🔥 %s (+%.2f%%)\n", sec.Name, sec.ChangePct))
			for j, l := range sec.Leaders {
				if j >= 2 {
					break
				}
				b.WriteString(fmt.Sprintf("   · [%s] %s %+.2f%%\n", l.Code, l.Name, l.ChangePct))
			}
		}
		b.WriteString("\n")
	}

	// 资金面
	hasMargin := cf.Margin != nil && cf.Margin.MarginBalance > 0
	if hasMargin || len(cf.MainCapitalInflow) > 0 {
		b.WriteString("── 资金面 ──\n")
		if hasMargin {
			b.WriteString(fmt.Sprintf("两融余额: %.0f亿 (%+.2f%%)\n",
				cf.Margin.MarginBalance, cf.Margin.TotalChangePct))
		}
		if len(cf.MainCapitalInflow) > 0 {
			b.WriteString("主力净流入 Top5:\n")
			for i, c := range cf.MainCapitalInflow {
				if i >= 5 {
					break
				}
				b.WriteString(fmt.Sprintf("   · [%s] %s +%.1f亿\n", c.Code, c.Name, c.NetInflow))
			}
		}
		b.WriteString("\n")
	}

	// 龙虎榜
	if len(lhb.Stocks) > 0 {
		b.WriteString("── 龙虎榜 ──\n")
		for i, st := range lhb.Stocks {
			if i >= 5 {
				break
			}
			b.WriteString(fmt.Sprintf("• [%s] %s %+.2f%% 净%s%.1f亿",
				st.Code, st.Name, st.ChangePct, netSign(st.NetAmount), st.NetAmount/1e8))
			if st.Reason != "" {
				b.WriteString(" · " + st.Reason)
			}
			b.WriteString("\n")
		}
		if len(lhb.Institution.BuyStocks) > 0 {
			b.WriteString("机构买入: ")
			parts := make([]string, 0, len(lhb.Institution.BuyStocks))
			for i, st := range lhb.Institution.BuyStocks {
				if i >= 3 {
					break
				}
				parts = append(parts, st.Name)
			}
			b.WriteString(strings.Join(parts, ", ") + "\n")
		}
		b.WriteString("\n")
	}

	// A/H 恐慌温度（自算 RV20，官方波指缺位）
	if len(panicLines) > 0 {
		b.WriteString("── A/H 恐慌温度 ──\n")
		for _, line := range panicLines {
			b.WriteString(line + "\n")
		}
		b.WriteString("\n")
	}

	if narrative != "" {
		b.WriteString(FormatLLMSection("🤖 AI 复盘", narrative))
	}
	if len(failedSections) > 0 {
		b.WriteString("\n⚠️ 数据源异常：" + strings.Join(failedSections, ", ") + "\n")
	}
	return b.String()
}

func (s *MarketBriefingSource) closingNarrative(
	ctx context.Context,
	sen *marketSentimentReport,
	hs *hotSectorEveningReport,
	lhb *lhbEveningReport,
	cf *capitalFlowEveningReport,
) string {
	if s.llmProvider == nil {
		return ""
	}

	var lines []string

	if len(sen.Indices) > 0 {
		idx := make([]string, 0, len(sen.Indices))
		for _, ix := range sen.Indices {
			idx = append(idx, fmt.Sprintf("%s %+.2f%%", ix.Name, ix.ChangePct))
		}
		lines = append(lines, "指数: "+strings.Join(idx, " / "))
	}
	if sen.Breadth.UpCount > 0 || sen.Breadth.DownCount > 0 {
		lines = append(lines, fmt.Sprintf("涨跌: %d/%d, 涨停 %d / 跌停 %d, 炸板率 %.0f%%",
			sen.Breadth.UpCount, sen.Breadth.DownCount,
			sen.Limits.ZtCount, sen.Limits.DtCount, sen.Limits.ZbRate))
	}
	if sen.Sentiment.Level != "" {
		lines = append(lines, fmt.Sprintf("情绪: %s (%.1f)", sen.Sentiment.Level, sen.Sentiment.Score))
	}
	if len(hs.Sectors) > 0 {
		topSec := make([]string, 0, 3)
		for i, sec := range hs.Sectors {
			if i >= 3 {
				break
			}
			topSec = append(topSec, fmt.Sprintf("%s(%+.2f%%)", sec.Name, sec.ChangePct))
		}
		lines = append(lines, "热门板块: "+strings.Join(topSec, ", "))
	}
	if lhb != nil && len(lhb.Stocks) > 0 {
		lines = append(lines, fmt.Sprintf("龙虎榜 Top: %s (净%s%.1f亿)",
			lhb.Stocks[0].Name, netSign(lhb.Stocks[0].NetAmount), lhb.Stocks[0].NetAmount/1e8))
	}
	if cf != nil && cf.Margin != nil && cf.Margin.MarginBalance > 0 {
		lines = append(lines, fmt.Sprintf("两融 %.0f亿 (%+.2f%%)",
			cf.Margin.MarginBalance, cf.Margin.TotalChangePct))
	}

	if len(lines) == 0 {
		return ""
	}

	prompt := fmt.Sprintf(`你是资深 A 股分析师，请基于今日收盘数据做一份 300 字以内收盘复盘:

%s

要求:
1) 概括今日主要走势与风格特征 (1-2 句话)
2) 板块轮动方向: 领涨板块是否有延续性，领跌板块是否有反弹基础
3) 资金面分析: 机构/游资/散户情绪，两融变化信号
4) 龙虎榜活跃度及机构动向
5) 明日关键观察和风险提示
6) 直接输出，不要前置寒暄。`, strings.Join(lines, "\n"))

	return LLMSummarizeWithSource(ctx, s.llmProvider, s.name, prompt, "thinking", 60*time.Second)
}

// ── aggregate: 新闻聚合简报 (digest news_aggregate 桶) ──

type sinaQuote struct {
	price float64
	prev  float64
	pct   float64
}

func parseSinaHQ(body string) map[string]sinaQuote {
	out := make(map[string]sinaQuote)
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "var hq_str_") {
			continue
		}
		eq := strings.Index(line, "=\"")
		if eq < 0 {
			continue
		}
		code := strings.TrimPrefix(line[:eq], "var hq_str_")
		rest := line[eq+2:]
		if end := strings.LastIndex(rest, "\""); end >= 0 {
			rest = rest[:end]
		}
		fields := strings.Split(rest, ",")
		if strings.HasPrefix(code, "hf_") {
			if len(fields) < 8 {
				continue
			}
			price := parseFloat(fields[0])
			prev := parseFloat(fields[7])
			if price <= 0 {
				continue
			}
			pct := 0.0
			if prev > 0 {
				pct = (price - prev) / prev * 100
			}
			out[code] = sinaQuote{price: price, prev: prev, pct: pct}
			continue
		}
		if len(fields) < 9 {
			continue
		}
		price := parseFloat(fields[6])
		prev := parseFloat(fields[3])
		if price <= 0 {
			continue
		}
		out[code] = sinaQuote{price: price, prev: prev, pct: parseFloat(fields[8])}
	}
	return out
}

func parseFloat(value string) float64 {
	v, _ := strconv.ParseFloat(strings.TrimSpace(value), 64)
	return v
}

func fetchSinaQuotes(ctx context.Context, codes []string) map[string]sinaQuote {
	endpoint := "https://hq.sinajs.cn/list=" + strings.Join(codes, ",")
	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Referer", "https://finance.sina.com.cn")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7)")
	client := &http.Client{Timeout: 6 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil
	}
	return parseSinaHQ(string(body))
}

func sinaLine(q sinaQuote, label string) string {
	icon := "🔹"
	if q.pct > 0.05 {
		icon = "🟢"
	} else if q.pct < -0.05 {
		icon = "🔴"
	}
	return fmt.Sprintf("%s %s: %.2f (%+.2f%%)", icon, label, q.price, q.pct)
}

// fetchHKClose 港股收盘：恒指/国企/恒生科技/AH 溢价。
func (s *MarketBriefingSource) fetchHKClose(parent context.Context) ([]*model.Message, error) {
	if !hkWeekday(time.Now()) {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	quotes := fetchSinaQuotes(ctx, []string{"rt_hkHSI", "rt_hkHSCEI", "rt_hkHSTECH", "rt_hkHSAHP"})
	if len(quotes) == 0 {
		return nil, nil
	}
	var b strings.Builder
	b.WriteString("── 港股收盘 ──\n")
	for _, item := range []struct {
		code  string
		label string
	}{
		{"rt_hkHSI", "恒生指数"},
		{"rt_hkHSCEI", "国企指数"},
		{"rt_hkHSTECH", "恒生科技"},
	} {
		if q, ok := quotes[item.code]; ok {
			b.WriteString(sinaLine(q, item.label) + "\n")
		}
	}
	if q, ok := quotes["rt_hkHSAHP"]; ok {
		b.WriteString(fmt.Sprintf("\nAH 溢价指数: %.2f (%+.2f%%)，越高说明 A 股相对 H 股越贵\n", q.price, q.pct))
	}
	now := time.Now()
	msg := &model.Message{
		Type:       model.TypeAnalysis,
		ID:         fmt.Sprintf("hk_close_%s", now.Format("20060102")),
		Title:      fmt.Sprintf("🇭🇰 港股收盘 · %s", now.Format("01-02")),
		Content:    b.String(),
		Source:     s.name,
		SourceType: "market-briefing",
		CreateTime: now,
		FetchTime:  now,
		Tags:       []string{"港股", "收盘", "AH溢价"},
	}
	msg.SetMetadata("display_source", "港股收盘")
	return []*model.Message{msg}, nil
}

// chinaNightLines 返回恒指夜期与富时中国 A50 夜盘。suffix 用于收盘后的"收盘"标注。
func chinaNightLines(ctx context.Context, suffix string) []string {
	quotes := fetchSinaQuotes(ctx, []string{"hf_HSI", "hf_CHA50CFD"})
	var out []string
	if q, ok := quotes["hf_HSI"]; ok {
		out = append(out, sinaLine(q, "恒指夜期"+suffix))
	}
	if q, ok := quotes["hf_CHA50CFD"]; ok {
		out = append(out, sinaLine(q, "A50夜盘"+suffix))
	}
	return out
}

func hkWeekday(now time.Time) bool {
	loc, err := time.LoadLocation("Asia/Hong_Kong")
	if err != nil {
		loc = time.FixedZone("HKT", 8*60*60)
	}
	wd := now.In(loc).Weekday()
	return wd != time.Saturday && wd != time.Sunday
}

// quoteDisplayNames 让关键标的在简报里显示可读名称，而不是被截断的 Yahoo 全名。
type marketSentimentReport struct {
	Indices []struct {
		Name      string  `json:"name"`
		Close     float64 `json:"close"`
		ChangePct float64 `json:"change_pct"`
	} `json:"indices"`
	Breadth struct {
		UpCount   int `json:"up_count"`
		DownCount int `json:"down_count"`
	} `json:"breadth"`
	Limits struct {
		ZtCount int     `json:"limit_up"`
		DtCount int     `json:"limit_down"`
		ZbRate  float64 `json:"broken_ratio"`
	} `json:"limits"`
	Volume struct {
		Total     float64 `json:"total"`
		ChangePct float64 `json:"change_pct"`
	} `json:"volume"`
	Sentiment struct {
		Score float64 `json:"score"`
		Level string  `json:"level"`
	} `json:"sentiment"`
}

type hotSectorEveningReport struct {
	Sectors []struct {
		Name      string  `json:"name"`
		Rank      int     `json:"rank"`
		ChangePct float64 `json:"change_pct"`
		Leaders   []struct {
			Code      string  `json:"code"`
			Name      string  `json:"name"`
			ChangePct float64 `json:"change_pct"`
		} `json:"leaders"`
	} `json:"sectors"`
}

type lhbEveningReport struct {
	Stocks []struct {
		Code      string  `json:"code"`
		Name      string  `json:"name"`
		ChangePct float64 `json:"change_pct"`
		NetAmount float64 `json:"net_amount"`
		Reason    string  `json:"reason"`
	} `json:"stocks"`
	Institution struct {
		BuyStocks []struct {
			Code string `json:"code"`
			Name string `json:"name"`
		} `json:"buy_stocks"`
		SellStocks []struct {
			Code string `json:"code"`
			Name string `json:"name"`
		} `json:"sell_stocks"`
	} `json:"institution"`
}

type capitalFlowEveningReport struct {
	Margin *struct {
		MarginBalance  float64 `json:"margin_balance"`
		TotalChangePct float64 `json:"total_change_pct"`
	} `json:"margin"`
	MainCapitalInflow []struct {
		Code      string  `json:"code"`
		Name      string  `json:"name"`
		NetInflow float64 `json:"net_inflow"`
	} `json:"main_capital_inflow"`
}

func netSign(v float64) string {
	if v >= 0 {
		return "+"
	}
	return "-"
}
