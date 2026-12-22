package slack

// Socket Mode: the bot opens a WebSocket to Slack (apps.connections.open with
// the app-level token) and Slack pushes events over it, so the bot needs no
// public URL. The Slack app subscribes to the app_mention bot event; the bot
// answers each mention in its thread with chat.postMessage.
//
// Goroutines and what each touches:
//   - Run's goroutine reads the WebSocket, acks each envelope (it is the only
//     writer of data frames) and owns seen. A session runs on it, inline.
//   - keepalive, one per session, only sends pings with WriteControl, which
//     gorilla/websocket allows next to the reader and the writer.
//   - a context.AfterFunc closes the connection when ctx ends (Close is safe
//     from any goroutine).
//   - replyLoop takes mentions from the queue, calls the handler and posts.
//     It shares only the queue with Run.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"aio-bot/notify"

	"github.com/gorilla/websocket"
)

// Handler answers one mention. text is what the person wrote, with user
// mentions dropped and Slack's escapes undone: "" for a bare mention.
type Handler func(text string) notify.Message

const (
	queueSize  = 16  // mentions waiting for a reply; more are dropped
	dedupeSize = 256 // event ids remembered, for Slack's retries
	maxFrame   = 1 << 20
)

// timing holds the link's timeouts; tests shorten them.
type timing struct {
	ping, read, write, reply time.Duration
	minBackoff, maxBackoff   time.Duration
	healthy                  time.Duration // a session that lived this long resets the backoff
}

var defaultTiming = timing{
	ping:       30 * time.Second,
	read:       2 * time.Minute, // no frame (pong included) for this long: the link is dead
	write:      10 * time.Second,
	reply:      time.Minute,
	minBackoff: time.Second,
	maxBackoff: 2 * time.Minute,
	healthy:    time.Minute,
}

// Listener answers @mentions of the bot in the app's channels.
type Listener struct {
	app      *App
	appToken string
	handle   Handler
	log      *slog.Logger
	allowed  map[string]bool
	t        timing
}

// NewListener answers mentions with handle. appToken is the app-level token
// (xapp-..., scope connections:write); replies go out with app's bot token,
// only in app's channels.
func NewListener(app *App, appToken string, handle Handler, log *slog.Logger) *Listener {
	l := &Listener{app: app, appToken: appToken, handle: handle, log: log, allowed: map[string]bool{}, t: defaultTiming}
	for _, ch := range app.channels {
		l.allowed[ch] = true
	}
	return l
}

// errReconnect is Slack's disconnect message: it is about to close the link.
var errReconnect = errors.New("slack asked to reconnect")

// Run answers mentions until ctx ends, reconnecting when the link drops. It
// returns early only when Slack refuses the app token: retrying cannot help.
func (l *Listener) Run(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	queue := make(chan mention, queueSize)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		l.replyLoop(ctx, queue)
	}()
	defer func() {
		cancel()
		wg.Wait()
	}()

	seen := newDedupe(dedupeSize)
	backoff := l.t.minBackoff
	for {
		start := time.Now()
		err := l.session(ctx, seen, queue)
		if ctx.Err() != nil {
			return
		}
		var apiErr *apiError
		if errors.As(err, &apiErr) && refused(apiErr.code) {
			l.log.Error("slack mentions off: Slack refused SLACK_APP_TOKEN", "err", err)
			return
		}
		if time.Since(start) >= l.t.healthy {
			backoff = l.t.minBackoff
		}
		if errors.Is(err, errReconnect) {
			l.log.Info("slack mentions: reconnecting", "reason", err, "in", backoff)
		} else {
			l.log.Warn("slack mentions: link lost, reconnecting", "err", err, "in", backoff)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, l.t.maxBackoff)
	}
}

// refused reports whether an apps.connections.open error is the token's:
// wrong type, revoked, or without connections:write.
func refused(code string) bool {
	switch code {
	case "invalid_auth", "not_authed", "not_allowed_token_type", "token_revoked", "token_expired",
		"account_inactive", "missing_scope":
		return true
	}
	return false
}

type mention struct {
	channel, thread, user, text string
}

func (l *Listener) replyLoop(ctx context.Context, queue <-chan mention) {
	for {
		select {
		case <-ctx.Done():
			return
		case m := <-queue:
			msg := l.answer(m.text)
			rctx, cancel := context.WithTimeout(ctx, l.t.reply)
			err := l.app.Reply(rctx, m.channel, m.thread, msg)
			cancel()
			if err != nil {
				l.log.Warn("slack mention not answered", "channel", m.channel, "user", m.user, "err", err)
				continue
			}
			l.log.Info("slack mention answered", "channel", m.channel, "user", m.user, "command", command(m.text))
		}
	}
}

// command is the first word, for the log: the rest may be anything.
func command(text string) string {
	f := strings.Fields(text)
	if len(f) == 0 {
		return ""
	}
	if len(f[0]) > 32 {
		return f[0][:32]
	}
	return f[0]
}

// answer runs the handler; a panic there must not take the alerts down.
func (l *Listener) answer(text string) (msg notify.Message) {
	defer func() {
		if r := recover(); r != nil {
			l.log.Error("slack mention handler panicked", "panic", r, "stack", string(debug.Stack()))
			msg = notify.Message{Title: "aio-bot", Lines: []string{"That failed; the bot's log has the error."}}
		}
	}()
	return l.handle(text)
}

// envelope is one Socket Mode message.
type envelope struct {
	Type       string          `json:"type"` // hello | events_api | disconnect | ...
	EnvelopeID string          `json:"envelope_id"`
	Payload    json.RawMessage `json:"payload"`
	Reason     string          `json:"reason"` // disconnect: warning | refresh_requested | link_disabled
}

