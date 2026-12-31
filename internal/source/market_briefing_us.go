package source

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Ricaardo/nimbus-os/news/internal/model"

	dsyahoo "github.com/Ricaardo/nimbus-os/datasources/yahoo"
)

func (s *MarketBriefingSource) fetchUSPreview(parent context.Context) ([]*model.Message, error) {
	if !usWeekday(time.Now()) {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(parent, 4*time.Minute)
	defer cancel()

	// 1. 宏观脚本
	var specs []ScriptSpec
	if s.includeFedwatch {
		specs = append(specs, ScriptSpec{Key: "fedwatch", Cmd: s.pythonCmd,
			Args:    []string{s.scriptsDir + "/fedwatch.py", "--json-only"},
			Timeout: 90 * time.Second, Optional: true})
	}
	specs = append(specs, ScriptSpec{Key: "vix_term", Cmd: s.pythonCmd,
		Args:    []string{s.scriptsDir + "/vix_term.py", "--json-only"},
		Timeout: 60 * time.Second, Optional: true})
	results := RunScripts(ctx, SetSpecsSourceName(specs, s.name))

	var fedwatchRaw string
	var vixTermRaw string
	if r, ok := results["fedwatch"]; ok && r.Err == nil {
		fedwatchRaw = string(r.Raw)
	}
	if r, ok := results["vix_term"]; ok && r.Err == nil {
		vixTermRaw = string(r.Raw)
	}
	// 2. 关键标的行情（含夜盘期货、汇率与中概）
	ussymbols := []string{"SPY", "QQQ", "KWEB", "FXI", "ES=F", "NQ=F", "GC=F", "CL=F", "BTC-USD", "USDCNH=X"}
	quoteLines := s.fetchQuotesBlock(ctx, ussymbols)
	preLines := s.fetchExtendedLines(ctx, []string{"SPY", "QQQ", "KWEB", "FXI"}, "盘前")
	rateLines := fetchRatesBlock(ctx)
	chinaNight := chinaNightLines(ctx, "")
	var earningsLines []string
	if s.includeEarnings {
		earningsLines = fetchEarningsBlock(ctx, time.Now().In(newYorkLocation()).Format("2006-01-02"), s.earningsMinCap, "all")
	}

	// 3. AI 叙事
	narrative := s.usPreviewNarrative(ctx, quoteLines, fedwatchRaw, vixTermRaw, earningsLines)
	if len(quoteLines) == 0 && strings.TrimSpace(fedwatchRaw) == "" &&
		strings.TrimSpace(vixTermRaw) == "" && strings.TrimSpace(narrative) == "" {
		return nil, nil
	}

	content := s.renderUSPreview(preLines, quoteLines, rateLines, chinaNight, earningsLines, fedwatchRaw, vixTermRaw, narrative)
	now := time.Now()
	id := fmt.Sprintf("us_preview_%s", now.Format("20060102"))
	msg := &model.Message{
		Type:       model.TypeAnalysis,
		ID:         id,
		Title:      fmt.Sprintf("🌎 美盘前瞻 · %s", now.Format("01-02")),
		Content:    content,
		Source:     s.name,
		SourceType: "market-briefing",
		CreateTime: now,
		FetchTime:  now,
		Tags:       []string{"美股", "盘前", "宏观", "前瞻"},
	}
	msg.SetMetadata("display_source", "美盘前瞻")
	return []*model.Message{msg}, nil
}

func (s *MarketBriefingSource) renderUSPreview(
	preLines []string,
	quotes []string,
	rateLines []string,
	chinaNight []string,
	earningsLines []string,
	fedwatchRaw string,
	vixTermRaw string,
	narrative string,
) string {
	var b strings.Builder

	if len(preLines) > 0 {
		b.WriteString("── 盘前 ──\n")
		for _, line := range preLines {
			b.WriteString(line + "\n")
		}
		b.WriteString("\n")
	}

	// 关键标的行情
	b.WriteString("── 关键标的 ──\n")
	if len(quotes) > 0 {
		for _, line := range quotes {
			b.WriteString(line + "\n")
		}
	} else {
		b.WriteString("暂无数据\n")
	}
	b.WriteString("\n")

	if len(chinaNight) > 0 {
		b.WriteString("── 中国夜盘 ──\n")
		for _, line := range chinaNight {
			b.WriteString(line + "\n")
		}
		b.WriteString("\n")
	}

	if len(rateLines) > 0 {
		b.WriteString("── 利率与美元 ──\n")
		for _, line := range rateLines {
			b.WriteString(line + "\n")
		}
		b.WriteString("\n")
	}

	// FedWatch 利率预期 (formatted for chat)
	if fw := formatFedWatch(fedwatchRaw); fw != "" {
		b.WriteString("── 利率路径 ──\n")
		b.WriteString(fw + "\n\n")
	}

	// VIX 期限结构 (formatted for chat)
	if vt := formatVIXTerm(vixTermRaw); vt != "" {
		b.WriteString("── VIX ──\n")
		b.WriteString(vt + "\n\n")
	}

	if len(earningsLines) > 0 {
		b.WriteString("── 今日大市值财报（盘前/盘后）──\n")
		for _, line := range earningsLines {
			b.WriteString(line + "\n")
		}
		b.WriteString("\n")
	}

	if narrative != "" {
		b.WriteString(FormatLLMSection("🤖 AI 前瞻研判", narrative))
	}
	return b.String()
}

// ── us_close: 美盘收盘 + 盘后 + 夜盘 + A股映射（美东 20:05 后）──

type usCloseData struct {
	indexLines    []string
	rateLines     []string
	sectorLines   []string
	afterLines    []string
	nightLines    []string
	chinaLines    []string
	earningsLines []string
	mappingLines  []string
}

func (s *MarketBriefingSource) fetchUSClose(parent context.Context) ([]*model.Message, error) {
	if !usWeekday(time.Now()) {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(parent, 3*time.Minute)
	defer cancel()

	indexLines := s.fetchQuotesBlock(ctx, []string{"^GSPC", "^IXIC", "^DJI", "^VIX"})
	rateLines := fetchRatesBlock(ctx)
	nightLines := s.fetchQuotesBlock(ctx, []string{"ES=F", "NQ=F", "YM=F", "GC=F", "CL=F", "HG=F", "BTC-USD", "USDCNH=X"})
	sectorChanges := s.quoteChanges(ctx, spdrSectorSymbols)
	sectorLines := append(summarizeSectors(sectorChanges), s.breadthLines(ctx, sectorChanges)...)
	chinaLines := s.fetchQuotesBlock(ctx, []string{"KWEB", "FXI", "SOXX"})
	chinaLines = append(chinaLines, chinaNightLines(ctx, "收盘")...)
	var earningsLines []string
	if s.includeEarnings {
		earningsLines = fetchEarningsBlock(ctx, time.Now().In(newYorkLocation()).Format("2006-01-02"), s.earningsMinCap, "after_hours")
	}
	afterLines := s.fetchExtendedLines(ctx, []string{"SPY", "QQQ", "KWEB", "FXI"}, "盘后")
	mappingLines := s.ashareMappingLines(ctx)

	data := usCloseData{
		indexLines: indexLines, rateLines: rateLines, sectorLines: sectorLines,
		afterLines: afterLines, nightLines: nightLines, chinaLines: chinaLines,
		earningsLines: earningsLines, mappingLines: mappingLines,
	}
	narrative := s.usCloseNarrative(ctx, data)
	if len(indexLines) == 0 && len(nightLines) == 0 && len(afterLines) == 0 &&
		strings.TrimSpace(narrative) == "" {
		return nil, nil
	}

	content := renderUSClose(data, narrative)
	now := time.Now()
	// 收盘简报在北京早上发出，标美东交易日才对得上"哪一天的收盘"。
	ny := now.In(newYorkLocation())
	msg := &model.Message{
		Type:       model.TypeAnalysis,
		ID:         fmt.Sprintf("us_close_%s", ny.Format("20060102")),
		Title:      fmt.Sprintf("🌎 美盘收盘 · %s（含盘后）", ny.Format("01-02")),
		Content:    content,
		Source:     s.name,
		SourceType: "market-briefing",
		CreateTime: now,
		FetchTime:  now,
		Tags:       []string{"美股", "收盘", "盘后", "夜盘", "映射"},
	}
	msg.SetMetadata("display_source", "美盘收盘")
	return []*model.Message{msg}, nil
}

func renderUSClose(data usCloseData, narrative string) string {
	var b strings.Builder
	writeLines := func(title string, lines []string, empty string) {
		b.WriteString(title + "\n")
		if len(lines) == 0 {
			b.WriteString(empty + "\n")
		}
		for _, line := range lines {
			b.WriteString(line + "\n")
		}
		b.WriteString("\n")
	}
	writeLines("── 收盘指数 ──", data.indexLines, "暂无数据")
	writeLines("── 利率与美元 ──", data.rateLines, "暂无数据")
	writeLines("── 板块轮动 ──", data.sectorLines, "暂无数据")
	writeLines("── 盘后/盘前（扩展时段）──", data.afterLines, "扩展时段无成交或数据源不可用")
	writeLines("── 夜盘期货与汇率 ──", data.nightLines, "暂无数据")
	writeLines("── 中国与半导体 ──", data.chinaLines, "暂无数据")
	if len(data.earningsLines) > 0 {
		writeLines("── 今日盘后财报（大市值）──", data.earningsLines, "")
	}
	b.WriteString("注：个股盘后与 Blue Ocean 夜盘不在行情源覆盖内，\n")
	b.WriteString("ETF 盘后用 Nasdaq 收盘后报价，期货与汇率代理隔夜方向。\n\n")
	if len(data.mappingLines) > 0 {
		writeLines("── 对明日 A 股/港股映射（仅方向参考）──", data.mappingLines, "")
	}
	if narrative != "" {
		b.WriteString(FormatLLMSection("🤖 AI 收盘复盘", narrative))
	}
	return b.String()
}

func (s *MarketBriefingSource) usCloseNarrative(ctx context.Context, data usCloseData) string {
	if s.llmProvider == nil {
		return ""
	}
	var lines []string
	appendBlock := func(title string, items []string) {
		if len(items) == 0 {
			return
		}
		lines = append(lines, "【"+title+"】")
		lines = append(lines, items...)
	}
	appendBlock("收盘指数", data.indexLines)
	appendBlock("利率与美元", data.rateLines)
	appendBlock("板块轮动", data.sectorLines)
	appendBlock("盘后", data.afterLines)
	appendBlock("夜盘期货与汇率", data.nightLines)
	appendBlock("中国与半导体", data.chinaLines)
	appendBlock("今日盘后财报", data.earningsLines)
	appendBlock("对A股/港股映射", data.mappingLines)
	prompt := fmt.Sprintf(`你是资深美股收盘分析师，请基于以下数据做 280 字以内收盘复盘:

%s

要求:
1) 指数与风格（科技/价值/防御）表现
2) 盘后与夜盘期货指向，是否预示明日开盘方向
3) VIX 与风险偏好
4) 结合"对A股/港股映射"给条件式判断：只说明哪些板块受影响、方向如何，不要点名个股、不要预测点位
5) 直接输出，不要前置寒暄。`, strings.Join(lines, "\n"))
	return LLMSummarizeWithSource(ctx, s.llmProvider, s.name+"-us-close", prompt, "thinking", 50*time.Second)
}

// ── us_overnight: 中国白天美股夜盘快照（挂在 A 股收盘简报里）──

func (s *MarketBriefingSource) fetchUSOvernight(parent context.Context) ([]*model.Message, error) {
	if !usWeekday(time.Now()) {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(parent, 90*time.Second)
	defer cancel()

	nightLines := s.fetchQuotesBlock(ctx, []string{"ES=F", "NQ=F", "USDCNH=X", "GC=F", "CL=F"})
	extLines := s.fetchExtendedLines(ctx, []string{"SPY", "QQQ", "KWEB", "FXI"}, "夜盘")
	mapping := s.ashareMappingLines(ctx)
	if len(nightLines) == 0 && len(extLines) == 0 && len(mapping) == 0 {
		return nil, nil
	}
	var b strings.Builder
	b.WriteString("── 夜盘期货与汇率 ──\n")
	for _, line := range nightLines {
		b.WriteString(line + "\n")
	}
	if len(extLines) > 0 {
		b.WriteString("\n── ETF 夜盘/盘前 ──\n")
		for _, line := range extLines {
			b.WriteString(line + "\n")
		}
	}
	if len(mapping) > 0 {
		b.WriteString("\n── 对明日 A 股映射（仅方向参考）──\n")
		for _, line := range mapping {
			b.WriteString(line + "\n")
		}
	}
	b.WriteString("\n注：个股 Blue Ocean 夜盘不在行情源覆盖内，用期货与 ETF 代理。\n")

	now := time.Now()
	msg := &model.Message{
		Type:       model.TypeAnalysis,
		ID:         fmt.Sprintf("us_overnight_%s", now.In(newYorkLocation()).Format("20060102")),
		Title:      fmt.Sprintf("🌃 美股夜盘 · %s", now.In(newYorkLocation()).Format("01-02")),
		Content:    b.String(),
		Source:     s.name,
		SourceType: "market-briefing",
		CreateTime: now,
		FetchTime:  now,
		Tags:       []string{"美股", "夜盘", "映射"},
	}
	msg.SetMetadata("display_source", "美股夜盘")
	return []*model.Message{msg}, nil
}

// ── 盘前/盘后/夜盘扩展时段报价（Nasdaq 公开接口，失败静默降级）──

var spdrSectorSymbols = []string{"XLK", "XLF", "XLE", "XLV", "XLY", "XLP", "XLI", "XLU", "XLB", "XLRE", "XLC"}

var spdrSectorNames = map[string]string{
	"XLK": "科技", "XLF": "金融", "XLE": "能源", "XLV": "医疗", "XLY": "可选消费",
	"XLP": "必需消费", "XLI": "工业", "XLU": "公用", "XLB": "材料", "XLRE": "地产", "XLC": "通信",
}

type nasdaqQuotePayload struct {
	Data struct {
		MarketStatus string `json:"marketStatus"`
		PrimaryData  struct {
			LastSalePrice      string `json:"lastSalePrice"`
			PercentageChange   string `json:"percentageChange"`
			LastTradeTimestamp string `json:"lastTradeTimestamp"`
		} `json:"primaryData"`
		SecondaryData struct {
			LastSalePrice string `json:"lastSalePrice"`
		} `json:"secondaryData"`
	} `json:"data"`
}

func (s *MarketBriefingSource) fetchExtendedLines(ctx context.Context, symbols []string, label string) []string {
	lines := make([]string, len(symbols))
	var wg sync.WaitGroup
	for i, sym := range symbols {
		wg.Add(1)
		go func(i int, sym string) {
			defer wg.Done()
			price, changePct, status, ok := fetchNasdaqExtended(ctx, sym)
			if !ok {
				return
			}
			sessionLabel := label
			switch strings.ToLower(status) {
			case "pre-market":
				sessionLabel = "盘前"
			case "after-hours":
				sessionLabel = "盘后"
			}
			icon := "🔹"
			if changePct > 0.05 {
				icon = "🟢"
			} else if changePct < -0.05 {
				icon = "🔴"
			}
			name := quoteDisplayNames[sym]
			if name == "" {
				name = sym
			}
			lines[i] = fmt.Sprintf("%s %s %s %.2f (%+.2f%%)", icon, sessionLabel, name, price, changePct)
		}(i, sym)
	}
	wg.Wait()
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

func fetchNasdaqExtended(ctx context.Context, symbol string) (float64, float64, string, bool) {
	assetClass := "etf"
	endpoint := fmt.Sprintf("https://api.nasdaq.com/api/quote/%s/info?assetclass=%s", symbol, assetClass)
	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return 0, 0, "", false
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 Chrome/120 Safari/537.36")
	req.Header.Set("Accept", "application/json")
	client := &http.Client{Timeout: 6 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return 0, 0, "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, 0, "", false
	}
	var payload nasdaqQuotePayload
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return 0, 0, "", false
	}
	price := parseMoney(payload.Data.PrimaryData.LastSalePrice)
	prev := parseMoney(payload.Data.SecondaryData.LastSalePrice)
	if price <= 0 || prev <= 0 || price == prev {
		return 0, 0, "", false
	}
	change := parsePercent(payload.Data.PrimaryData.PercentageChange)
	if change == 0 && price != prev {
		change = (price - prev) / prev * 100
	}
	return price, change, payload.Data.MarketStatus, true
}

// formatEPS 把 Nasdaq 的 (0.05) / $1.43 转成中文可读的 -0.05 / 1.43。
func formatEPS(value string) string {
	value = strings.TrimSpace(value)
	negative := strings.HasPrefix(value, "(") && strings.HasSuffix(value, ")")
	value = strings.Trim(value, "()")
	value = strings.TrimPrefix(value, "$")
	if negative && !strings.HasPrefix(value, "-") {
		value = "-" + value
	}
	return value
}

func parseMoney(value string) float64 {
	value = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(value), "$"))
	value = strings.ReplaceAll(value, ",", "")
	v, _ := strconv.ParseFloat(value, 64)
	return v
}

func parsePercent(value string) float64 {
	value = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(value), "%"))
	value = strings.TrimPrefix(value, "+")
	v, _ := strconv.ParseFloat(value, 64)
	return v
}

