package source

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/xml"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html/charset"

	"github.com/Ricaardo/nimbus-os/news/internal/model"
)

func init() {
	Register("rss", NewRSSSource)
}

const (
	defaultRSSMaxResponseBytes int64 = 4 << 20
	maxRSSItemsPerFetch              = 50
)

// RSSSource RSS 数据源
type RSSSource struct {
	name                string
	url                 string
	allowedSources      []string // 允许的来源域名（如 reuters.com, bloomberg.com）
	requireKeywords     []string // 必须包含的关键词（标题或内容需匹配其一）
	excludeKeywords     []string
	excludeLinkPatterns []string
	excludeVideoOnly    bool
	excludeReposts      bool
	sendImages          bool // 从链接页取首图随消息推送
	fetchLinkedBody     bool
	linkedBodyAppend    bool // append linked body instead of replacing content
	linkedBodyHosts     map[string]struct{}
	linkedBodyMaxChars  int
	formatBullets       bool          // 长文按句切分成 "- " 分点（ForexLive 要闻汇总）
	bulletMinRunes      int           // 触发分点的正文长度下限
	isGoogleNews        bool          // 是否是 Google News RSS
	maxAge              time.Duration // 新闻最大时效（默认24小时）
	maxResponseBytes    int64
	defaultLoc          *time.Location // 无时区 pubDate（如 stats.gov.cn）的默认时区，nil 表示 UTC
	tags                []string       // per-source category tags injected into every message
	httpClient          *http.Client

	// 条件请求(ETag/Last-Modified):上游未变化时 304 免下载。
	// 高频轮询源(300s×288轮/天)绝大多数轮次内容不变,可省 ~97% 流量与解析。
	condMu           sync.Mutex
	etag             string
	lastModified     string
	notModifiedSkips int64 // 可观测:304 跳过次数

	// 链接页取图结果缓存：同一批条目会在 max_age 窗口内被反复抓到，
	// 缓存空结果同样有意义（纯文字帖不再重复请求页面）。
	imageMu    sync.Mutex
	imageCache map[string]imageCacheEntry

	// 跨轮已见条目 ID 缓存：避免无 304 响应的源每轮把 max_age 窗口内的旧条目
	// 反复吐给 NewsStore / EventEngine / 过滤链（减少 97% 伪重复与写放大）。
	seenMu  sync.Mutex
	seenIDs map[string]time.Time
}

