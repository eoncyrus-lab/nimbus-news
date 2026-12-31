package source

import (
	"context"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Ricaardo/nimbus-os/news/internal/model"
	xhtml "golang.org/x/net/html"
)

const (
	imageFetchWorkers    = 5
	imageFetchTimeout    = 15 * time.Second
	imagePageMaxBytes    = 1 << 20
	imageCacheTTL        = 6 * time.Hour
	imageCacheMaxEntries = 2000
)

type imageCacheEntry struct {
	url     string
	expires time.Time
}

var (
	telegramPostIDPattern    = regexp.MustCompile(`^\d+$`)
	telegramPostBlockPattern = regexp.MustCompile(`data-post="([^"/]+)/(\d+)"`)
	telegramPhotoPattern     = regexp.MustCompile(`tgme_widget_message_photo_wrap[^>]*background-image:url\(['"]?([^'")]+)`)
	telegramVideoPattern     = regexp.MustCompile(`tgme_widget_message_video_thumb[^>]*background-image:url\(['"]?([^'")]+)`)
)

func extractRSSMedia(item rssItem) ([]string, string) {
	var images []string
	videoURL := ""
	seen := make(map[string]struct{})
	addImage := func(media rssMedia, enclosure bool) {
		if media.URL == "" || !isImageMedia(media, enclosure) {
			return
		}
		if _, ok := seen[media.URL]; ok {
			return
		}
		seen[media.URL] = struct{}{}
		images = append(images, media.URL)
	}
	addVideo := func(media rssMedia) {
		if videoURL == "" && media.URL != "" && isVideoMedia(media) {
			videoURL = media.URL
		}
	}
	for _, media := range item.Enclosures {
		addImage(media, true)
		addVideo(media)
	}
	for _, media := range item.MediaContents {
		addImage(media, false)
		addVideo(media)
	}
	for _, media := range item.MediaThumbnails {
		addImage(media, false)
	}
	return images, videoURL
}

func isImageMedia(media rssMedia, enclosure bool) bool {
	if strings.HasPrefix(media.Type, "audio/") || strings.HasPrefix(media.Type, "video/") ||
		media.Medium == "audio" || media.Medium == "video" {
		return false
	}
	if strings.HasPrefix(media.Type, "image/") || media.Medium == "image" {
		return true
	}
	ext := strings.ToLower(filepath.Ext(mediaURLPath(media.URL)))
	switch ext {
	case ".mp3", ".m4a", ".aac", ".wav", ".ogg", ".opus", ".mp4", ".mov", ".webm", ".m3u8":
		return false
	case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".avif":
		return true
	}
	return enclosure && media.Type == "" && media.Medium == ""
}

func isVideoMedia(media rssMedia) bool {
	if strings.HasPrefix(media.Type, "video/") || media.Medium == "video" {
		return true
	}
	switch strings.ToLower(filepath.Ext(mediaURLPath(media.URL))) {
	case ".mp4", ".mov", ".webm", ".m3u8":
		return true
	default:
		return false
	}
}

func mediaURLPath(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	return parsed.Path
}

// resolveImages 为 send_images 源补齐首图。
//
// Telegram 频道的单帖页面是"在 App 中打开"的极简页：只有 og:image，纯文字帖拿到的
// 也是频道头像，页面里没有任何媒体块。媒体信息只存在于 t.me/s/<channel> 预览页的
// 帖子块中，所以按频道抓一次预览页，再按 post id 匹配；非 Telegram 链接才逐条取
// og:image。
func (r *RSSSource) resolveImages(messages []*model.Message) {
	// 只推首图：feed 自身带多张图时同样截断。
	for _, msg := range messages {
		if len(msg.ImageURLs) > 1 {
			msg.ImageURLs = msg.ImageURLs[:1]
		}
		if msg.ImageURL == "" && len(msg.ImageURLs) > 0 {
			msg.ImageURL = msg.ImageURLs[0]
		}
	}

	byChannel := make(map[string][]*model.Message)
	var pending []*model.Message
	for _, msg := range messages {
		if msg.ImageURL != "" || msg.Link == "" {
			continue
		}
		if channel, _, ok := parseTelegramPostLink(msg.Link); ok {
			byChannel[channel] = append(byChannel[channel], msg)
			continue
		}
		if cached, ok := r.cachedImage(msg.Link); ok {
			applyResolvedImage(msg, cached)
			continue
		}
		pending = append(pending, msg)
	}

	var wg sync.WaitGroup
	for channel, msgs := range byChannel {
		wg.Add(1)
		go func(channel string, msgs []*model.Message) {
			defer wg.Done()
			images := r.fetchTelegramChannelImages(channel)
			for _, msg := range msgs {
				if _, id, ok := parseTelegramPostLink(msg.Link); ok {
					applyResolvedImage(msg, images[channel+"/"+id])
				}
			}
		}(channel, msgs)
	}

	sem := make(chan struct{}, imageFetchWorkers)
	for _, msg := range pending {
		wg.Add(1)
		go func(msg *model.Message) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			image := r.fetchLinkImage(msg.Link)
			r.storeImage(msg.Link, image)
			applyResolvedImage(msg, image)
		}(msg)
	}
	wg.Wait()
}

func applyResolvedImage(msg *model.Message, imageURL string) {
	if imageURL == "" {
		return
	}
	msg.ImageURL = imageURL
	msg.ImageURLs = []string{imageURL}
}