func (s *MarketBriefingSource) quoteChanges(ctx context.Context, symbols []string) map[string]float64 {
	changes := make(map[string]float64, len(symbols))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, sym := range symbols {
		wg.Add(1)
		go func(sym string) {
			defer wg.Done()
			q, err := s.marketService.GetMarketQuote(ctx, sym)
			if err != nil || q == nil {
				return
			}
			mu.Lock()
			changes[sym] = q.ChangePercent
			mu.Unlock()
		}(sym)
	}
	wg.Wait()
	return changes
}

func summarizeSectors(changes map[string]float64) []string {
	type row struct {
		symbol string
		change float64
	}
	rows := make([]row, 0, len(changes))
	for sym, change := range changes {
		rows = append(rows, row{sym, change})
	}
	if len(rows) == 0 {
		return nil
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].change > rows[j].change })
	format := func(rows []row) string {
		parts := make([]string, 0, len(rows))
		for _, r := range rows {
			name := spdrSectorNames[r.symbol]
			if name == "" {
				name = r.symbol
			}
			parts = append(parts, fmt.Sprintf("%s %+.2f%%", name, r.change))
		}
		return strings.Join(parts, " · ")
	}
	top := rows
	if len(top) > 3 {
		top = top[:3]
	}
	bottom := rows
	if len(bottom) > 3 {
		bottom = bottom[len(bottom)-3:]
		for i, j := 0, len(bottom)-1; i < j; i, j = i+1, j-1 {
			bottom[i], bottom[j] = bottom[j], bottom[i]
		}
	}
	return []string{"领涨：" + format(top), "领跌：" + format(bottom)}
}