// NewRSSSource 创建 RSS 源
func NewRSSSource(cfg Config) (Source, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSHandshakeTimeout = 20 * time.Second
	transport.ResponseHeaderTimeout = 25 * time.Second

	source := &RSSSource{
		name:               cfg.Name,
		url:                cfg.URL,
		isGoogleNews:       strings.Contains(cfg.URL, "news.google.com"),
		maxAge:             24 * time.Hour, // 默认24小时
		maxResponseBytes:   defaultRSSMaxResponseBytes,
		linkedBodyHosts:    make(map[string]struct{}),
		linkedBodyMaxChars: 12000,
		bulletMinRunes:     400,
		httpClient:         &http.Client{Timeout: 30 * time.Second, Transport: transport},
		imageCache:         make(map[string]imageCacheEntry),
		seenIDs:            make(map[string]time.Time),
	}

	// 解析 allowed_sources 配置
	if allowedRaw, ok := cfg.Options["allowed_sources"]; ok {
		if allowedList, ok := allowedRaw.([]interface{}); ok {
			for _, s := range allowedList {
				if str, ok := s.(string); ok {
					source.allowedSources = append(source.allowedSources, strings.ToLower(str))
				}
			}
		}
	}

	// 解析 max_age 配置（单位：小时）
	if maxAgeRaw, ok := cfg.Options["max_age_hours"]; ok {
		switch v := maxAgeRaw.(type) {
		case int:
			source.maxAge = time.Duration(v) * time.Hour
		case float64:
			source.maxAge = time.Duration(v) * time.Hour
		}
	}

	// 解析 require_keywords 配置
	if keywordsRaw, ok := cfg.Options["require_keywords"]; ok {
		if keywordList, ok := keywordsRaw.([]interface{}); ok {
			for _, k := range keywordList {
				if str, ok := k.(string); ok {
					source.requireKeywords = append(source.requireKeywords, strings.ToLower(str))
				}
			}
		}
	}

	source.excludeVideoOnly = optionBool(cfg.Options, "exclude_video_only")
	source.excludeReposts = optionBool(cfg.Options, "exclude_reposts")
	source.sendImages = optionBool(cfg.Options, "send_images")
	source.fetchLinkedBody = optionBool(cfg.Options, "fetch_linked_body")
	source.linkedBodyAppend = optionBool(cfg.Options, "linked_body_append")
	if format, _ := cfg.Options["format"].(string); strings.EqualFold(format, "bullets") {
		source.formatBullets = true
	}
	if optionBool(cfg.Options, "bullets") {
		source.formatBullets = true
	}
	if n := optionInt(cfg.Options, "bullet_min_runes"); n > 0 {
		source.bulletMinRunes = n
	}
	source.excludeLinkPatterns = optionStrings(cfg.Options, "exclude_link_patterns")
	source.excludeKeywords = optionStrings(cfg.Options, "exclude_keywords")
	source.tags = optionTags(cfg.Options, "tags")
	for _, host := range optionStrings(cfg.Options, "linked_body_hosts") {
		source.linkedBodyHosts[host] = struct{}{}
	}
	if n := optionInt(cfg.Options, "linked_body_max_chars"); n > 0 {
		source.linkedBodyMaxChars = n
	}
	if n := optionInt(cfg.Options, "max_response_bytes"); n > 0 {
		source.maxResponseBytes = int64(n)
	}
	if tz, _ := cfg.Options["timezone"].(string); strings.TrimSpace(tz) != "" {
		if loc, err := time.LoadLocation(strings.TrimSpace(tz)); err == nil {
			source.defaultLoc = loc
		} else {
			slog.Warn("invalid rss timezone option, fallback to UTC", "source", cfg.Name, "timezone", tz, "error", err)
		}
	}

	return source, nil
}

func optionBool(options map[string]interface{}, key string) bool {
	v, _ := options[key].(bool)
	return v
}

func optionStrings(options map[string]interface{}, key string) []string {
	var result []string
	switch values := options[key].(type) {
	case []interface{}:
		for _, value := range values {
			if s, ok := value.(string); ok && strings.TrimSpace(s) != "" {
				result = append(result, strings.ToLower(strings.TrimSpace(s)))
			}
		}
	case []string:
		for _, value := range values {
			if strings.TrimSpace(value) != "" {
				result = append(result, strings.ToLower(strings.TrimSpace(value)))
			}
		}
	}
	return result
}

// optionTags is like optionStrings but preserves original case (for display tags).
func optionTags(options map[string]interface{}, key string) []string {
	var result []string
	switch values := options[key].(type) {
	case []interface{}:
		for _, value := range values {
			if s, ok := value.(string); ok && strings.TrimSpace(s) != "" {
				result = append(result, strings.TrimSpace(s))
			}
		}
	case []string:
		for _, value := range values {
			if strings.TrimSpace(value) != "" {
				result = append(result, strings.TrimSpace(value))
			}
		}
	}
	return result
}

func optionInt(options map[string]interface{}, key string) int {
	switch v := options[key].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	case string:
		n, _ := strconv.Atoi(v)
		return n
	default:
		return 0
	}
}

func (r *RSSSource) Name() string { return r.name }
func (r *RSSSource) Type() string { return "rss" }

// 来源关键字映射：将配置的标识符映射到可能出现的各种形式
var sourceKeywordMap = map[string][]string{
	"reuters.com":   {"reuters", "reuters.com"},
	"bloomberg.com": {"bloomberg", "bloomberg.com", "bloomberg news"},
	"x.com":         {"x.com", "twitter.com", "twitter", " x ", "@"},
}

