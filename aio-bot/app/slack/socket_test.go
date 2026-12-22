package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"aio-bot/notify"

	"github.com/gorilla/websocket"
)

// fakeSocket is Slack's Web API plus its Socket Mode endpoint. script writes
// what Slack pushes on link n (1-based); it is set before the server starts.
type fakeSocket struct {
	script  func(c *websocket.Conn, n int)
	openErr string // apps.connections.open answers ok:false with this
	wsBase  string // ws://host:port, set before the server starts

	mu    sync.Mutex
	opens int
	acks  []string
	posts []postRequest
}

func (f *fakeSocket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/apps.connections.open":
		f.mu.Lock()
		f.opens++
		n := f.opens
		f.mu.Unlock()
		switch {
		case r.Header.Get("Authorization") != "Bearer xapp-test":
			json.NewEncoder(w).Encode(apiResponse{Error: "not_allowed_token_type"})
		case f.openErr != "":
			json.NewEncoder(w).Encode(apiResponse{Error: f.openErr})
		default:
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "url": f.wsBase + "/link?ticket=SECRET&n=" + strconv.Itoa(n)})
		}
	case "/link":
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		n, _ := strconv.Atoi(r.URL.Query().Get("n"))
		readerDone := make(chan struct{})
		go func() { // the only reader: acks
			defer close(readerDone)
			for {
				_, data, err := c.ReadMessage()
				if err != nil {
					return
				}
				var a ack
				json.Unmarshal(data, &a)
				f.mu.Lock()
				f.acks = append(f.acks, a.EnvelopeID)
				f.mu.Unlock()
			}
		}()
		f.script(c, n)
		<-readerDone // until the bot closes the link
	case "/chat.postMessage":
		var req postRequest
		if r.Header.Get("Authorization") != "Bearer xoxb-test" || json.NewDecoder(r.Body).Decode(&req) != nil {
			json.NewEncoder(w).Encode(apiResponse{Error: "invalid_auth"})
			return
		}
		f.mu.Lock()
		f.posts = append(f.posts, req)
		f.mu.Unlock()
		json.NewEncoder(w).Encode(apiResponse{OK: true})
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeSocket) state() (opens int, acks []string, posts []postRequest) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opens, append([]string(nil), f.acks...), append([]postRequest(nil), f.posts...)
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// texts records what the handler was asked.
type texts struct {
	mu  sync.Mutex
	got []string
}

func (h *texts) handle(text string) notify.Message {
	h.mu.Lock()
	h.got = append(h.got, text)
	h.mu.Unlock()
	if text == "boom" {
		panic("boom")
	}
	return notify.Message{Title: "re:" + text}
}

func (h *texts) list() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.got...)
}

// start runs a listener for channel C1 against f until the test ends. done
// closes when Run returns.
func start(t *testing.T, f *fakeSocket, h Handler, read time.Duration) (cancel func(), done <-chan struct{}, logs *syncBuffer) {
	t.Helper()
	srv := httptest.NewUnstartedServer(f)
	f.wsBase = "ws://" + srv.Listener.Addr().String()
	srv.Start()
	t.Cleanup(srv.Close)

	app := New("xoxb-test", []string{"C1"})
	app.BaseURL = srv.URL
	logs = &syncBuffer{}
	l := NewListener(app, "xapp-test", h, slog.New(slog.NewTextHandler(logs, nil)))
	l.t = timing{ping: time.Hour, read: read, write: time.Second, reply: 5 * time.Second,
		minBackoff: time.Millisecond, maxBackoff: 10 * time.Millisecond, healthy: time.Minute}

	ctx, stop := context.WithCancel(context.Background())
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		l.Run(ctx)
	}()
	t.Cleanup(func() {
		stop()
		<-finished
	})
	return stop, finished, logs
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func mentionEnv(envID, eventID, evType, channel, user, botID, text, ts, threadTS string) map[string]any {
	return map[string]any{
		"type": "events_api", "envelope_id": envID, "accepts_response_payload": false, "retry_attempt": 0,
		"payload": map[string]any{
			"type": "event_callback", "event_id": eventID, "team_id": "T1", "api_app_id": "A1",
			"event": map[string]any{
				"type": evType, "user": user, "bot_id": botID, "text": text,
				"channel": channel, "ts": ts, "thread_ts": threadTS, "event_ts": ts,
			},
		},
	}
}

