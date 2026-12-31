package discord

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/Ricaardo/nimbus-os/news/internal/channel"
	"github.com/Ricaardo/nimbus-os/news/internal/model"
)

func init() {
	channel.Register("discord", NewDiscordChannel)
}

type discordEmbed struct {
	Title       string
	Description string
	URL         string
	Color       int
	Timestamp   string
	Image       *discordEmbedImage
	Footer      *discordEmbedFooter
	Fields      []*discordEmbedField
}

type discordEmbedImage struct {
	URL string
}

type discordEmbedFooter struct {
	Text string
}

type discordEmbedField struct {
	Name   string
	Value  string
	Inline bool
}

// DiscordChannel Discord Webhook 推送渠道（支持多 webhook 轮询分散频控）
type DiscordChannel struct {
	channel.BaseChannel
	webhookURL   string
	threadID     string
	webhookURLs  []string
	webhookIdx   uint64
	webhookPlain bool
	httpClient   *http.Client
}

// NewDiscordChannel 创建 Discord Webhook 渠道
func NewDiscordChannel(cfg channel.Config) (channel.Channel, error) {
	mode := cfg.Mode
	if mode == "" {
		mode = channel.ModePush
	}

	ch := &DiscordChannel{
		BaseChannel: channel.NewBaseChannel(cfg.Name, "discord", mode),
		webhookURL:  cfg.Webhook,
		httpClient:  newHTTPClient(30 * time.Second),
	}

	if cfg.Options != nil {
		if id, ok := cfg.Options["thread_id"].(string); ok {
			ch.threadID = id
		}
		if list, ok := cfg.Options["webhooks"].([]interface{}); ok {
			for _, v := range list {
				if s, ok := v.(string); ok && s != "" {
					ch.webhookURLs = append(ch.webhookURLs, s)
				}
			}
		}
		if plain, ok := cfg.Options["webhook_plain"].(bool); ok {
			ch.webhookPlain = plain
		}
	}

	return ch, nil
}

// Start 启动渠道
func (d *DiscordChannel) Start(_ context.Context) error {
	slog.Info("Discord channel", "d_name", d.Name(), "mode", d.Mode())
	return nil
}

// Stop 停止渠道
func (d *DiscordChannel) Stop() error {
	return nil
}

// Send 通过 Webhook 发送消息
func (d *DiscordChannel) Send(ctx context.Context, msg *model.Message) error {
	webhook := d.nextWebhook()
	if webhook == "" {
		return fmt.Errorf("discord channel %s: webhook url is empty", d.Name())
	}
	for i, embed := range d.buildDiscordEmbeds(msg) {
		payload := map[string]interface{}{"embeds": []map[string]interface{}{embedToMap(embed)}}
		if i == 0 && !d.webhookPlain && d.threadID == "" {
			threadName := msg.Title
			if threadName == "" {
				threadName = msg.Source
			}
			if runes := []rune(threadName); len(runes) > 100 {
				threadName = string(runes[:97]) + "..."
			}
			payload["thread_name"] = threadName
		}
		if err := d.sendRequest(ctx, webhook, payload); err != nil {
			return err
		}
	}
	return nil
}

// nextWebhook 轮询选取下一个 webhook，将推送分散到多个 webhook 以规避单点频控
func (d *DiscordChannel) nextWebhook() string {
	if len(d.webhookURLs) == 0 {
		return d.webhookURL
	}
	if len(d.webhookURLs) == 1 {
		return d.webhookURLs[0]
	}
	i := atomic.AddUint64(&d.webhookIdx, 1)
	return d.webhookURLs[(i-1)%uint64(len(d.webhookURLs))]
}

// SendBatch 批量发送
func (d *DiscordChannel) SendBatch(ctx context.Context, msgs []*model.Message) error {
	for i, msg := range msgs {
		if err := d.Send(ctx, msg); err != nil {
			return err
		}
		if i < len(msgs)-1 {
			if err := waitForContext(ctx, time.Second); err != nil {
				return err
			}
		}
	}
	return nil
}

// Reply 回退到普通 Webhook 发送
func (d *DiscordChannel) Reply(ctx context.Context, _ string, reply *model.Message) error {
	return d.Send(ctx, reply)
}