// isSourceAllowed 检查来源是否在允许列表中
func (r *RSSSource) isSourceAllowed(sourceName, sourceURL, link string) bool {
	// 合并所有来源信息用于检查
	sourceToCheck := strings.ToLower(sourceName + " " + sourceURL + " " + link)

	for _, allowedSource := range r.allowedSources {
		// 首先尝试直接匹配
		if strings.Contains(sourceToCheck, allowedSource) {
			return true
		}

		// 然后尝试关键字映射匹配
		if keywords, ok := sourceKeywordMap[allowedSource]; ok {
			for _, keyword := range keywords {
				if strings.Contains(sourceToCheck, keyword) {
					return true
				}
			}
		}
	}

	return false
}

// matchesRequiredKeywords 检查内容是否包含任一必需关键词
func (r *RSSSource) matchesRequiredKeywords(title, content string) bool {
	if len(r.requireKeywords) == 0 {
		return true // 未配置关键词则全部通过
	}

	textToCheck := strings.ToLower(title + " " + content)
	for _, keyword := range r.requireKeywords {
		if strings.Contains(textToCheck, keyword) {
			return true
		}
	}
	return false
}

type rssMedia struct {
	URL    string
	Type   string
	Medium string
}

type rssItem struct {
	Title          string
	Link           string
	Description    string
	PlainContent   string
	ContentEncoded string
	GUID           string
	PubDate        string
	Category       string
	Author         string
	Source         struct {
		Name string `xml:",chardata"`
		URL  string `xml:"url,attr"`
	}
	Enclosures      []rssMedia
	MediaContents   []rssMedia
	MediaThumbnails []rssMedia
}

func (item *rssItem) UnmarshalXML(decoder *xml.Decoder, start xml.StartElement) error {
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if end, ok := token.(xml.EndElement); ok && end.Name == start.Name {
			return nil
		}
		element, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		switch element.Name.Local {
		case "title":
			if err := decoder.DecodeElement(&item.Title, &element); err != nil {
				return err
			}
		case "link":
			if err := decoder.DecodeElement(&item.Link, &element); err != nil {
				return err
			}
		case "description":
			if err := decoder.DecodeElement(&item.Description, &element); err != nil {
				return err
			}
		case "encoded":
			if err := decoder.DecodeElement(&item.ContentEncoded, &element); err != nil {
				return err
			}
		case "guid":
			if err := decoder.DecodeElement(&item.GUID, &element); err != nil {
				return err
			}
		case "pubDate":
			if err := decoder.DecodeElement(&item.PubDate, &element); err != nil {
				return err
			}
		case "category":
			if err := decoder.DecodeElement(&item.Category, &element); err != nil {
				return err
			}
		case "author":
			if err := decoder.DecodeElement(&item.Author, &element); err != nil {
				return err
			}
		case "source":
			if err := decoder.DecodeElement(&item.Source, &element); err != nil {
				return err
			}
		case "enclosure":
			item.Enclosures = append(item.Enclosures, mediaFromAttrs(element.Attr))
			if err := decoder.Skip(); err != nil {
				return err
			}
		case "content":
			if element.Name.Space == "" && !hasAttr(element.Attr, "url") {
				if err := decoder.DecodeElement(&item.PlainContent, &element); err != nil {
					return err
				}
			} else {
				item.MediaContents = append(item.MediaContents, mediaFromAttrs(element.Attr))
				if err := decoder.Skip(); err != nil {
					return err
				}
			}
		case "thumbnail":
			item.MediaThumbnails = append(item.MediaThumbnails, mediaFromAttrs(element.Attr))
			if err := decoder.Skip(); err != nil {
				return err
			}
		default:
			if err := decoder.Skip(); err != nil {
				return err
			}
		}
	}
}

func mediaFromAttrs(attrs []xml.Attr) rssMedia {
	var media rssMedia
	for _, attr := range attrs {
		switch attr.Name.Local {
		case "url":
			media.URL = strings.TrimSpace(attr.Value)
		case "type":
			media.Type = strings.ToLower(attr.Value)
		case "medium":
			media.Medium = strings.ToLower(attr.Value)
		}
	}
	return media
}

