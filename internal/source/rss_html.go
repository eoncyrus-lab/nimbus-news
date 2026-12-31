package source

import (
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	xhtml "golang.org/x/net/html"
)

var (
	htmlBoundaryRe    = regexp.MustCompile(`(?i)</?(?:br|p|div|li|h[1-6]|tr|td|blockquote)\b[^>]*>`)
	htmlTagRe         = regexp.MustCompile(`<[^>]*>`)
	urlStripRe        = regexp.MustCompile(`https?://\S+`)
	bweSourceSuffixRe = regexp.MustCompile(`\s*source:\s*(https?://[^\s<]+)\s*$`)
	bweBrRe           = regexp.MustCompile(`(?i)<br\s*/?>|\r\n|\r|\n`)
	bweAutoMatchRe    = regexp.MustCompile(`(?i)\(Auto match could be wrong, 自动匹配可能不准确\)`)
)

func hasMeaningfulBody(content string) bool {
	content = strings.TrimSpace(content)
	if content == "" {
		return false
	}
	lower := strings.ToLower(content)
	if lower == "video" || lower == "watch video" || lower == "watch now" {
		return false
	}
	withoutURLs := urlStripRe.ReplaceAllString(content, "")
	return len([]rune(strings.TrimSpace(withoutURLs))) >= 12
}

func (r *RSSSource) fetchLinkedArticleBody(rawURL string) (string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	if parsed.Scheme != "https" || !r.isLinkedBodyHostAllowed(parsed.Hostname()) {
		return "", fmt.Errorf("linked body URL is not allowlisted")
	}

	baseClient := r.httpClient
	client := &http.Client{Timeout: 5 * time.Second}
	if baseClient != nil {
		client.Transport = baseClient.Transport
		client.Jar = baseClient.Jar
	}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" || !r.isLinkedBodyHostAllowed(req.URL.Hostname()) {
			return fmt.Errorf("linked body redirect left allowlist")
		}
		if len(via) >= 5 {
			return fmt.Errorf("too many linked body redirects")
		}
		return nil
	}

	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("linked body returned HTTP %d", resp.StatusCode)
	}

	const maxBodyBytes = 512 << 10
	doc, err := xhtml.Parse(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		return "", err
	}
	body := extractOfficialArticleText(doc)
	if body == "" {
		return "", fmt.Errorf("official article body not found")
	}
	return truncateRunes(body, r.linkedBodyMaxChars), nil
}

func (r *RSSSource) isLinkedBodyHostAllowed(host string) bool {
	_, ok := r.linkedBodyHosts[strings.ToLower(host)]
	return ok
}