func sourceMeta(sourceType string) (color int, emoji string) {
	switch sourceType {
	case "session":
		return 0x2ECC71, ""
	case "market-briefing":
		return 0x2ECC71, "🌅"
	case "us-macro-report":
		return 0x3498DB, "🌎"
	case "rss":
		return 0x5865F2, "📰"
	case "script":
		return 0x95A5A6, ""
	default:
		return 0x95A5A6, "📌"
	}
}

func (d *DiscordChannel) buildDiscordEmbeds(msg *model.Message) []*discordEmbed {
	base := d.buildDiscordEmbed(msg)
	parts := splitDiscordText(base.Description, 4096)
	if len(parts) == 0 {
		parts = []string{""}
	}
	embeds := make([]*discordEmbed, 0, len(parts)+len(msg.ImageURLs))
	for i, part := range parts {
		cp := *base
		cp.Description = part
		if i > 0 {
			cp.Title = ""
			cp.URL = ""
			cp.Image = nil
			cp.Fields = nil
			cp.Footer = nil
		}
		embeds = append(embeds, &cp)
	}
	seen := map[string]bool{}
	if msg.ImageURL != "" {
		seen[msg.ImageURL] = true
	}
	for _, imageURL := range msg.ImageURLs {
		if imageURL != "" && !seen[imageURL] {
			seen[imageURL] = true
			embeds = append(embeds, &discordEmbed{Image: &discordEmbedImage{URL: imageURL}, Color: base.Color})
		}
	}
	return embeds
}

func splitDiscordText(text string, maxBytes int) []string {
	var parts []string
	for len(text) > maxBytes {
		cut := maxBytes
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		if idx := strings.LastIndex(text[:cut], "\n"); idx > maxBytes/2 {
			cut = idx
		}
		parts = append(parts, text[:cut])
		text = strings.TrimLeft(text[cut:], "\n")
	}
	if text != "" {
		parts = append(parts, text)
	}
	return parts
}

func (d *DiscordChannel) buildDiscordEmbed(msg *model.Message) *discordEmbed {
	fm := channel.BuildFormattedMessage(msg, channel.FormatOptions{
		MaxTitleLen:   256,
		MaxContentLen: 0,
		Platform:      "discord",
	})

	color, emoji := sourceMeta(msg.SourceType)
	if color < 0 || color > 0xFFFFFF {
		color = 0x95A5A6
	}

	embed := &discordEmbed{
		Color:     color,
		Timestamp: msg.CreateTime.Format(time.RFC3339),
	}

	var longTitleOverflow string
	prefix := ""
	if emoji != "" {
		prefix = emoji + " "
	}
	if fm.Title != "" {
		embed.Title = prefix + fm.Title
	} else {
		embed.Title = prefix + fm.DisplaySource
	}
	if len(embed.Title) > 256 {
		if fm.Title != "" && fm.Content == "" {
			longTitleOverflow = fm.Title
		}
		embed.Title = channel.ClampRunes(embed.Title, 256)
	}

	var descParts []string
	if longTitleOverflow != "" {
		descParts = append(descParts, longTitleOverflow)
	} else if fm.Content != "" {
		descParts = append(descParts, fm.Content)
	}
	if fm.AIComment != "" {
		descParts = append(descParts, "🤖 **AI 点评:** "+fm.AIComment)
	}
	if len(fm.Tags) > 0 {
		descParts = append(descParts, "🏷 **相关:** "+strings.Join(fm.Tags, ", "))
	}
	if fm.EconomicImpact != "" {
		descParts = append(descParts, fmt.Sprintf("%s **影响:** %s", fm.EconomicIcon, fm.EconomicImpact))
	}
	if len(descParts) == 0 && fm.Title == "" {
		descParts = append(descParts, "(无内容)")
	}
	if len(descParts) > 0 {
		embed.Description = strings.Join(descParts, "\n\n")
	}

	if fm.PrimaryLink != "" {
		embed.URL = fm.PrimaryLink
	}
	if fm.ImageURL != "" {
		embed.Image = &discordEmbedImage{URL: fm.ImageURL}
	}

	var fields []*discordEmbedField
	for name, link := range fm.ExtraLinks {
		fields = append(fields, &discordEmbedField{
			Name:   name,
			Value:  fmt.Sprintf("[点击查看](%s)", link),
			Inline: true,
		})
	}
	if len(fields) > 0 {
		embed.Fields = fields
	}

	var footerText string
	if msg.SourceType != "" {
		if emoji != "" {
			footerText = fmt.Sprintf("%s %s | %s", emoji, msg.SourceType, fm.DisplaySource)
		} else {
			footerText = fmt.Sprintf("%s | %s", msg.SourceType, fm.DisplaySource)
		}
	} else {
		footerText = fmt.Sprintf("来源: %s", fm.DisplaySource)
	}
	embed.Footer = &discordEmbedFooter{Text: footerText}

	return embed
}

