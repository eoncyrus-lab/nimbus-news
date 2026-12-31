package source

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	xhtml "golang.org/x/net/html"
)

// TestRSSMessageIDFallback 验证无 <guid> 时 ID 回退到 Link，避免所有条目落到同一哈希
// (根因：ch2rss.fflow.net、rss-public.bwe-ws.com 等源不提供 <guid>，
// 直接对空字符串哈希会导致所有条目落到同一 ID，被去重误杀)
func TestRSSMessageIDFallback(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC1123Z)
	feed := `<?xml version="1.0"?>
<rss><channel>
<item><title>Story A</title><link>https://example.com/a</link><pubDate>` + now + `</pubDate></item>
<item><title>Story B</title><link>https://example.com/b</link><pubDate>` + now + `</pubDate></item>
<item><title>Story A dup</title><link>https://example.com/a</link><pubDate>` + now + `</pubDate></item>
</channel></rss>`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(feed))
	}))
	defer srv.Close()

	src := &RSSSource{name: "test-rss", url: srv.URL, maxAge: 24 * time.Hour}
	msgs, err := src.Fetch()
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if len(msgs) != 3 {
		t.Fatalf("expected 3 messages, got %d", len(msgs))
	}

	idA, idB, idADup := msgs[0].ID, msgs[1].ID, msgs[2].ID
	if idA == idB {
		t.Errorf("items with different links but empty GUID should get different IDs, got same: %s", idA)
	}
	if idA != idADup {
		t.Errorf("items with same link should get same ID, got %s vs %s", idA, idADup)
	}
}

