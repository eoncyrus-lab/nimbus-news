package source

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"

	dsyahoo "github.com/Ricaardo/nimbus-os/datasources/yahoo"
)

var quoteDisplayNames = map[string]string{
	"ES=F": "标普期货", "NQ=F": "纳指期货", "YM=F": "道指期货",
	"GC=F": "黄金", "CL=F": "原油", "HG=F": "铜",
	"BTC-USD": "比特币", "USDCNH=X": "离岸人民币",
	"KWEB": "中概互联网ETF", "FXI": "中国大盘ETF", "RSP": "标普等权ETF", "SOXX": "费城半导体ETF",
	"SPY": "标普500ETF", "QQQ": "纳指100ETF", "^GSPC": "标普500", "^IXIC": "纳斯达克",
	"^DJI": "道指", "^VIX": "恐慌指数VIX", "DX-Y.NYB": "美元指数",
	"^HSI": "恒生指数", "^HSTECH": "恒生科技ETF", "SI=F": "白银",
	"000001.SS": "上证指数", "399001.SZ": "深证成指", "399006.SZ": "创业板指",
}

// fetchRatesBlock 用 Yahoo 原始报价取美债收益率：行情服务的 CBOE 适配器会把
// ^TNX 放大 10 倍，直接显示会变成 48.59 这种值。
func fetchRatesBlock(ctx context.Context) []string {
	var out []string
	for _, item := range []struct {
		symbol string
		name   string
	}{{"^TNX", "美债10Y"}, {"^FVX", "美债5Y"}, {"^TYX", "美债30Y"}} {
		q, err := dsyahoo.GetQuote(ctx, item.symbol)
		if err != nil || q == nil || q.Last == 0 {
			continue
		}
		delta := q.Last - q.PrevClose
		icon := "🔹"
		if delta > 0.001 {
			icon = "🔴" // 收益率上行
		} else if delta < -0.001 {
			icon = "🟢"
		}
		out = append(out, fmt.Sprintf("%s %s: %.2f%% (%+.2fpp)", icon, item.name, q.Last, delta))
	}
	if q, err := dsyahoo.GetQuote(ctx, "DX-Y.NYB"); err == nil && q != nil && q.Last > 0 {
		pct := 0.0
		if q.PrevClose > 0 {
			pct = (q.Last - q.PrevClose) / q.PrevClose * 100
		}
		icon := "🔹"
		if pct > 0.05 {
			icon = "🟢"
		} else if pct < -0.05 {
			icon = "🔴"
		}
		out = append(out, fmt.Sprintf("%s 美元指数: %.2f (%+.2f%%)", icon, q.Last, pct))
	}
	return out
}