func TestMentionsAnswered(t *testing.T) {
	h := &texts{}
	f := &fakeSocket{script: func(c *websocket.Conn, n int) {
		for _, v := range []any{
			map[string]any{"type": "hello", "num_connections": 1},
			mentionEnv("env-1", "Ev1", "app_mention", "C1", "U1", "", "<@UBOT> status", "1.1", ""),
			mentionEnv("env-2", "Ev1", "app_mention", "C1", "U1", "", "<@UBOT> status", "1.1", ""), // Slack's retry
			mentionEnv("env-3", "Ev2", "app_mention", "C1", "", "B1", "<@UBOT> status", "1.2", ""), // a bot
			mentionEnv("env-4", "Ev3", "app_mention", "C9", "U1", "", "<@UBOT> status", "1.3", ""), // not our channel
			mentionEnv("env-5", "Ev4", "message", "C1", "U1", "", "hello all", "1.4", ""),
			mentionEnv("env-6", "Ev5", "app_mention", "C1", "U2", "", "<@UBOT>", "1.5", "0.5"), // bare, in a thread
			mentionEnv("env-7", "Ev6", "app_mention", "C1", "U2", "", "<@UBOT|aio> boom", "1.6", ""),
			map[string]any{"type": "slash_commands", "envelope_id": "env-8", "payload": map[string]any{}},
		} {
			c.WriteJSON(v)
		}
	}}
	cancel, done, logs := start(t, f, h.handle, 5*time.Second)

	waitFor(t, "8 acks and 3 replies", func() bool {
		_, acks, posts := f.state()
		return len(acks) == 8 && len(posts) == 3
	})
	time.Sleep(50 * time.Millisecond) // nothing else may follow
	opens, acks, posts := f.state()
	if strings.Join(acks, ",") != "env-1,env-2,env-3,env-4,env-5,env-6,env-7,env-8" {
		t.Errorf("acks = %v", acks)
	}
	if got := h.list(); strings.Join(got, "|") != "status||boom" {
		t.Errorf("handler got %q", got)
	}
	if len(posts) != 3 || opens != 1 {
		t.Fatalf("opens %d, posts %+v", opens, posts)
	}
	if p := posts[0]; p.Channel != "C1" || p.ThreadTS != "1.1" || p.Text != "*re:status*" {
		t.Errorf("reply 1 = %+v", p)
	}
	if p := posts[1]; p.ThreadTS != "0.5" || p.Text != "*re:*" {
		t.Errorf("reply in a thread = %+v", p)
	}
	if p := posts[2]; p.ThreadTS != "1.6" || !strings.Contains(p.Text, "That failed") {
		t.Errorf("reply after a handler panic = %+v", p)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
	out := logs.String()
	if !strings.Contains(out, "channel not in SLACK_CHANNELS") || !strings.Contains(out, "panicked") {
		t.Errorf("logs:\n%s", out)
	}
	if strings.Contains(out, "SECRET") || strings.Contains(out, "xapp-test") || strings.Contains(out, "xoxb-test") {
		t.Errorf("secret in logs:\n%s", out)
	}
}

func TestReconnectOnDisconnect(t *testing.T) {
	h := &texts{}
	f := &fakeSocket{script: func(c *websocket.Conn, n int) {
		c.WriteJSON(map[string]any{"type": "hello"})
		if n == 1 {
			c.WriteJSON(map[string]any{"type": "disconnect", "reason": "refresh_requested"})
			return
		}
		c.WriteJSON(mentionEnv("env-1", "Ev1", "app_mention", "C1", "U1", "", "<@UBOT> alerts", "2.1", ""))
	}}
	start(t, f, h.handle, 5*time.Second)
	waitFor(t, "a reply on the second link", func() bool {
		_, _, posts := f.state()
		return len(posts) == 1
	})
	if opens, _, _ := f.state(); opens != 2 {
		t.Errorf("opens = %d, want 2", opens)
	}
	if got := h.list(); len(got) != 1 || got[0] != "alerts" {
		t.Errorf("handler got %q", got)
	}
}

func TestDeadLinkReconnects(t *testing.T) {
	f := &fakeSocket{script: func(c *websocket.Conn, n int) {
		c.WriteJSON(map[string]any{"type": "hello"}) // then silence
	}}
	start(t, f, (&texts{}).handle, 100*time.Millisecond)
	waitFor(t, "a second link", func() bool {
		opens, _, _ := f.state()
		return opens >= 2
	})
}

func TestRefusedTokenStops(t *testing.T) {
	f := &fakeSocket{openErr: "missing_scope", script: func(*websocket.Conn, int) {}}
	_, done, logs := start(t, f, (&texts{}).handle, 5*time.Second)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run kept retrying a refused token")
	}
	if opens, _, _ := f.state(); opens != 1 {
		t.Errorf("opens = %d", opens)
	}
	if !strings.Contains(logs.String(), "missing_scope") {
		t.Errorf("logs:\n%s", logs.String())
	}
}

func TestDialErrorHidesTicket(t *testing.T) {
	l := NewListener(New("xoxb-test", nil), "xapp-test", (&texts{}).handle, slog.New(slog.NewTextHandler(io.Discard, nil)))
	for _, u := range []string{"ws://[::1/link?ticket=SECRET", "ws://127.0.0.1:1/link?ticket=SECRET"} {
		_, err := l.dial(context.Background(), u)
		if err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: err = %v", u, err)
		}
	}
}

func TestPlainText(t *testing.T) {
	for in, want := range map[string]string{
		"<@U0BOT> status":                      "status",
		"<@U0BOT>":                             "",
		"<@U0BOT|aio-bot>  check  x":           "check  x",
		"hey <@U0BOT> check &lt;a&gt; &amp; b": "hey   check <a> & b",
		"&amp;lt;":                             "&lt;",
	} {
		if got := plainText(in); got != want {
			t.Errorf("plainText(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDedupe(t *testing.T) {
	d := newDedupe(2)
	if !d.add("a") || !d.add("b") || d.add("a") {
		t.Fatal("a and b are new, a again is not")
	}
	if !d.add("c") || !d.add("a") {
		t.Fatal("a is forgotten once two newer ids came")
	}
}