// Fetch 抓取 RSS 数据
func (r *RSSSource) Fetch() ([]*model.Message, error) {
	return r.FetchContext(context.Background())
}

// FetchContext 抓取 RSS 数据，支持上层 ctx 级联取消并复用共享连接池。
func (r *RSSSource) FetchContext(ctx context.Context) ([]*model.Message, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", r.url, nil)
	if err != nil {
		return nil, fmt.Errorf("RSS request creation failed: %w", err)
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "application/rss+xml,application/xml;q=0.9,text/html,application/xhtml+xml;q=0.8,*/*;q=0.7")

	// 条件请求:带上上次响应的 ETag/Last-Modified,内容未变时上游返回 304 免下载。
	r.condMu.Lock()
	if r.etag != "" {
		req.Header.Set("If-None-Match", r.etag)
	}
	if r.lastModified != "" {
		req.Header.Set("If-Modified-Since", r.lastModified)
	}
	r.condMu.Unlock()

	client := r.httpClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("RSS request failed: %w", err)
	}
	defer resp.Body.Close()

	// 304 Not Modified:内容未变化,无新条目。
	if resp.StatusCode == http.StatusNotModified {
		r.condMu.Lock()
		r.notModifiedSkips++
		skips := r.notModifiedSkips
		r.condMu.Unlock()
		// Info 级别:304 是常态路径(如 fed-press 周末 96 轮/天有 95 轮 304),
		// Debug 级别会让优化不可观测。
		slog.Info("rss 304 not modified", "source", r.name, "skips", skips)
		return nil, nil
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("RSS request returned HTTP %d", resp.StatusCode)
	}

	// 记录验证器供下一轮条件请求
	r.condMu.Lock()
	if et := resp.Header.Get("ETag"); et != "" {
		r.etag = et
	}
	if lm := resp.Header.Get("Last-Modified"); lm != "" {
		r.lastModified = lm
	}
	r.condMu.Unlock()

	maxResponseBytes := r.maxResponseBytes
	if maxResponseBytes <= 0 {
		maxResponseBytes = defaultRSSMaxResponseBytes
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read RSS response failed: %w", err)
	}
	if int64(len(body)) > maxResponseBytes {
		return nil, fmt.Errorf("RSS response exceeds %d byte limit", maxResponseBytes)
	}

	var rss struct {
		Items []rssItem `xml:"channel>item"`
	}
	// CharsetReader:部分源声明非 UTF-8 编码(EIA 为 ISO-8859-1),
	// encoding/xml 裸 Unmarshal 会因 CharsetReader=nil 直接报错。
	decoder := xml.NewDecoder(bytes.NewReader(body))
	decoder.CharsetReader = charset.NewReaderLabel
	if err := decoder.Decode(&rss); err != nil {
		return nil, fmt.Errorf("parse RSS data failed: %w", err)
	}

	// 按发布时间倒序处理：源侧条数上限只是为了挡住异常大的 feed，
	// 不能因为前几条刚好是已推送过的旧条目就漏掉后面的新条目（去重在下游做，
	// 这里看不到"已推送"状态，所以上限要取宽，且必须先按时间排序）。
	sort.SliceStable(rss.Items, func(i, j int) bool {
		ti, ei := parseRSSTimeInLocation(rss.Items[i].PubDate, r.defaultLoc)
		tj, ej := parseRSSTimeInLocation(rss.Items[j].PubDate, r.defaultLoc)
		vi, vj := ei == nil && !ti.IsZero(), ej == nil && !tj.IsZero()
		if vi != vj {
			return vi // 能解析出时间的排在前面
		}
		if !vi {
			return false
		}
		return ti.After(tj)
	})

	var messages []*model.Message
	acceptedCount := 0
	for _, item := range rss.Items {
		if acceptedCount >= maxRSSItemsPerFetch {
			break
		}

		pubTime, err := parseRSSTimeInLocation(item.PubDate, r.defaultLoc)
		hasPubTime := err == nil && !pubTime.IsZero()
		if !hasPubTime {
			// 解析失败时使用当前时间
			pubTime = time.Now()
		}

		// 仅当有有效发布时间时才进行时间过滤，避免误杀
		// 使用 UTC 时间比较，避免时区问题（中国 UTC+8，美国新闻通常是 UTC/GMT）
		age := time.Now().UTC().Sub(pubTime.UTC())
		if hasPubTime && age > r.maxAge {
			slog.Debug("rss fetched", "source", r.name, "age_hours", age.Hours(), "max_age_hours", r.maxAge.Hours(), "title", item.Title)
			continue
		}

		// 处理标题和链接
		title := strings.TrimSpace(item.Title)

		// 过滤掉"No Title"或包含"[No Title]"的条目
		if strings.Contains(title, "[No Title]") || strings.Contains(strings.ToLower(title), "no title") {
			slog.Debug("rss fetched", "source", r.name, "title", title)
			continue
		}

		link := item.Link
		if r.matchesExcludedLink(link) {
			continue
		}

		// Google News: 提取原始来源信息
		sourceName := item.Source.Name
		sourceURL := item.Source.URL

		// 来源过滤（仅当配置了 allowed_sources 时生效）
		if len(r.allowedSources) > 0 {
			allowed := r.isSourceAllowed(sourceName, sourceURL, link)
			if !allowed {
				slog.Debug("rss fetched", "source", r.name, "sourcename", sourceName, "title", title)
				continue
			}
		}

		// BWE 源特殊处理
		if strings.Contains(r.url, "bwe-ws.com") || strings.Contains(r.url, "ch2rss.fflow.net") {
			title, link = extractBWEContent(title, link)
		}

		// 处理 content，清理并去重
		cleanTitle := htmlToPlainText(title)
		rawContent := pickLongestContent(item.ContentEncoded, item.PlainContent, item.Description)
		cleanContent := htmlToPlainText(rawContent)
		if r.formatBullets {
			// 分点源需要保留 <li>/<p> 边界，否则列表会粘成一整段。
			cleanContent = htmlToPlainTextWithBreaks(rawContent)
		}
		if strings.Contains(r.url, "investinglive.com") || strings.Contains(r.url, "forexlive.com") {
			cleanContent = stripWireFooter(cleanContent)
		}
		// Google News 的 description 通常包含来源信息，提取有用内容
		if r.isGoogleNews {
			cleanContent = extractGoogleNewsContent(cleanContent, cleanTitle)
		}

		imageURLs, videoURL := extractRSSMedia(item)
		if r.excludeVideoOnly && videoURL != "" && !hasMeaningfulBody(cleanContent) {
			continue
		}
		if r.excludeReposts && isRepost(cleanTitle, cleanContent) {
			continue
		}
		if r.matchesExcludedKeywords(cleanTitle, cleanContent) {
			continue
		}

		// 关键词过滤（仅当配置了 require_keywords 时生效）
		if !r.matchesRequiredKeywords(cleanTitle, cleanContent) {
			slog.Debug("rss fetched", "source", r.name, "cleantitle", cleanTitle)
			continue
		}

		// ID 回退链：GUID -> Link -> Title+发布时间
		// 部分源（ch2rss.fflow.net、rss-public.bwe-ws.com）不提供 <guid>，
		// 若直接对空字符串哈希会导致所有条目落到同一 ID，被去重误杀。
		// 在抓取链接正文/图片前先算 ID 并检查跨轮 seen 缓存，避免重复拉取与写放大。
		idBasis := item.GUID
		if idBasis == "" {
			idBasis = link
		}
		if idBasis == "" {
			idBasis = item.Title + item.PubDate
		}
		msgID := hashString(idBasis)
		if r.isSeen(msgID, time.Now()) {
			continue
		}

		if r.fetchLinkedBody {
			if linkedBody, err := r.fetchLinkedArticleBody(link); err == nil && linkedBody != "" {
				if r.linkedBodyAppend && cleanContent != "" {
					cleanContent = cleanContent + "\n\n── AI 分析 ──\n" + linkedBody
				} else {
					cleanContent = linkedBody
				}
			} else if err != nil {
				slog.Debug("rss linked body fallback", "source", r.name, "link", link, "error", err)
			}
		}

		if r.formatBullets {
			cleanContent = formatBulletContent(cleanContent, r.bulletMinRunes)
		}

		imageURL := ""
		if len(imageURLs) > 0 {
			imageURL = imageURLs[0]
		}

		msg := &model.Message{
			Type:       model.TypeNews,
			ID:         msgID,
			Title:      cleanTitle,
			Content:    cleanContent,
			Link:       link,
			ImageURL:   imageURL,
			ImageURLs:  imageURLs,
			VideoURL:   videoURL,
			CreateTime: pubTime,
			FetchTime:  time.Now(),
			Source:     r.name,
			SourceType: "rss",
			Tags:       r.tags,
		}

		// 确定来源显示名称（优先使用 RSS source 字段）
		displaySource := determineDisplaySource(r.url, item.Author)
		if sourceName != "" {
			displaySource = sourceName
		}
		msg.SetMetadata("display_source", displaySource)
		if sourceURL != "" {
			msg.SetMetadata("source_url", sourceURL)
		}

		messages = append(messages, msg)
		acceptedCount++
	}

	images := 0
	if r.sendImages && len(messages) > 0 {
		r.resolveImages(messages)
		for _, msg := range messages {
			if msg.ImageURL != "" {
				images++
			}
		}
	}

	if len(messages) > 0 {
		r.markSeenBatch(messages, time.Now())
	}

	slog.Info("rss fetched", "source", r.name, "len_messages", len(messages), "images", images)
	return messages, nil
}

