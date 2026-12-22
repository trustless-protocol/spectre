package slack

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"aio-bot/notify"
)

type fakeSlack struct {
	mu       sync.Mutex
	posts    []postRequest
	auth     []string
	limitN   int               // answer 429 this many times first
	errorFor map[string]string // channel -> Slack error
}

func (f *fakeSlack) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path != "/chat.postMessage" || r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	if f.limitN > 0 {
		f.limitN--
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	var req postRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.posts = append(f.posts, req)
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	if e := f.errorFor[req.Channel]; e != "" {
		json.NewEncoder(w).Encode(apiResponse{OK: false, Error: e})
		return
	}
	json.NewEncoder(w).Encode(apiResponse{OK: true})
}

func newApp(t *testing.T, f *fakeSlack, channels ...string) *App {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	a := New("xoxb-test", channels)
	a.BaseURL = srv.URL
	return a
}

func TestSendEveryChannel(t *testing.T) {
	f := &fakeSlack{}
	a := newApp(t, f, "C1", "C2")
	msg := notify.Message{Title: "aio-bot · 08-wasm-1 <-> client-0", Lines: []string{"a & b"}, Mention: true}
	if err := a.Send(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	if len(f.posts) != 2 || f.posts[0].Channel != "C1" || f.posts[1].Channel != "C2" {
		t.Fatalf("posts = %+v", f.posts)
	}
	if f.auth[0] != "Bearer xoxb-test" {
		t.Errorf("auth = %q", f.auth[0])
	}
	want := "<!here> *aio-bot · 08-wasm-1 &lt;-&gt; client-0*\na &amp; b"
	if f.posts[0].Text != want {
		t.Errorf("text = %q, want %q", f.posts[0].Text, want)
	}
	if f.posts[0].UnfurlLinks || f.posts[0].UnfurlMedia {
		t.Error("unfurl on")
	}
}

func TestSlackErrorNamesChannel(t *testing.T) {
	f := &fakeSlack{errorFor: map[string]string{"C2": "not_in_channel"}}
	a := newApp(t, f, "C1", "C2")
	err := a.Send(context.Background(), notify.Message{Title: "t"})
	if err == nil || !strings.Contains(err.Error(), "C2") || !strings.Contains(err.Error(), "not_in_channel") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "xoxb") {
		t.Fatal("token in error")
	}
	if len(f.posts) != 2 {
		t.Fatalf("a failed channel stopped the others: %d posts", len(f.posts))
	}
	if !notify.Delivered(err) {
		t.Fatalf("C1 got it, want a partial error: %v", err)
	}

	all := &fakeSlack{errorFor: map[string]string{"C1": "not_in_channel", "C2": "not_in_channel"}}
	if err := newApp(t, all, "C1", "C2").Send(context.Background(), notify.Message{Title: "t"}); err == nil || notify.Delivered(err) {
		t.Fatalf("no channel got it, want a plain error: %v", err)
	}
}

func TestRateLimitRetried(t *testing.T) {
	old := minRetryAfter
	minRetryAfter = time.Millisecond
	t.Cleanup(func() { minRetryAfter = old })

	f := &fakeSlack{limitN: 2}
	a := newApp(t, f, "C1")
	if err := a.Send(context.Background(), notify.Message{Title: "t"}); err != nil {
		t.Fatal(err)
	}
	if len(f.posts) != 1 {
		t.Fatalf("posts = %d", len(f.posts))
	}

	f.limitN = maxAttempts
	if err := a.Send(context.Background(), notify.Message{Title: "t"}); err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("err = %v, want HTTP 429 after %d attempts", err, maxAttempts)
	}
}