// TestRSS304NotModified 验证条件请求:第二次 Fetch 带 If-None-Match,
// 上游 304 时返回空且不解析 body(省流量)。
func TestRSS304NotModified(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC1123Z)
	feed := `<?xml version="1.0"?>
<rss><channel>
<item><title>Story A</title><link>https://example.com/a</link><pubDate>` + now + `</pubDate></item>
</channel></rss>`

	var requests int
	var gotIfNoneMatch bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Header.Get("If-None-Match") != "" {
			gotIfNoneMatch = true
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"abc123"`)
		w.Write([]byte(feed))
	}))
	defer srv.Close()

	src := &RSSSource{name: "test-rss", url: srv.URL, maxAge: 24 * time.Hour}

	// 第一次:全量抓取,保存 ETag
	msgs, err := src.Fetch()
	if err != nil {
		t.Fatalf("first Fetch() error = %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("first fetch expected 1 message, got %d", len(msgs))
	}
	if gotIfNoneMatch {
		t.Fatal("first request should not carry If-None-Match")
	}

	// 第二次:带 If-None-Match,上游 304 → 0 条
	msgs, err = src.Fetch()
	if err != nil {
		t.Fatalf("second Fetch() error = %v", err)
	}
	if len(msgs) != 0 {
		t.Fatalf("304 fetch expected 0 messages, got %d", len(msgs))
	}
	if !gotIfNoneMatch {
		t.Fatal("second request should carry If-None-Match")
	}
	if requests != 2 {
		t.Fatalf("requests = %d, want 2", requests)
	}
	if src.notModifiedSkips != 1 {
		t.Fatalf("notModifiedSkips = %d, want 1", src.notModifiedSkips)
	}
}

// TestRSSLastModifiedFallback 上游只给 Last-Modified 不给 ETag 时同样生效。
func TestRSSLastModifiedFallback(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC1123Z)
	feed := `<?xml version="1.0"?>
<rss><channel>
<item><title>Story A</title><link>https://example.com/a</link><pubDate>` + now + `</pubDate></item>
</channel></rss>`

	var gotIfModifiedSince bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-Modified-Since") != "" {
			gotIfModifiedSince = true
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Last-Modified", "Mon, 02 Aug 2026 00:00:00 GMT")
		w.Write([]byte(feed))
	}))
	defer srv.Close()

	src := &RSSSource{name: "test-rss", url: srv.URL, maxAge: 24 * time.Hour}
	if _, err := src.Fetch(); err != nil {
		t.Fatalf("first Fetch() error = %v", err)
	}
	msgs, err := src.Fetch()
	if err != nil {
		t.Fatalf("second Fetch() error = %v", err)
	}
	if len(msgs) != 0 {
		t.Fatalf("304 fetch expected 0 messages, got %d", len(msgs))
	}
	if !gotIfModifiedSince {
		t.Fatal("second request should carry If-Modified-Since")
	}
}

// TestRSSSeenIDDedupAcrossFetches 验证跨轮抓取同一批条目时不重复吐出（消除伪重复与写放大）。
func TestRSSSeenIDDedupAcrossFetches(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC1123Z)
	feed := `<?xml version="1.0"?>
<rss><channel>
<item><title>Story A</title><link>https://example.com/a</link><pubDate>` + now + `</pubDate></item>
<item><title>Story B</title><link>https://example.com/b</link><pubDate>` + now + `</pubDate></item>
</channel></rss>`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(feed))
	}))
	defer srv.Close()

	raw, err := NewRSSSource(Config{Name: "test-rss", Type: "rss", URL: srv.URL, Options: map[string]interface{}{"max_age_hours": 4}})
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := raw.Fetch()
	if err != nil {
		t.Fatalf("first Fetch() error = %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("first fetch expected 2 messages, got %d", len(msgs))
	}
	// 第二次上游无 304 返回同样 XML，跨轮 seen 缓存应直接跳过旧条目。
	msgs, err = raw.Fetch()
	if err != nil {
		t.Fatalf("second Fetch() error = %v", err)
	}
	if len(msgs) != 0 {
		t.Fatalf("second fetch expected 0 duplicate messages, got %d", len(msgs))
	}
}

func TestParseRSSTimeInLocation(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	got, err := parseRSSTimeInLocation("2026-12-31 09:30:01", shanghai)
	if err != nil {
		t.Fatalf("parseRSSTimeInLocation error = %v", err)
	}
	want := time.Date(2026, 12, 31, 9, 30, 1, 0, shanghai)
	if !got.Equal(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	// 带时区偏移的格式应保留原时区，不受 defaultLoc 覆盖。
	zoned, err := parseRSSTimeInLocation("Thu, 31 Dec 2026 01:30:01 GMT", shanghai)
	if err != nil {
		t.Fatalf("zoned parse error = %v", err)
	}
	if !zoned.Equal(want) {
		t.Fatalf("zoned got %v, want %v", zoned, want)
	}
}

func TestExtractOfficialArticleTextSkipsNoscriptAndPrefersFedBody(t *testing.T) {
	raw := `<html><body>
<div id="content">
  <div class="breadcrumb">Home News &amp; Events Press Releases</div>
  <noscript><div class="js-disabled">Please enable JavaScript</div></noscript>
  <div id="article">
    <div class="col-xs-12 col-sm-8 col-md-8 heading">Heading</div>
    <div class="col-xs-12 col-sm-8 col-md-8"><p>The Federal Reserve released the minutes of the FOMC meeting.</p></div>
  </div>
</div>
</body></html>`
	doc, err := xhtml.Parse(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	got := extractOfficialArticleText(doc)
	if strings.Contains(got, "JavaScript") || strings.Contains(got, "Home News") {
		t.Fatalf("unexpected chrome/noscript leaked into body: %q", got)
	}
	if !strings.Contains(got, "The Federal Reserve released the minutes") {
		t.Fatalf("missing article body: %q", got)
	}
}

func TestRSSPlainContentPreferredOverTruncatedDescription(t *testing.T) {
	now := time.Now().UTC().Format("2006-01-02 15:04:05")
	feed := `<?xml version="1.0"?>
<rss xmlns:media="http://search.yahoo.com/mrss/"><channel>
<item>
  <title><![CDATA[2026年12月中国采购经理指数运行情况]]></title>
  <link>https://www.stats.gov.cn/sj/zxfb/202612/t20261231_1966220.html</link>
  <pubDate>` + now + `</pubDate>
  <description><![CDATA[12月份，制造业PMI为49.5%，中、小型企业分别为...]]></description>
  <content><![CDATA[12月份，制造业PMI为49.5%，生产指数为51.2%，新订单指数为49.3%，非制造业PMI为50.0%，综合PMI为50.4%。]]></content>
  <media:content url="https://example.com/chart.png" type="image/png" />
</item>
</channel></rss>`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(feed))
	}))
	defer srv.Close()

	src := &RSSSource{name: "cn-nbs", url: srv.URL, maxAge: 24 * time.Hour, defaultLoc: time.UTC}
	msgs, err := src.Fetch()
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}
	if !strings.Contains(msgs[0].Content, "综合PMI为50.4%") {
		t.Fatalf("expected full plain <content> body, got %q", msgs[0].Content)
	}
	if strings.Contains(msgs[0].Content, "...") {
		t.Fatalf("should not keep truncated description, got %q", msgs[0].Content)
	}
}