// breadthLines 自己算宽度：11 个 SPDR 板块的涨跌家数，以及等权 vs 市值的差值。
// 免费源没有稳定的 NYSE/Nasdaq 涨跌家数，板块宽度是当前可得的最可靠代理。
func (s *MarketBriefingSource) breadthLines(ctx context.Context, sectors map[string]float64) []string {
	up, down := 0, 0
	for _, change := range sectors {
		switch {
		case change > 0:
			up++
		case change < 0:
			down++
		}
	}
	if up+down == 0 {
		return nil
	}
	lines := []string{fmt.Sprintf("板块宽度：%d 涨 %d 跌（共 %d 个板块）", up, down, up+down)}
	changes := s.quoteChanges(ctx, []string{"RSP", "SPY"})
	rsp, okRSP := changes["RSP"]
	spy, okSPY := changes["SPY"]
	if okRSP && okSPY {
		jump := "中性"
		if rsp-spy > 0.3 {
			jump = "偏强（等权跑赢市值）"
		} else if rsp-spy < -0.3 {
			jump = "偏弱（市值跑赢等权）"
		}
		lines = append(lines, fmt.Sprintf("等权 %+.2f%% vs 市值 %+.2f%% → 宽度%s", rsp, spy, jump))
	}
	return lines
}

