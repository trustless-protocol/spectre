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
		{Line{Kind: Firing, Check: "c", Severity: SevCrit, Message: "m"}, "🔴 *CRIT* `c` m"},
		{Line{Kind: Changed, Check: "c", Severity: SevCrit, Previous: SevWarn, Message: "m"}, "🔴 *CRIT* (was WARN) `c` m"},
		{Line{Kind: Repeat, Check: "c", Severity: SevWarn, Message: "m", Since: since}, "⚠️ *WARN* `c` m (firing for 3h)"},
		{Line{Kind: Resolved, Check: "c", Severity: SevWarn, Message: "m", Since: since}, "✅ *RESOLVED* `c` m (fired for 3h)"},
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
	if m.Title != "aio-bot v1 started · cosmos-1 <-> Sepolia (11155111)" || m.Lines[0] != "• *Clients:* 08-wasm-1 on cosmos-1, client-0 on Sepolia (11155111)" {
		t.Errorf("startup title %q, first line %q", m.Title, m.Lines[0])
	}
	if strings.Contains(text, "a, d") {
		t.Errorf("startup lists the checks on:\n%s", text)
	}
	for _, want := range []string{"• *Checks on:* 2\n", "• *Skipped (1):*", "    ◦ `b`: no wallet", "• *Off (1):* c", "• *Apps:* none (log only)", "(sha256 `abababababab`)"} {
		if !strings.Contains(text, want) {
			t.Errorf("startup lacks %q:\n%s", want, text)
		}
	}

	in := SummaryInfo{
		Version: "v1", Label: "cosmos-1 <-> Sepolia (11155111)", Clients: "08-wasm-1 on cosmos-1, client-0 on Sepolia (11155111)",
		StartedAt: now.Add(-time.Hour), Rounds: 60,
		Firing: []FiringAlert{{Check: "w", Severity: SevWarn, Message: "warn", Since: now}, {Check: "x", Severity: SevCrit, Message: "crit", Since: now}},
		Status: []StatusLine{{Check: "spectre_client_expiry", Message: "SpectreClient 0xab: 15h of trust left", Short: "SpectreClient trust 15h"}, {Check: "packet_stuck", Message: "open packets: 0"}},
		Checks: checks,
	}

	// The status reply: everything each check sees, and why a check does not run.
	s := Status(in, now)
	text = s.Text()
	if s.Title != "aio-bot status · cosmos-1 <-> Sepolia (11155111)" || s.Lines[0] != "• *Clients:* 08-wasm-1 on cosmos-1, client-0 on Sepolia (11155111)" {
		t.Errorf("status title %q, first line %q", s.Title, s.Lines[0])
	}
	if strings.Index(text, "crit") > strings.Index(text, "warn") {
		t.Errorf("CRIT not first:\n%s", text)
	}
	for _, want := range []string{"• *Firing (2):*", "    ◦ 🔴 *CRIT* `x` crit", "• *Status:*", "    ◦ `spectre_client_expiry` SpectreClient 0xab: 15h of trust left", "open packets: 0", "• *Skipped (1):*\n    ◦ `b`: no wallet", "• *Error (1):*\n    ◦ `d`: rpc down", "• *Off (1):* `c`", "• *Bot:* v1, up since 2026-12-21 09:00 UTC, 60 rounds"} {
		if !strings.Contains(text, want) {
			t.Errorf("status lacks %q:\n%s", want, text)
		}
	}
}

func TestDailySummaryIsShort(t *testing.T) {
	all := []CheckLine{{Name: "a", State: "ok"}, {Name: "b", State: "ok"}, {Name: "c", State: "skipped", Detail: "no wallet"}}
	in := SummaryInfo{
		Version: "v1", Label: "cosmos-1 <-> Sepolia (11155111)", Clients: "08-wasm-1 on cosmos-1",
		StartedAt: now.Add(-(3*24*time.Hour + 4*time.Hour + 10*time.Minute)), Rounds: 4500,
		Status: []StatusLine{
			{Check: "a", Message: "open packets: 0 cosmos->eth, 0 eth->cosmos", Short: "0 open packets", Order: 2},
			{Check: "b", Message: "relayer ETH wallet 0xab: 1 ETH", Short: "ETH wallet 1 ETH", Order: 3},
			{Check: "c", Message: "SpectreClient 0xab: 8h21m of trust left (expires …)", Short: "SpectreClient trust 8h21m", Order: 1},
			{Check: "c", Message: "escrow rate limits: 0 ETH-native token(s)"},
		},
		Checks: all,
	}
	want := "aio-bot daily summary · cosmos-1 <-> Sepolia (11155111)\n" +
		"✅ *2 checks OK* · SpectreClient trust 8h21m · 0 open packets · ETH wallet 1 ETH\n" +
		"⏸ *Skipped:* `c`\n" +
		"_Bot v1 · up 3d4h_"
	if got := DailySummary(in, now).Text(); got != want {
		t.Errorf("all OK:\n%s\nwant:\n%s", got, want)
	}

	// A problem gets its own line, first; the OK checks still share one.
	in.Firing = []FiringAlert{{Check: "w", Severity: SevWarn, Message: "warn", Since: now.Add(-2 * time.Hour)}, {Check: "x", Severity: SevCrit, Message: "crit", Since: now}}
	in.Checks = append(all,
		CheckLine{Name: "w", State: "firing"}, CheckLine{Name: "x", State: "firing"},
		CheckLine{Name: "d", State: "error", Detail: strings.Repeat("e", 200)},
		CheckLine{Name: "f", State: "blocked", Detail: "eth_rpc_url"},
		CheckLine{Name: "g", State: "pending"},
		CheckLine{Name: "h", State: "disabled"})
	in.Rounds, in.StartedAt = 1, now.Add(-time.Minute)
	lines := DailySummary(in, now).Lines
	wantLines := []string{
		"🔴 *CRIT* `x` crit (for 0s)",
		"⚠️ *WARN* `w` warn (for 2h)",
		"✅ *2 checks OK* · SpectreClient trust 8h21m · 0 open packets · ETH wallet 1 ETH",
		"❌ *Error:* `d` (" + strings.Repeat("e", 120) + "…)",
		"⛔ *Not run, endpoint down:* `f`",
		"⏳ *Not run yet:* `g`",
		"⏸ *Skipped:* `c`",
		"⏹ *Off:* `h`",
		"_Bot v1 · up 1m_",
	}
	if strings.Join(lines, "\n") != strings.Join(wantLines, "\n") {
		t.Errorf("with problems:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(wantLines, "\n"))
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