const rssSeenCacheMaxEntries = 2000

func (r *RSSSource) seenTTL() time.Duration {
	if r.maxAge > 6*time.Hour {
		return r.maxAge + time.Hour
	}
	return 6 * time.Hour
}

func (r *RSSSource) isSeen(id string, now time.Time) bool {
	if id == "" {
		return false
	}
	r.seenMu.Lock()
	defer r.seenMu.Unlock()
	if r.seenIDs == nil {
		return false
	}
	exp, ok := r.seenIDs[id]
	if !ok {
		return false
	}
	if now.After(exp) {
		delete(r.seenIDs, id)
		return false
	}
	return true
}

func (r *RSSSource) markSeenBatch(messages []*model.Message, now time.Time) {
	r.seenMu.Lock()
	defer r.seenMu.Unlock()
	if r.seenIDs == nil {
		return
	}
	exp := now.Add(r.seenTTL())
	for _, msg := range messages {
		if msg != nil && msg.ID != "" {
			r.seenIDs[msg.ID] = exp
		}
	}
	if len(r.seenIDs) <= rssSeenCacheMaxEntries {
		return
	}
	for k, v := range r.seenIDs {
		if now.After(v) {
			delete(r.seenIDs, k)
		}
	}
	for len(r.seenIDs) > rssSeenCacheMaxEntries {
		var oldestKey string
		var oldestExp time.Time
		for k, v := range r.seenIDs {
			if oldestKey == "" || v.Before(oldestExp) {
				oldestKey, oldestExp = k, v
			}
		}
		if oldestKey == "" {
			break
		}
		delete(r.seenIDs, oldestKey)
	}
}

