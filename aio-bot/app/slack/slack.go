// Package slack is the Slack app: it posts each message to every configured
// channel with chat.postMessage. The Slack app needs the chat:write scope and
// must be invited to each channel. With an app-level token, Listener also
// answers @mentions over Socket Mode (socket.go).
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
// others; the error names each failed channel. When some channels got the
// message, the error is a *notify.PartialError: the message counts as sent.
func (a *App) Send(ctx context.Context, msg notify.Message) error {
	text := Render(msg)
	var errs []error
	for _, ch := range a.channels {
		if err := a.post(ctx, postRequest{Channel: ch, Text: text}); err != nil {
			errs = append(errs, fmt.Errorf("channel %s: %w", ch, err))
		}
	}
	err := errors.Join(errs...)
	if err != nil && len(errs) < len(a.channels) {
		return &notify.PartialError{Err: err}
	}
	return err
}

// Reply posts msg in one channel, in the thread whose first message is
// threadTS.
func (a *App) Reply(ctx context.Context, channel, threadTS string, msg notify.Message) error {
	return a.post(ctx, postRequest{Channel: channel, Text: Render(msg), ThreadTS: threadTS})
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
	ThreadTS    string `json:"thread_ts,omitempty"`
	UnfurlLinks bool   `json:"unfurl_links"`
	UnfurlMedia bool   `json:"unfurl_media"`
}

// apiResponse is the part every Web API answer has.
type apiResponse struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
}

// apiError is an answer with "ok": false.
type apiError struct {
	method string
	code   string // e.g. not_in_channel, invalid_auth
}

func (e *apiError) Error() string { return e.method + ": " + e.code }

func (a *App) post(ctx context.Context, req postRequest) error {
	return a.call(ctx, "chat.postMessage", a.token, req, nil)
}

// call runs one Web API method with token. body, when not nil, is sent as
// JSON; out, when not nil, receives the whole answer. HTTP 429 is retried.
func (a *App) call(ctx context.Context, method, token string, body, out any) error {
	var payload []byte
	contentType := "application/x-www-form-urlencoded"
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return fmt.Errorf("%s: encode: %w", method, err)
		}
		contentType = "application/json; charset=utf-8"
	}
	url := strings.TrimRight(a.BaseURL, "/") + "/" + method
	for attempt := 1; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
		if err != nil {
			return fmt.Errorf("%s: build request: %w", method, err)
		}
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := a.HTTP.Do(req)
		if err != nil {
			return fmt.Errorf("%s: %w", method, err)
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()

		if resp.StatusCode == http.StatusTooManyRequests && attempt < maxAttempts {
			wait := retryAfter(resp.Header.Get("Retry-After"))
			select {
			case <-ctx.Done():
				return fmt.Errorf("%s: rate limited, gave up: %w", method, ctx.Err())
			case <-time.After(wait):
			}
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("%s: HTTP %d", method, resp.StatusCode)
		}
		if readErr != nil {
			return fmt.Errorf("%s: read response: %w", method, readErr)
		}
		var r apiResponse
		if err := json.Unmarshal(data, &r); err != nil {
			return fmt.Errorf("%s: decode response: %w", method, err)
		}
		if !r.OK {
			return &apiError{method: method, code: r.Error}
		}
		if out != nil {
			if err := json.Unmarshal(data, out); err != nil {
				return fmt.Errorf("%s: decode response: %w", method, err)
			}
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