func embedToMap(e *discordEmbed) map[string]interface{} {
	m := map[string]interface{}{
		"color": e.Color,
	}
	if e.Title != "" {
		m["title"] = e.Title
	}
	if e.Description != "" {
		m["description"] = e.Description
	}
	if e.URL != "" {
		m["url"] = e.URL
	}
	if e.Timestamp != "" {
		m["timestamp"] = e.Timestamp
	}
	if e.Footer != nil {
		m["footer"] = map[string]interface{}{"text": e.Footer.Text}
	}
	if e.Image != nil {
		if imageURL, err := url.Parse(e.Image.URL); err == nil &&
			(imageURL.Scheme == "http" || imageURL.Scheme == "https") && imageURL.Host != "" {
			m["image"] = map[string]interface{}{"url": e.Image.URL}
		}
	}
	if len(e.Fields) > 0 {
		var fields []map[string]interface{}
		for _, f := range e.Fields {
			fields = append(fields, map[string]interface{}{
				"name":   f.Name,
				"value":  f.Value,
				"inline": f.Inline,
			})
		}
		m["fields"] = fields
	}
	return m
}

func (d *DiscordChannel) sendRequest(ctx context.Context, rawURL string, payload interface{}) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if d.threadID != "" {
		if strings.Contains(rawURL, "?") {
			rawURL += "&thread_id=" + d.threadID
		} else {
			rawURL += "?thread_id=" + d.threadID
		}
	}

	const maxRetries = 3
	var lastErr error
	for i := 0; i < maxRetries; i++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewBuffer(data))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := d.httpClient.Do(req)
		if err != nil {
			lastErr = err
			if i < maxRetries-1 {
				if werr := waitForContext(ctx, time.Duration(i+1)*500*time.Millisecond); werr != nil {
					return werr
				}
				continue
			}
			return err
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNoContent {
			return nil
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			var rateLimitResp struct {
				RetryAfter float64 `json:"retry_after"`
			}
			sleepDuration := 500 * time.Millisecond
			if json.Unmarshal(body, &rateLimitResp) == nil && rateLimitResp.RetryAfter > 0 {
				sleepDuration = time.Duration(rateLimitResp.RetryAfter*1000) * time.Millisecond
				if sleepDuration > 5*time.Second {
					sleepDuration = 5 * time.Second
				}
			}
			lastErr = fmt.Errorf("discord rate limited (429)")
			if err := waitForContext(ctx, sleepDuration); err != nil {
				return err
			}
			continue
		}
		if resp.StatusCode >= 500 && i < maxRetries-1 {
			lastErr = fmt.Errorf("discord response status: %d, body: %s", resp.StatusCode, string(body))
			if err := waitForContext(ctx, time.Duration(i+1)*500*time.Millisecond); err != nil {
				return err
			}
			continue
		}
		return fmt.Errorf("discord response status: %d, body: %s", resp.StatusCode, string(body))
	}

	if lastErr != nil {
		return fmt.Errorf("discord send failed after %d retries: %w", maxRetries, lastErr)
	}
	return fmt.Errorf("discord rate limit exceeded after %d retries", maxRetries)
}

func waitForContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func newHTTPClient(timeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSHandshakeTimeout = 20 * time.Second
	transport.ResponseHeaderTimeout = 25 * time.Second
	return &http.Client{Timeout: timeout, Transport: transport}
}