// parseTelegramPostLink 解析 https://t.me/<channel>/<id>，返回小写频道名与帖子 id。
func parseTelegramPostLink(link string) (channel, postID string, ok bool) {
	parsed, err := url.Parse(link)
	if err != nil {
		return "", "", false
	}
	host := strings.ToLower(parsed.Hostname())
	if host != "t.me" && host != "www.t.me" && host != "telegram.me" && host != "www.telegram.me" {
		return "", "", false
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(parts) < 2 || !telegramPostIDPattern.MatchString(parts[1]) {
		return "", "", false
	}
	return strings.ToLower(parts[0]), parts[1], true
}

// parseTelegramPreviewImages 从 t.me/s/<channel> 页面提取每个帖子的媒体图。
// 纯文字帖没有 photo/video 块，不会出现在结果里。
func parseTelegramPreviewImages(page string) map[string]string {
	matches := telegramPostBlockPattern.FindAllStringSubmatchIndex(page, -1)
	images := make(map[string]string, len(matches))
	for i, match := range matches {
		channel := strings.ToLower(page[match[2]:match[3]])
		key := channel + "/" + page[match[4]:match[5]]
		end := len(page)
		if i+1 < len(matches) {
			end = matches[i+1][0]
		}
		block := page[match[1]:end]
		if photo := telegramPhotoPattern.FindStringSubmatch(block); len(photo) == 2 {
			images[key] = html.UnescapeString(photo[1])
			continue
		}
		if video := telegramVideoPattern.FindStringSubmatch(block); len(video) == 2 {
			images[key] = html.UnescapeString(video[1])
		}
	}
	return images
}

func (r *RSSSource) fetchTelegramChannelImages(channel string) map[string]string {
	page, err := r.fetchPageBody("https://t.me/s/" + url.PathEscape(channel))
	if err != nil {
		slog.Debug("rss telegram preview fetch failed", "source", r.name, "channel", channel, "error", err)
		return nil
	}
	return parseTelegramPreviewImages(page)
}

func (r *RSSSource) fetchLinkImage(link string) string {
	page, err := r.fetchPageBody(link)
	if err != nil {
		return ""
	}
	image := extractOGImage(page)
	if !validImageURL(image) {
		return ""
	}
	return image
}

func (r *RSSSource) fetchPageBody(rawURL string) (string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	if parsed.Scheme != "https" || isPrivateImageHost(parsed.Hostname()) {
		return "", fmt.Errorf("image page URL is not allowed")
	}

	ctx, cancel := context.WithTimeout(context.Background(), imageFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0 Safari/537.36")

	client := &http.Client{
		Timeout: imageFetchTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("too many image page redirects")
			}
			if req.URL.Scheme != "https" || isPrivateImageHost(req.URL.Hostname()) {
				return fmt.Errorf("image page redirect target is not allowed")
			}
			return nil
		},
	}
	if r.httpClient != nil {
		client.Transport = r.httpClient.Transport
		client.Jar = r.httpClient.Jar
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return "", fmt.Errorf("image page returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, imagePageMaxBytes))
	if err != nil {
		return "", err
	}
	return string(body), nil
}

// extractOGImage 取页面第一个 og:image / twitter:image。
func extractOGImage(page string) string {
	tokenizer := xhtml.NewTokenizer(strings.NewReader(page))
	for {
		switch tokenizer.Next() {
		case xhtml.ErrorToken:
			return ""
		case xhtml.StartTagToken, xhtml.SelfClosingTagToken:
			name, hasAttr := tokenizer.TagName()
			if string(name) != "meta" || !hasAttr {
				continue
			}
			var property, content string
			for {
				key, value, more := tokenizer.TagAttr()
				switch strings.ToLower(string(key)) {
				case "property", "name":
					property = strings.ToLower(string(value))
				case "content":
					content = string(value)
				}
				if !more {
					break
				}
			}
			if content != "" && (property == "og:image" || property == "twitter:image") {
				return content
			}
		}
	}
}

// validImageURL 仅接受 HTTPS 且非私网/保留地址：WeChat 只支持 HTTPS，同时避免
// feed 内容把服务端引向内网。
func validImageURL(rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" {
		return false
	}
	return !isPrivateImageHost(parsed.Hostname())
}

func isPrivateImageHost(host string) bool {
	host = strings.Trim(host, "[]")
	lower := strings.ToLower(host)
	if lower == "" || lower == "localhost" || strings.HasSuffix(lower, ".local") {
		return true
	}
	ip := net.ParseIP(lower)
	if ip == nil {
		return false
	}
	return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()
}

func (r *RSSSource) cachedImage(link string) (string, bool) {
	r.imageMu.Lock()
	defer r.imageMu.Unlock()
	entry, ok := r.imageCache[link]
	if !ok {
		return "", false
	}
	if time.Now().After(entry.expires) {
		delete(r.imageCache, link)
		return "", false
	}
	return entry.url, true
}

func (r *RSSSource) storeImage(link, imageURL string) {
	r.imageMu.Lock()
	defer r.imageMu.Unlock()
	if r.imageCache == nil {
		r.imageCache = make(map[string]imageCacheEntry)
	}
	if len(r.imageCache) >= imageCacheMaxEntries {
		now := time.Now()
		for key, entry := range r.imageCache {
			if now.After(entry.expires) {
				delete(r.imageCache, key)
			}
		}
		if len(r.imageCache) >= imageCacheMaxEntries {
			r.imageCache = make(map[string]imageCacheEntry)
		}
	}
	r.imageCache[link] = imageCacheEntry{url: imageURL, expires: time.Now().Add(imageCacheTTL)}
}