// ── 今日大市值财报（Nasdaq 日历，非官方接口，失败静默降级）──

type nasdaqEarningsRow struct {
	Time        string `json:"time"`
	Symbol      string `json:"symbol"`
	Name        string `json:"name"`
	MarketCap   string `json:"marketCap"`
	EPSForecast string `json:"epsForecast"`
}

type nasdaqEarningsPayload struct {
	Data struct {
		Rows []nasdaqEarningsRow `json:"rows"`
	} `json:"data"`
}

// fetchEarningsBlock 拉取指定美东日期的大市值财报。
// session 可选："pre_market"（仅盘前）、"after_hours"（仅盘后）、"all"（盘前优先 + 盘后）。
func fetchEarningsBlock(ctx context.Context, date string, minCap float64, session string) []string {
	endpoint := fmt.Sprintf("https://api.nasdaq.com/api/calendar/earnings?date=%s", date)
	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 Chrome/120 Safari/537.36")
	req.Header.Set("Accept", "application/json")
	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var payload nasdaqEarningsPayload
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil
	}
	return formatNasdaqEarningsRows(payload.Data.Rows, minCap, session)
}

func formatNasdaqEarningsRows(rows []nasdaqEarningsRow, minCap float64, session string) []string {
	type entry struct {
		order int
		cap   float64
		line  string
	}
	var entries []entry
	for _, row := range rows {
		var label string
		var order int
		switch row.Time {
		case "time-pre-market":
			if session != "pre_market" && session != "all" {
				continue
			}
			label, order = "盘前", 0
		case "time-after-hours":
			if session != "after_hours" && session != "all" {
				continue
			}
			label, order = "盘后", 1
		default:
			continue
		}
		cap := parseMoney(row.MarketCap)
		if cap < minCap {
			continue
		}
		eps := strings.TrimSpace(row.EPSForecast)
		if eps == "" || eps == "N/A" {
			eps = "暂无"
		}
		entries = append(entries, entry{
			order: order,
			cap:   cap,
			line:  fmt.Sprintf("%s %s（市值 %.0f 亿美元，预期每股收益 %s 美元）", label, row.Symbol, cap/1e8, formatEPS(eps)),
		})
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].order != entries[j].order {
			return entries[i].order < entries[j].order
		}
		return entries[i].cap > entries[j].cap
	})
	limit := 6
	if session == "all" {
		limit = 8
	}
	if len(entries) > limit {
		entries = entries[:limit]
	}
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.line
	}
	return out
}

