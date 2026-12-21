// Package slack is the Slack app: it posts each message to every configured
// channel with chat.postMessage. The Slack app needs the chat:write scope and
// must be invited to each channel.
package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"aio-bot/notify"
)

// DefaultBaseURL is Slack's Web API.
const DefaultBaseURL = "https://slack.com/api"

const (
	maxAttempts   = 3                // per channel, on HTTP 429
	maxRetryAfter = 60 * time.Second // longest Retry-After honoured
)

// minRetryAfter is the wait when Retry-After is missing; a var for tests.
var minRetryAfter = time.Second

// App posts to Slack.
type App struct {
	token    string
	channels []string
	BaseURL  string
	HTTP     *http.Client
}

// New builds the Slack app. token is the Bot User OAuth Token (xoxb-...).
func New(token string, channels []string) *App {
	return &App{
		token:    token,
		channels: append([]string(nil), channels...),
		BaseURL:  DefaultBaseURL,
		HTTP:     &http.Client{Timeout: 30 * time.Second},
	}
}

// Name is the app's key in notify.
func (a *App) Name() string { return "slack" }

// Channels are the channel IDs the app posts to.
func (a *App) Channels() []string { return append([]string(nil), a.channels...) }

// Send posts msg to every channel. A channel that fails does not stop the
// others; the error names each failed channel.
func (a *App) Send(ctx context.Context, msg notify.Message) error {
	text := Render(msg)
	var errs []error
	for _, ch := range a.channels {
		if err := a.post(ctx, ch, text); err != nil {
			errs = append(errs, fmt.Errorf("channel %s: %w", ch, err))
		}
	}
	return errors.Join(errs...)
}

// Render turns a message into Slack mrkdwn. Text is escaped, so a "<->" in a
// relay path does not become a broken link.
func Render(msg notify.Message) string {
	var b strings.Builder
	if msg.Mention {
		b.WriteString("<!here> ")
	}
	if msg.Title != "" {
		b.WriteString("*")
		b.WriteString(escape(msg.Title))
		b.WriteString("*")
	}
	for _, l := range msg.Lines {
		b.WriteByte('\n')
		b.WriteString(escape(l))
	}
	return b.String()
}

var escaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

func escape(s string) string { return escaper.Replace(s) }

type postRequest struct {
	Channel     string `json:"channel"`
	Text        string `json:"text"`
	UnfurlLinks bool   `json:"unfurl_links"`
	UnfurlMedia bool   `json:"unfurl_media"`
}

type postResponse struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
}

func (a *App) post(ctx context.Context, channel, text string) error {
	body, err := json.Marshal(postRequest{Channel: channel, Text: text})
	if err != nil {
		return fmt.Errorf("encode: %w", err)
	}
	url := strings.TrimRight(a.BaseURL, "/") + "/chat.postMessage"
	for attempt := 1; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return fmt.Errorf("build request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		req.Header.Set("Authorization", "Bearer "+a.token)
		resp, err := a.HTTP.Do(req)
		if err != nil {
			return fmt.Errorf("chat.postMessage: %w", err)
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()

		if resp.StatusCode == http.StatusTooManyRequests && attempt < maxAttempts {
			wait := retryAfter(resp.Header.Get("Retry-After"))
			select {
			case <-ctx.Done():
				return fmt.Errorf("chat.postMessage: rate limited, gave up: %w", ctx.Err())
			case <-time.After(wait):
			}
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("chat.postMessage: HTTP %d", resp.StatusCode)
		}
		if readErr != nil {
			return fmt.Errorf("chat.postMessage: read response: %w", readErr)
		}
		var r postResponse
		if err := json.Unmarshal(data, &r); err != nil {
			return fmt.Errorf("chat.postMessage: decode response: %w", err)
		}
		if !r.OK {
			return fmt.Errorf("chat.postMessage: %s", r.Error)
		}
		return nil
	}
}

func retryAfter(h string) time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(h))
	if err != nil || secs < 1 {
		return minRetryAfter
	}
	if d := time.Duration(secs) * time.Second; d < maxRetryAfter {
		return d
	}
	return maxRetryAfter
}