// extractOfficialArticleText 优先提取 Fed 官方正文栏（#article > col-md-8），
// 仅在未命中特定正文栏时才回退通用文章容器（避免外层 #content 把面包屑与侧栏一并吞入）。
func extractOfficialArticleText(doc *xhtml.Node) string {
	var bestSpecific, bestFallback string
	var visit func(*xhtml.Node)
	visit = func(node *xhtml.Node) {
		if node.Type == xhtml.ElementNode && hasHTMLAttr(node, "id", "article") {
			for child := node.FirstChild; child != nil; child = child.NextSibling {
				if isFedArticleBodyColumn(child) {
					text := htmlNodeText(child)
					if len([]rune(text)) > len([]rune(bestSpecific)) {
						bestSpecific = text
					}
				}
			}
		}
		if node.Type == xhtml.ElementNode && isArticleContainer(node) {
			text := htmlNodeText(node)
			if len([]rune(text)) > len([]rune(bestFallback)) {
				bestFallback = text
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			visit(child)
		}
	}
	visit(doc)
	if bestSpecific != "" {
		return bestSpecific
	}
	return bestFallback
}

func isArticleContainer(node *xhtml.Node) bool {
	if node.Data == "article" {
		return true
	}
	for _, attr := range node.Attr {
		value := strings.ToLower(attr.Val)
		if attr.Key == "id" && (value == "article-content" || value == "content") {
			return true
		}
		if attr.Key == "class" && (strings.Contains(value, "article-content") || strings.Contains(value, "article__content")) {
			return true
		}
	}
	return false
}

func hasHTMLAttr(node *xhtml.Node, key, value string) bool {
	for _, attr := range node.Attr {
		if attr.Key == key && strings.EqualFold(attr.Val, value) {
			return true
		}
	}
	return false
}

func isFedArticleBodyColumn(node *xhtml.Node) bool {
	if node.Type != xhtml.ElementNode || node.Data != "div" {
		return false
	}
	for _, attr := range node.Attr {
		if attr.Key != "class" {
			continue
		}
		class := strings.ToLower(attr.Val)
		return strings.Contains(class, "col-xs-12") &&
			strings.Contains(class, "col-sm-8") &&
			strings.Contains(class, "col-md-8") &&
			!strings.Contains(class, "heading")
	}
	return false
}

func htmlNodeText(root *xhtml.Node) string {
	var builder strings.Builder
	var walk func(*xhtml.Node)
	walk = func(node *xhtml.Node) {
		if node.Type == xhtml.ElementNode {
			switch node.Data {
			case "script", "noscript", "style", "nav", "header", "footer", "aside", "form", "svg":
				return
			case "br", "p", "div", "li", "h1", "h2", "h3", "h4":
				builder.WriteByte(' ')
			}
		}
		if node.Type == xhtml.TextNode {
			builder.WriteString(node.Data)
			builder.WriteByte(' ')
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(root)
	return collapseWhitespace(html.UnescapeString(builder.String()))
}

func truncateRunes(value string, max int) string {
	runes := []rune(value)
	if max <= 0 || len(runes) <= max {
		return value
	}
	return strings.TrimSpace(string(runes[:max]))
}

// extractBWEContent 处理 BWE 源内容
func extractBWEContent(title, link string) (string, string) {
	cleaned := bweBrRe.ReplaceAllString(title, "\n")
	cleaned = bweAutoMatchRe.ReplaceAllString(cleaned, "")

	matches := bweSourceSuffixRe.FindStringSubmatch(cleaned)
	if len(matches) == 2 {
		link = matches[1]
		cleaned = strings.TrimSpace(bweSourceSuffixRe.ReplaceAllString(cleaned, ""))
	}

	lines := strings.Split(cleaned, "\n")
	var resultLines []string
	for _, l := range lines {
		trimmed := strings.TrimSpace(l)
		if trimmed != "" {
			resultLines = append(resultLines, trimmed)
		}
	}
	return strings.Join(resultLines, "\n"), link
}

// extractGoogleNewsContent 提取 Google News RSS 中的有用内容
func extractGoogleNewsContent(content, title string) string {
	if content == "" {
		return ""
	}
	cleaned := strings.TrimSpace(content)
	if cleaned == title || strings.HasPrefix(cleaned, title) {
		return ""
	}
	if idx := strings.LastIndex(cleaned, " - "); idx > 0 {
		potentialSummary := strings.TrimSpace(cleaned[:idx])
		if potentialSummary != title && !strings.HasPrefix(potentialSummary, title) && len(potentialSummary) > 20 {
			return potentialSummary
		}
	}
	if len(cleaned) > 50 && !strings.Contains(title, cleaned) && !strings.Contains(cleaned, title) {
		return cleaned
	}
	return ""
}

// htmlToPlainText 将 HTML 转换为纯文本
func htmlToPlainText(s string) string {
	s = htmlBoundaryRe.ReplaceAllString(s, " ")
	s = htmlTagRe.ReplaceAllString(s, " ")
	return collapseWhitespace(html.UnescapeString(s))
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// htmlToPlainTextWithBreaks 保留段落/列表边界（每条 <li> 一行），供分点格式化使用。
func htmlToPlainTextWithBreaks(s string) string {
	s = htmlBoundaryRe.ReplaceAllString(s, "\n")
	s = htmlTagRe.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	var lines []string
	for _, line := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		if trimmed := strings.Join(strings.Fields(line), " "); trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	return strings.Join(lines, "\n")
}

func hasAttr(attrs []xml.Attr, local string) bool {
	for _, attr := range attrs {
		if strings.EqualFold(attr.Name.Local, local) && strings.TrimSpace(attr.Value) != "" {
			return true
		}
	}
	return false
}

func pickLongestContent(candidates ...string) string {
	best := ""
	bestLen := 0
	for _, c := range candidates {
		trimmed := strings.TrimSpace(c)
		if trimmed == "" {
			continue
		}
		if n := len([]rune(trimmed)); n > bestLen {
			best = c
			bestLen = n
		}
	}
	return best
}