// ashareMappingLines 把美股锚点映射到 A 股/港股板块与产业链方向。
func (s *MarketBriefingSource) ashareMappingLines(ctx context.Context) []string {
	changes := s.quoteChanges(ctx, []string{"^IXIC", "SOXX", "KWEB", "CL=F", "GC=F", "HG=F", "USDCNH=X"})
	stocks := s.quoteChanges(ctx, []string{"NVDA", "AAPL", "TSLA"})
	out := renderAshareMapping(changes, stocks, s.ashareStocks)
	// 美债用收益率变化（百分点）判断，ChangePercent 是收益率的百分比，不适合直接比。
	if q, err := dsyahoo.GetQuote(ctx, "^TNX"); err == nil && q != nil && q.PrevClose > 0 {
		delta := q.Last - q.PrevClose
		if delta >= 0.05 {
			out = append(out, fmt.Sprintf("美债 10Y +%.2fpp → 成长股估值承压、红利相对占优", delta))
		} else if delta <= -0.05 {
			out = append(out, fmt.Sprintf("美债 10Y %.2fpp → 成长股估值压力缓解", delta))
		}
	}
	if len(out) == 0 {
		out = append(out, "各锚点变动均未达到阈值，暂无明确方向映射")
	}
	return out
}

var defaultAshareChains = map[string]string{
	"SOXX": "半导体设备/材料：北方华创、中微公司、沪硅产业",
	"KWEB": "港股互联网：腾讯、阿里、美团",
	"CL=F": "石化/油服：中国石油、中国海油、中海油服",
	"GC=F": "黄金：山东黄金、紫金矿业、中金黄金",
	"HG=F": "铜：紫金矿业、江西铜业、铜陵有色",
	"NVDA": "算力/光模块/PCB：中际旭创、新易盛、沪电股份、工业富联",
	"AAPL": "苹果链：立讯精密、歌尔股份、蓝思科技",
	"TSLA": "特斯拉链：拓普集团、三花智控、旭升集团",
}