func (r *RSSSource) matchesExcludedLink(link string) bool {
	lower := strings.ToLower(link)
	for _, pattern := range r.excludeLinkPatterns {
		if strings.Contains(lower, pattern) {
			return true
		}
	}
	return false
}

func (r *RSSSource) matchesExcludedKeywords(title, content string) bool {
	text := strings.ToLower(title + " " + content)
	for _, keyword := range r.excludeKeywords {
		if strings.Contains(text, keyword) {
			return true
		}
	}
	return false
}

var repostPrefix = regexp.MustCompile(`(?i)^\s*(?:rt\s+@\w+\s*:|repost(?:ed)?\s+(?:from|by)\b|shared\s+from\s+@\w+)`)

func isRepost(title, content string) bool {
	return repostPrefix.MatchString(title) || repostPrefix.MatchString(content)
}

// determineDisplaySource 确定显示来源
func determineDisplaySource(url, author string) string {
	switch {
	case strings.Contains(url, "panewslab.com"):
		return "PANews"
	case strings.Contains(url, "trumpstruth.org"):
		return "Trump Truth Social"
	case strings.Contains(url, "trump.fm"):
		return "Trump真实社交"
	case strings.Contains(url, "rss-public.bwe-ws.com"):
		return "BWEnews"
	case strings.Contains(url, "federalreserve.gov"):
		return "Federal Reserve"
	case strings.Contains(url, "ecb.europa.eu"):
		return "ECB"
	case strings.Contains(url, "boj.or.jp"):
		return "Bank of Japan"
	case strings.Contains(url, "dj.com"):
		return "WSJ"
	case strings.Contains(url, "rsshub.app/twitter"):
		return fmt.Sprintf("Twitter - %s", author)
	case strings.Contains(url, "WatcherGuru"):
		return "WatcherGuru"
	case strings.Contains(url, "EQNtradfi"):
		return "EQN TradFi"
	case strings.Contains(url, "bloomberg.com/feeds/markets"):
		return "Bloomberg 市场"
	case strings.Contains(url, "bloomberg.com/feeds/economics"):
		return "Bloomberg 经济"
	case strings.Contains(url, "bloomberg.com/feeds/technology"):
		return "Bloomberg 科技"
	case strings.Contains(url, "bloomberg.com/feeds"):
		return "Bloomberg"
	case strings.Contains(url, "stats.gov.cn"):
		return "国家统计局"
	case strings.Contains(url, "chinanews.com.cn"):
		return "中国政策/财经"
	case strings.Contains(url, "investinglive.com"):
		return "ForexLive"
	case strings.Contains(url, "news.google.com"):
		return "Google News"
	default:
		return "RSS"
	}
}

