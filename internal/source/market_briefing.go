package source

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Ricaardo/nimbus-os/news/internal/digest"
	"github.com/Ricaardo/nimbus-os/news/internal/llm"
	"github.com/Ricaardo/nimbus-os/news/internal/model"

	"github.com/Ricaardo/nimbus-os/datasources/market"
)

func init() {
	Register("market-briefing", NewMarketBriefingSource)
}

// MarketBriefingSource 盘前/收盘/美盘前瞻 合并简报
// 将多个独立脚本的输出合并为一条消息，通过 LLM 生成叙事
type MarketBriefingSource struct {
	name          string
	briefingType  string // "pre_market", "closing", "us_preview", "aggregate"
	pythonCmd     string
	scriptsDir    string
	marketService market.Service
	llmProvider   llm.Provider
	digestStore   digest.Store

	// 时段组装后的裁剪开关：默认全开，配置显式关闭才跳过对应段落/脚本。
	includeFedwatch bool
	closingSections map[string]bool

	// 美股收盘增量内容
	includeEarnings bool
	earningsMinCap  float64           // 财报只列市值 ≥ 该值的公司（美元）
	ashareStocks    map[string]string // 覆盖默认的 A 股产业链映射
}

func (s *MarketBriefingSource) sectionEnabled(name string) bool {
	if len(s.closingSections) == 0 {
		return true
	}
	return s.closingSections[name]
}

const digestBriefingItemLimit = 12

// SetMarketService 注入平台共享的带缓存行情服务（替代每源新建无缓存实例）
func (s *MarketBriefingSource) SetMarketService(svc market.Service) {
	if svc != nil {
		s.marketService = svc
	}
}

func (s *MarketBriefingSource) SetDigestStore(store digest.Store) {
	s.digestStore = store
}

// SetLLMProvider 实现 LLMSettable
func (s *MarketBriefingSource) SetLLMProvider(p llm.Provider) {
	s.llmProvider = p
}

func NewMarketBriefingSource(cfg Config) (Source, error) {
	s := &MarketBriefingSource{
		name:            cfg.Name,
		briefingType:    "closing", // default
		pythonCmd:       "python3",
		scriptsDir:      "scripts",
		marketService:   market.NewMarketService(),
		includeFedwatch: true,
		includeEarnings: true,
		earningsMinCap:  20e9,
	}
	if v, ok := cfg.Options["briefing_type"].(string); ok && v != "" {
		s.briefingType = v
	}
	if v, ok := cfg.Options["python_cmd"].(string); ok && v != "" {
		s.pythonCmd = v
	}
	if v, ok := cfg.Options["scripts_dir"].(string); ok && v != "" {
		s.scriptsDir = v
	}
	if v, ok := cfg.Options["include_fedwatch"].(bool); ok {
		s.includeFedwatch = v
	}
	if v, ok := cfg.Options["include_earnings"].(bool); ok {
		s.includeEarnings = v
	}
	// 单位：亿美元，默认 200 亿美元。
	if v, ok := cfg.Options["earnings_min_cap_100m"].(float64); ok && v > 0 {
		s.earningsMinCap = v * 1e8
	}
	if v, ok := cfg.Options["earnings_min_cap_100m"].(int); ok && v > 0 {
		s.earningsMinCap = float64(v) * 1e8
	}
	if raw, ok := cfg.Options["ashare_map"].(map[string]interface{}); ok {
		s.ashareStocks = make(map[string]string, len(raw))
		for key, value := range raw {
			if text, ok := value.(string); ok && text != "" {
				s.ashareStocks[strings.ToUpper(key)] = text
			}
		}
	}
	if raw, ok := cfg.Options["sections"].([]interface{}); ok {
		s.closingSections = make(map[string]bool, len(raw))
		for _, value := range raw {
			if name, ok := value.(string); ok && name != "" {
				s.closingSections[name] = true
			}
		}
	}
	return s, nil
}

func (s *MarketBriefingSource) Name() string { return s.name }
func (s *MarketBriefingSource) Type() string { return "market-briefing" }

// Fetch 无父 ctx(兼容旧调用);FetchContext 供引擎/API 传入父 ctx 继承超时。
func (s *MarketBriefingSource) Fetch() ([]*model.Message, error) {
	return s.FetchContext(context.Background())
}