func renderAshareMapping(changes, stocks map[string]float64, overrides map[string]string) []string {
	type rule struct {
		symbol    string
		threshold float64
		label     string
		up        string
		down      string
		chain     bool
	}
	rules := []rule{
		{"^IXIC", 0.5, "纳指", "创业板/科创、AI 算力情绪偏暖", "创业板/科创、AI 算力承压", false},
		{"SOXX", 0.8, "费城半导体", "A 股半导体/设备/PCB 偏暖", "A 股半导体/设备/PCB 承压", true},
		{"KWEB", 0.8, "中概互联网", "港股互联网、A 股相关映射偏暖", "港股互联网、A 股相关映射承压", true},
		{"CL=F", 1.5, "原油", "石油石化/油服偏强", "石油石化/油服偏弱", true},
		{"GC=F", 0.8, "黄金", "黄金股偏强", "黄金股偏弱", true},
		{"HG=F", 1.0, "铜", "有色/铜产业链偏强", "有色/铜产业链偏弱", true},
		{"USDCNH=X", 0.2, "美元/离岸人民币", "人民币走弱，出口链相对受益、北向承压", "人民币走强，出口链承压、北向偏暖", false},
	}
	var out []string
	for _, r := range rules {
		change, ok := changes[r.symbol]
		if !ok || absFloat(change) < r.threshold {
			continue
		}
		text := r.down
		if change > 0 {
			text = r.up
		}
		line := fmt.Sprintf("%s %+.2f%% → %s", r.label, change, text)
		if r.chain {
			line += "（" + chainFor(r.symbol, overrides) + "）"
		}
		out = append(out, line)
	}

	stockRules := []struct {
		symbol    string
		threshold float64
		label     string
	}{
		{"NVDA", 2.0, "英伟达"},
		{"AAPL", 1.5, "苹果"},
		{"TSLA", 2.5, "特斯拉"},
	}
	for _, r := range stockRules {
		change, ok := stocks[r.symbol]
		if !ok || absFloat(change) < r.threshold {
			continue
		}
		out = append(out, fmt.Sprintf("%s %+.2f%% → %s", r.label, change, chainFor(r.symbol, overrides)))
	}
	return out
}

