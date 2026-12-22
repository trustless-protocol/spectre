package notify

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

func TestAlertMessagesChunks(t *testing.T) {
	var lines []Line
	for range 200 {
		lines = append(lines, Line{Kind: Firing, Check: "packet_stuck", Severity: SevWarn, Message: strings.Repeat("x", 60)})
	}
	lines = append(lines, Line{Kind: Firing, Check: "c", Severity: SevCrit, Message: "crit"})
	chunks := AlertMessages("title", lines, now, true)
	if len(chunks) < 2 {
		t.Fatalf("%d chunks, want several", len(chunks))
	}
	seen := 0
	for i, c := range chunks {
		if n := len(c.Message.Text()); n > MaxMessageChars+len("@here ") {
			t.Errorf("chunk %d is %d chars", i, n)
		}
		if c.Message.Title != "title" {
			t.Errorf("chunk %d title %q", i, c.Message.Title)
		}
		for _, idx := range c.Lines {
			if idx != seen {
				t.Fatalf("line order broken: got %d, want %d", idx, seen)
			}
			seen++
		}
		last := i == len(chunks)-1
		if c.Message.Mention != last {
			t.Errorf("chunk %d mention = %v; only the chunk with the CRIT line asks for @here", i, c.Message.Mention)
		}
	}
	if seen != len(lines) {
		t.Fatalf("%d lines sent of %d", seen, len(lines))
	}
}

func TestAlertMessagesCutsLongLine(t *testing.T) {
	chunks := AlertMessages("t", []Line{{Kind: Event, Check: "c", Severity: SevInfo, Message: strings.Repeat("é", 4000)}}, now, false)
	if len(chunks) != 1 {
		t.Fatalf("%d chunks", len(chunks))
	}
	text := chunks[0].Message.Text()
	if len(text) > MaxMessageChars || !strings.HasSuffix(text, "…") {
		t.Fatalf("len %d, suffix %q", len(text), text[len(text)-5:])
	}
	if strings.ToValidUTF8(text, "?") != text {
		t.Fatal("cut inside a rune")
	}
}

func TestLineFormat(t *testing.T) {
	since := now.Add(-3 * time.Hour)
	cases := []struct {
		l    Line
		want string
	}{
		{Line{Kind: Firing, Check: "c", Severity: SevCrit, Message: "m"}, "🔴 CRIT [c] m"},
		{Line{Kind: Changed, Check: "c", Severity: SevCrit, Previous: SevWarn, Message: "m"}, "🔴 CRIT (was WARN) [c] m"},
		{Line{Kind: Repeat, Check: "c", Severity: SevWarn, Message: "m", Since: since}, "⚠️ WARN [c] m (firing for 3h)"},
		{Line{Kind: Resolved, Check: "c", Severity: SevWarn, Message: "m", Since: since}, "✅ RESOLVED [c] m (fired for 3h)"},
	}
	for _, c := range cases {
		if got := c.l.Format(now); got != c.want {
			t.Errorf("Format = %q, want %q", got, c.want)
		}
	}
	if (Line{Kind: Resolved, Severity: SevCrit}).Urgent() {
		t.Error("a resolved CRIT asks for @here")
	}
}

func TestStartupAndSummary(t *testing.T) {
	checks := []CheckLine{
		{Name: "a", State: "pending"},
		{Name: "b", State: "skipped", Detail: "no wallet"},
		{Name: "c", State: "disabled"},
		{Name: "d", State: "error", Detail: "rpc down"},
	}
	m := Startup(StartupInfo{Version: "v1", Label: "cosmos-1 <-> Sepolia (11155111)", Clients: "08-wasm-1 on cosmos-1, client-0 on Sepolia (11155111)",
		ConfigPath: "cfg", ConfigSHA: strings.Repeat("ab", 32), Checks: checks})
	text := m.Text()
	if m.Title != "aio-bot v1 started · cosmos-1 <-> Sepolia (11155111)" || m.Lines[0] != "Clients: 08-wasm-1 on cosmos-1, client-0 on Sepolia (11155111)" {
		t.Errorf("startup title %q, first line %q", m.Title, m.Lines[0])
	}
	for _, want := range []string{"Checks on (2): a, d", "Skipped (1):", "b: no wallet", "Disabled (1): c", "none (log only)", "abababababab"} {
		if !strings.Contains(text, want) {
			t.Errorf("startup lacks %q:\n%s", want, text)
		}
	}

	s := DailySummary(SummaryInfo{
		Version: "v1", Label: "cosmos-1 <-> Sepolia (11155111)", Clients: "08-wasm-1 on cosmos-1, client-0 on Sepolia (11155111)",
		StartedAt: now.Add(-time.Hour), Rounds: 60,
		Firing: []FiringAlert{{Check: "w", Severity: SevWarn, Message: "warn", Since: now}, {Check: "x", Severity: SevCrit, Message: "crit", Since: now}},
		Status: []StatusLine{{Check: "spectre_client_expiry", Message: "15h of trust left"}},
		Checks: checks,
	}, now)
	text = s.Text()
	if s.Title != "aio-bot daily summary · cosmos-1 <-> Sepolia (11155111)" || s.Lines[0] != "Clients: 08-wasm-1 on cosmos-1, client-0 on Sepolia (11155111)" {
		t.Errorf("summary title %q, first line %q", s.Title, s.Lines[0])
	}
	if strings.Index(text, "crit") > strings.Index(text, "warn") {
		t.Errorf("CRIT not first:\n%s", text)
	}
	for _, want := range []string{"Firing (2):", "15h of trust left", "Skipped (1): b (no wallet)", "Error (1): d (rpc down)", "Disabled (1): c", "60 rounds"} {
		if !strings.Contains(text, want) {
			t.Errorf("summary lacks %q:\n%s", want, text)
		}
	}
}

type fakeApp struct {
	name string
	err  error
	got  []Message
}

func (f *fakeApp) Name() string { return f.name }
func (f *fakeApp) Send(_ context.Context, m Message) error {
	f.got = append(f.got, m)
	return f.err
}

func TestNotifierFansOut(t *testing.T) {
	ok := &fakeApp{name: "ok"}
	bad := &fakeApp{name: "bad", err: errors.New("down")}
	n := New(slog.New(slog.NewTextHandler(io.Discard, nil)), ok, bad)
	err := n.Send(context.Background(), Message{Title: "t"})
	if err == nil || !strings.Contains(err.Error(), "bad: down") {
		t.Fatalf("err = %v", err)
	}
	var partial *PartialError
	if !errors.As(err, &partial) || !Delivered(err) {
		t.Fatalf("one app got it, want a partial error: %v", err)
	}
	if len(ok.got) != 1 || len(bad.got) != 1 {
		t.Fatal("not every app got the message")
	}

	// An app that delivered in part counts as delivered.
	part := &fakeApp{name: "part", err: &PartialError{Err: errors.New("channel C2: not_in_channel")}}
	if err := New(slog.New(slog.NewTextHandler(io.Discard, nil)), part, bad).Send(context.Background(), Message{}); !Delivered(err) {
		t.Fatalf("partial app + failed app = %v, want delivered", err)
	}
	// No app got it: not delivered, the caller retries.
	if err := New(slog.New(slog.NewTextHandler(io.Discard, nil)), bad).Send(context.Background(), Message{}); Delivered(err) {
		t.Fatalf("failed app only = %v, want not delivered", err)
	}
	if got := New(slog.New(slog.NewTextHandler(io.Discard, nil))).Send(context.Background(), Message{}); got != nil {
		t.Fatalf("log-only send = %v", got)
	}
}