// FetchContext 根据 briefingType 分发到不同逻辑。
// parent 为上层调用方 ctx(API 主动拉取的 330s 兜底 / 调度链路源生命周期 ctx),
// 各 fetch 方法内部以 parent 派生自身超时,父 ctx 到期会级联取消。
func (s *MarketBriefingSource) FetchContext(parent context.Context) ([]*model.Message, error) {
	var (
		messages []*model.Message
		err      error
	)
	switch s.briefingType {
	case "pre_market":
		messages, err = s.fetchPreMarket(parent)
	case "closing":
		messages, err = s.fetchClosing(parent)
	case "us_preview":
		messages, err = s.fetchUSPreview(parent)
	case "us_close":
		messages, err = s.fetchUSClose(parent)
	case "us_overnight":
		messages, err = s.fetchUSOvernight(parent)
	case "hk_close":
		messages, err = s.fetchHKClose(parent)
	case "aggregate":
		messages, err = s.fetchAggregate(parent)
	default:
		return nil, fmt.Errorf("unknown briefing_type: %s", s.briefingType)
	}
	// 兼容旧配置:us_preview 仍可租 us_preview 桶(现配置 briefing_target 已
	// 全部改为 news_aggregate,该桶为空,租约返回空不产生内容)。
	if err != nil || len(messages) == 0 || s.digestStore == nil || s.briefingType != "us_preview" {
		return messages, err
	}
	return s.appendDigest(parent, messages)
}

func (s *MarketBriefingSource) appendDigest(parent context.Context, messages []*model.Message) ([]*model.Message, error) {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	briefing := digest.Briefing(s.briefingType)
	var (
		lease      *digest.Lease
		err        error
		topicAware bool
	)
	if topicStore, ok := s.digestStore.(digest.TopicStore); ok {
		lease, err = topicStore.LeaseTopics(ctx, briefing, digestBriefingItemLimit, 30*time.Minute)
		topicAware = true
	} else {
		lease, err = s.digestStore.Lease(ctx, briefing, digestBriefingItemLimit, 30*time.Minute)
	}
	if err != nil {
		return nil, fmt.Errorf("lease digest: %w", err)
	}
	if lease == nil {
		return messages, nil
	}
	var summary string
	if topicAware {
		summary = digest.RenderTopics(lease.Topics, digestBriefingItemLimit)
	} else {
		summary = digest.Render(lease.Items, digestBriefingItemLimit)
	}
	if summary == "" {
		return messages, nil
	}
	for _, msg := range messages {
		msg.Content = strings.TrimSpace(msg.Content) + "\n\n## 资讯摘要\n" + summary
		msg.SetMetadata("digest_lease_id", lease.ID)
		msg.SetMetadata("digest_briefing", s.briefingType)
	}
	return messages, nil
}

// us2cnSector maps US tickers to CN sector keywords for overseas trigger detection
func (s *MarketBriefingSource) fetchAggregate(parent context.Context) ([]*model.Message, error) {
	ctx, cancel := context.WithTimeout(parent, 4*time.Minute)
	defer cancel()

	// 2. 租 digest news_aggregate 桶
	var summary string
	var leaseID string
	if s.digestStore != nil {
		var lease *digest.Lease
		var err error
		var topicAware bool
		if topicStore, ok := s.digestStore.(digest.TopicStore); ok {
			lease, err = topicStore.LeaseTopics(ctx, digest.NewsAggregate, digestBriefingItemLimit, 30*time.Minute)
			topicAware = true
		} else {
			lease, err = s.digestStore.Lease(ctx, digest.NewsAggregate, digestBriefingItemLimit, 30*time.Minute)
		}
		if err != nil {
			return nil, fmt.Errorf("lease digest: %w", err)
		}
		if lease != nil {
			if topicAware {
				summary = digest.RenderTopics(lease.Topics, digestBriefingItemLimit)
			} else {
				summary = digest.Render(lease.Items, digestBriefingItemLimit)
			}
			leaseID = lease.ID
		}
	}

	// 3. 拼装
	if summary == "" {
		return nil, nil
	}
	now := time.Now()
	var b strings.Builder
	b.WriteString("## 资讯摘要\n" + summary + "\n")
	msg := &model.Message{
		Type:       model.TypeAnalysis,
		ID:         fmt.Sprintf("news_aggregate_%s", now.Format("20060102")),
		Title:      fmt.Sprintf("📰 新闻聚合 · %s", now.Format("01-02")),
		Content:    b.String(),
		Source:     s.name,
		SourceType: "market-briefing",
		CreateTime: now,
		FetchTime:  now,
		Tags:       []string{"新闻", "聚合"},
	}
	// 租到 digest 桶则走 durable digest 投递(与 us-preview 相同路径)
	if leaseID != "" {
		msg.SetMetadata("digest_lease_id", leaseID)
		msg.SetMetadata("digest_briefing", string(digest.NewsAggregate))
	}
	msg.SetMetadata("display_source", "新闻聚合")
	return []*model.Message{msg}, nil
}

// ── us_preview: 美盘前瞻 (21:10) ──
// fedwatch + VIX + 关键标的行情 + AI 叙事