func chainFor(symbol string, overrides map[string]string) string {
	if overrides != nil {
		if text, ok := overrides[symbol]; ok && text != "" {
			return text
		}
	}
	if text, ok := defaultAshareChains[symbol]; ok {
		return text
	}
	return "产业链关注"
}

func absFloat(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

// usWeekday 按美东日期判断是否美股交易日：北京周六对应美东周五（应推送），
// 北京周一对应美东周日（应跳过），所以不能用本地星期。
func usWeekday(now time.Time) bool {
	wd := now.In(newYorkLocation()).Weekday()
	return wd != time.Saturday && wd != time.Sunday
}

func (s *MarketBriefingSource) usPreviewNarrative(
	ctx context.Context,
	quotes []string,
	fedwatchRaw string,
	vixTermRaw string,
	earningsLines []string,
) string {
	if s.llmProvider == nil {
		return ""
	}

	var lines []string
	lines = append(lines, "【关键标的行情】")
	lines = append(lines, quotes...)

	if fedwatchRaw != "" {
		lines = append(lines, fmt.Sprintf("【FedWatch利率预期】%s", truncateStr(fedwatchRaw, 600)))
	}
	if vixTermRaw != "" {
		lines = append(lines, fmt.Sprintf("【VIX期限结构】%s", truncateStr(vixTermRaw, 600)))
	}
	if len(earningsLines) > 0 {
		lines = append(lines, "【今日大市值财报】")
		lines = append(lines, earningsLines...)
	}

	prompt := fmt.Sprintf(`你是资深美股盘前分析师，请基于以下数据做 250 字以内美盘前瞻研判:

%s

要求:
1) 盘前核心矛盾与驱动因素
2) 利率预期对市场的影响（科技/价值/防御风格轮动）
3) VIX 反映的市场恐慌/贪婪信号
4) 今晚关键风险/事件关注
5) 直接输出，不要前置寒暄。`, strings.Join(lines, "\n"))

	return LLMSummarizeWithSource(ctx, s.llmProvider, s.name+"-us", prompt, "thinking", 50*time.Second)
}

// ── 工具方法 ──

// ── 港股收盘与夜期（新浪公开行情，非官方接口，失败静默降级）──