// fetchQuotesBlock 批量获取行情，返回格式化行
func (s *MarketBriefingSource) fetchQuotesBlock(ctx context.Context, symbols []string) []string {
	// 并发拉取：串行时末位符号(如 BTC-USD)会因共享 ctx 超时被饿死。
	// 结果按下标回填,保持符号顺序稳定。
	lines := make([]string, len(symbols))
	var wg sync.WaitGroup
	for i, sym := range symbols {
		wg.Add(1)
		go func(i int, sym string) {
			defer wg.Done()
			q, err := s.marketService.GetMarketQuote(ctx, sym)
			if err != nil || q == nil || q.Price == 0 {
				return
			}

			icon := "🔹"
			if q.ChangePercent > 0 {
				icon = "🟢"
			} else if q.ChangePercent < 0 {
				icon = "🔴"
			}

			name := q.Name
			if alias, ok := quoteDisplayNames[sym]; ok {
				name = alias
			}
			if name == "" {
				name = sym
			}
			if len([]rune(name)) > 12 {
				name = string([]rune(name)[:12])
			}

			lines[i] = fmt.Sprintf("%s %s: %.2f (%+.2f%%)", icon, name, q.Price, q.ChangePercent)
		}(i, sym)
	}
	wg.Wait()

	var out []string
	for _, line := range lines {
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

// truncateStr 按 rune 截断字符串，避免切坏多字节 UTF-8
func truncateStr(s string, maxLen int) string {
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	return string(r[:maxLen]) + "..."
}

// overseasTriggerCheck 检测隔夜美股触发异动，返回超过阈值的信号列表
func (s *MarketBriefingSource) overseasTriggerCheck(ctx context.Context) []overseasSignal {
	var signals []overseasSignal
	for ticker, sectors := range us2cnSector {
		q, err := s.marketService.GetMarketQuote(ctx, ticker)
		if err != nil || q == nil {
			continue
		}
		if abs(q.ChangePercent) >= 5.0 {
			signals = append(signals, overseasSignal{
				Ticker:    ticker,
				ChangePct: q.ChangePercent,
				Sectors:   sectors,
			})
		}
	}
	// sort by absolute change descending
	sort.Slice(signals, func(i, j int) bool {
		return abs(signals[i].ChangePct) > abs(signals[j].ChangePct)
	})
	return signals
}

func abs(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

// ─── JSON → human-readable formatters (for Discord / WeChat) ───

type fedwatchData struct {
	EFFR     float64 `json:"effr"`
	Stale    *string `json:"stale,omitempty"`
	Meetings []struct {
		Date    string             `json:"date"`
		Implied float64            `json:"implied"`
		DeltaBP float64            `json:"delta_bp"`
		Probs   map[string]float64 `json:"probs"`
	} `json:"meetings"`
}

func formatFedWatch(raw string) string {
	var d fedwatchData
	if err := json.Unmarshal([]byte(raw), &d); err != nil || len(d.Meetings) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("EFFR %.2f%%", d.EFFR))
	for _, m := range d.Meetings {
		// bias emoji
		bias := "hold"
		for k, v := range m.Probs {
			if m.Probs[bias] < v {
				bias = k
			}
		}
		emoji := map[string]string{"cut": "🟢", "hold": "⚪", "hike": "🔴"}[bias]
		b.WriteString(fmt.Sprintf("  %s %s %5.2f%%", emoji, shortMonthDay(m.Date), m.Implied))
	}
	if d.Stale != nil && strings.TrimSpace(*d.Stale) != "" {
		b.WriteString(fmt.Sprintf("  (缓存 %s)", *d.Stale))
	}
	return b.String()
}

type vixTermData struct {
	VIX    float64            `json:"vix"`
	VIX3M  float64            `json:"vix3m"`
	Ratio  float64            `json:"ratio"`
	Regime string             `json:"regime"`
	Prices map[string]float64 `json:"prices"`
}

func formatVIXTerm(raw string) string {
	var d vixTermData
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("%s  ", d.Regime))
	// term structure in one line: 9D → VIX → 3M → 6M
	order := []string{"_VIX9D", "_VIX", "_VIX3M", "_VIX6M"}
	labels := map[string]string{"_VIX9D": "9D", "_VIX": "VIX", "_VIX3M": "3M", "_VIX6M": "6M"}
	for _, k := range order {
		if v, ok := d.Prices[k]; ok {
			b.WriteString(fmt.Sprintf("%s:%.1f  ", labels[k], v))
		}
	}
	b.WriteString(fmt.Sprintf("R:%.2f", d.Ratio))
	return b.String()
}

// fetchGoldSilverRatio returns a formatted gold/silver ratio line.
func (s *MarketBriefingSource) fetchGoldSilverRatio(ctx context.Context) string {
	doFetch := func(sym string) float64 {
		q, err := s.marketService.GetMarketQuote(ctx, sym)
		if err != nil || q == nil || q.Price == 0 {
			return 0
		}
		return q.Price
	}
	gold := doFetch("GC=F")
	silver := doFetch("SI=F")
	if gold <= 0 || silver <= 0 {
		return ""
	}
	ratio := gold / silver
	note := " (正常 70-85)"
	if ratio > 85 {
		note = " ⚠️ 白银相对低估"
	} else if ratio < 70 {
		note = " ⚠️ 黄金相对低估"
	}
	return fmt.Sprintf("📊 金银比: %.1f%s", ratio, note)
}

// fetchForexLines returns formatted forex rate lines.
func (s *MarketBriefingSource) fetchForexLines(ctx context.Context) []string {
	pairs := []string{"USDCNY=X", "EURCNY=X", "HKDCNY=X"}
	var lines []string
	for _, sym := range pairs {
		q, err := s.marketService.GetMarketQuote(ctx, sym)
		if err != nil || q == nil || q.Price == 0 {
			continue
		}
		label := strings.TrimSuffix(sym, "=X")
		lines = append(lines, fmt.Sprintf("  %s: %.4f", label, q.Price))
	}
	return lines
}