// parseRSSTime 解析多种常见的RSS时间格式（无时区字段默认按 UTC）
func parseRSSTime(dateStr string) (time.Time, error) {
	return parseRSSTimeInLocation(dateStr, time.UTC)
}

// parseRSSTimeInLocation 解析 RSS 时间；带时区偏移的格式按原时区解析，
// 无时区格式（如 stats.gov.cn 的 "2006-01-02 15:04:05"）按 loc 解析（nil 时回退 UTC）。
func parseRSSTimeInLocation(dateStr string, loc *time.Location) (time.Time, error) {
	if loc == nil {
		loc = time.UTC
	}
	zonedFormats := []string{
		time.RFC1123Z,                    // "Mon, 02 Jan 2006 15:04:05 -0700"
		time.RFC1123,                     // "Mon, 02 Jan 2006 15:04:05 MST"
		time.RFC822Z,                     // "02 Jan 06 15:04 -0700"
		time.RFC822,                      // "02 Jan 06 15:04 MST"
		time.RFC3339,                     // "2006-01-02T15:04:05Z07:00"
		"2006-01-02T15:04:05Z",           // ISO 8601 UTC
		"2006-01-02T15:04:05-07:00",      // ISO 8601 with timezone
		"Mon, 2 Jan 2006 15:04:05 -0700", // RFC1123Z 变体(单数日期)
		"Mon, 2 Jan 2006 15:04:05 MST",   // RFC1123 变体(单数日期)
	}
	naiveFormats := []string{
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
	}

	dateStr = strings.TrimSpace(dateStr)
	for _, format := range zonedFormats {
		if t, err := time.Parse(format, dateStr); err == nil {
			return t, nil
		}
	}
	for _, format := range naiveFormats {
		if t, err := time.ParseInLocation(format, dateStr, loc); err == nil {
			return t, nil
		}
	}

	return time.Time{}, fmt.Errorf("unable to parse date: %s", dateStr)
}

// hashString 生成字符串的哈希值
func hashString(s string) string {
	h := sha256.Sum256([]byte(s))
	return fmt.Sprintf("%x", h[:8]) // 使用前8字节作为ID
}