type ack struct {
	EnvelopeID string `json:"envelope_id"`
}

// eventCallback is an events_api payload.
type eventCallback struct {
	Type    string `json:"type"` // event_callback
	EventID string `json:"event_id"`
	Event   struct {
		Type     string `json:"type"` // app_mention
		User     string `json:"user"`
		BotID    string `json:"bot_id"`
		Text     string `json:"text"`
		Channel  string `json:"channel"`
		TS       string `json:"ts"`
		ThreadTS string `json:"thread_ts"`
	} `json:"event"`
}

// session is one WebSocket link, from apps.connections.open until it drops.
func (l *Listener) session(ctx context.Context, seen *dedupe, queue chan<- mention) error {
	var opened struct {
		URL string `json:"url"`
	}
	if err := l.app.call(ctx, "apps.connections.open", l.appToken, nil, &opened); err != nil {
		return err
	}
	conn, err := l.dial(ctx, opened.URL)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	done := make(chan struct{})
	var pinger sync.WaitGroup
	pinger.Add(1)
	go func() {
		defer pinger.Done()
		l.keepalive(conn, done)
	}()
	defer pinger.Wait()
	defer close(done)

	conn.SetReadLimit(maxFrame)
	extend := func() error { return conn.SetReadDeadline(time.Now().Add(l.t.read)) }
	extend()
	conn.SetPongHandler(func(string) error { return extend() })
	conn.SetPingHandler(func(data string) error {
		extend()
		err := conn.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(l.t.write))
		var netErr net.Error
		if err == nil || errors.Is(err, websocket.ErrCloseSent) || errors.As(err, &netErr) {
			return nil // as gorilla's own ping handler: a failed pong shows up on the next read
		}
		return err
	})

	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("read: %w", err)
		}
		extend()
		var env envelope
		if err := json.Unmarshal(data, &env); err != nil {
			l.log.Warn("slack mentions: unreadable message", "err", err)
			continue
		}
		if env.EnvelopeID != "" {
			// Ack first, within Slack's 3 s; the reply comes later.
			conn.SetWriteDeadline(time.Now().Add(l.t.write))
			if err := conn.WriteJSON(ack{EnvelopeID: env.EnvelopeID}); err != nil {
				return fmt.Errorf("ack: %w", err)
			}
		}
		switch env.Type {
		case "hello":
			l.log.Info("slack mentions: connected")
		case "disconnect":
			return fmt.Errorf("%w (%s)", errReconnect, env.Reason)
		case "events_api":
			l.event(env.Payload, seen, queue)
		}
	}
}

func (l *Listener) dial(ctx context.Context, wsURL string) (*websocket.Conn, error) {
	d := websocket.Dialer{Proxy: http.ProxyFromEnvironment, HandshakeTimeout: 30 * time.Second}
	conn, resp, err := d.DialContext(ctx, wsURL, nil)
	if err != nil {
		// The URL carries a one-time ticket: keep it out of errors and logs.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		if resp != nil {
			return nil, fmt.Errorf("websocket: HTTP %d: %w", resp.StatusCode, err)
		}
		return nil, fmt.Errorf("websocket: %w", err)
	}
	return conn, nil
}

func (l *Listener) keepalive(conn *websocket.Conn, done <-chan struct{}) {
	tick := time.NewTicker(l.t.ping)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return
		case <-tick.C:
			if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(l.t.write)); err != nil {
				return // the read deadline ends the session
			}
		}
	}
}

// event queues an app_mention from a person in one of the app's channels.
func (l *Listener) event(raw json.RawMessage, seen *dedupe, queue chan<- mention) {
	var p eventCallback
	if err := json.Unmarshal(raw, &p); err != nil {
		l.log.Warn("slack mentions: unreadable event", "err", err)
		return
	}
	ev := p.Event
	if p.Type != "event_callback" || ev.Type != "app_mention" {
		return
	}
	id := p.EventID
	if id == "" {
		id = ev.Channel + "/" + ev.TS
	}
	if !seen.add(id) {
		return // Slack sent it again: the ack did not reach it in time
	}
	switch {
	case ev.BotID != "" || ev.User == "":
		return // another bot: answering bots can loop
	case !l.allowed[ev.Channel]:
		l.log.Info("slack mention ignored: channel not in SLACK_CHANNELS", "channel", ev.Channel, "user", ev.User)
		return
	}
	thread := ev.ThreadTS
	if thread == "" {
		thread = ev.TS
	}
	select {
	case queue <- mention{channel: ev.Channel, thread: thread, user: ev.User, text: plainText(ev.Text)}:
	default:
		l.log.Warn("slack mention dropped: too many waiting for a reply", "channel", ev.Channel, "user", ev.User)
	}
}

// userMention is a mention in Slack's text: <@U0123ABCD> or <@U0123ABCD|name>.
var userMention = regexp.MustCompile(`<@[A-Z0-9]+(?:\|[^>]*)?>`)

var unescaper = strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&")

// plainText is what the person typed: mentions dropped, escapes undone.
func plainText(text string) string {
	return strings.TrimSpace(unescaper.Replace(userMention.ReplaceAllString(text, " ")))
}

// dedupe remembers the last ids added. Run's goroutine owns it.
type dedupe struct {
	ids  map[string]bool
	ring []string
	next int
}

func newDedupe(n int) *dedupe {
	return &dedupe{ids: make(map[string]bool, n), ring: make([]string, n)}
}

// add reports whether id is new.
func (d *dedupe) add(id string) bool {
	if d.ids[id] {
		return false
	}
	if old := d.ring[d.next]; old != "" {
		delete(d.ids, old)
	}
	d.ring[d.next] = id
	d.next = (d.next + 1) % len(d.ring)
	d.ids[id] = true
	return true
}
