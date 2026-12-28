package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"aio-bot/chain"
	"aio-bot/checks"
	"aio-bot/config"
	"aio-bot/notify"
)

// fakeCheck returns what the test sets; it never touches a chain.
type fakeCheck struct {
	name     string
	needs    []chain.Endpoint
	initErr  error
	mu       sync.Mutex
	findings []checks.Finding
	err      error
	panics   bool
	runs     int
}

func (c *fakeCheck) Name() string                           { return c.name }
func (c *fakeCheck) Defaults() json.RawMessage              { return json.RawMessage(`{}`) }
func (c *fakeCheck) Init(*chain.Env, json.RawMessage) error { return c.initErr }
func (c *fakeCheck) Needs() []chain.Endpoint                { return c.needs }
func (c *fakeCheck) Err() error                             { c.mu.Lock(); defer c.mu.Unlock(); return c.err }
func (c *fakeCheck) set(err error, f ...checks.Finding) {
	c.mu.Lock()
	c.err, c.findings = err, f
	c.mu.Unlock()
}
func (c *fakeCheck) Run(context.Context) []checks.Finding {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.runs++
	if c.panics {
		panic("boom")
	}
	return append([]checks.Finding(nil), c.findings...)
}

// fakeProber also reports down endpoints.
type fakeProber struct {
	fakeCheck
	down []chain.Endpoint
}

func (p *fakeProber) DownEndpoints() []chain.Endpoint { return p.down }

type fakeApp struct {
	mu      sync.Mutex
	fail    bool
	partial bool // delivered, but one destination refused it
	msgs    []notify.Message
}

func (a *fakeApp) Name() string { return "fake" }
func (a *fakeApp) Send(_ context.Context, m notify.Message) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fail {
		return errors.New("app down")
	}
	a.msgs = append(a.msgs, m)
	if a.partial {
		return &notify.PartialError{Err: errors.New("channel C2: not_in_channel")}
	}
	return nil
}

func (a *fakeApp) take() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, m := range a.msgs {
		out = append(out, m.Text())
	}
	a.msgs = nil
	return out
}

type harness struct {
	t     *testing.T
	now   time.Time
	app   *fakeApp
	state *State
	path  string
	eng   *Engine
}

const testURL = "https://eth.example/v2/SECRETKEY"

func newHarness(t *testing.T, alertsJSON string, cs ...checks.Check) *harness {
	t.Helper()
	h := &harness{t: t, now: time.Date(2026, 12, 21, 1, 0, 0, 0, time.UTC), app: &fakeApp{}}
	h.path = filepath.Join(t.TempDir(), "state.json")
	h.start(alertsJSON, cs...)
	return h
}

func (h *harness) start(alertsJSON string, cs ...checks.Check) {
	h.t.Helper()
	al, err := config.ParseAlerts([]byte(alertsJSON))
	if err != nil {
		h.t.Fatal(err)
	}
	if h.state, err = LoadState(h.path, false); err != nil {
		h.t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h.eng, err = New(Options{
		Relayer:  &config.Relayer{Path: "cfg", EthRPCURL: testURL, TmRPCURL: "http://cosmos:26657", CosmosWasmClientID: "08-wasm-1", ICS26ClientID: "client-0"},
		Alerts:   al,
		State:    h.state,
		Env:      &chain.Env{},
		Notifier: notify.New(log, h.app),
		Log:      log,
		Version:  "test",
		Now:      func() time.Time { return h.now },
	}, cs)
	if err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) round(advance time.Duration) []string {
	h.t.Helper()
	h.now = h.now.Add(advance)
	h.eng.Round(context.Background())
	return h.app.take()
}

func (h *harness) check(name string) CheckView {
	for _, c := range h.eng.Snapshot().Checks {
		if c.Name == name {
			return c
		}
	}
	h.t.Fatalf("no check %s", name)
	return CheckView{}
}

func expectOne(t *testing.T, msgs []string, wants ...string) {
	t.Helper()
	if len(msgs) != 1 {
		t.Fatalf("%d messages, want 1: %q", len(msgs), msgs)
	}
	for _, w := range wants {
		if !strings.Contains(msgs[0], w) {
			t.Fatalf("message lacks %q:\n%s", w, msgs[0])
		}
	}
}

func expectNone(t *testing.T, msgs []string) {
	t.Helper()
	if len(msgs) != 0 {
		t.Fatalf("want no message, got %q", msgs)
	}
}

const quiet = `{"notify":{"startup_message":false,"daily_summary":false}}`

func TestAlertLifecycle(t *testing.T) {
	c := &fakeCheck{name: "c"}
	h := newHarness(t, quiet, c)

	c.set(nil, checks.Finding{Key: "k", Severity: checks.OK, Message: "fine"})
	expectNone(t, h.round(0))
	if got := h.check("c").State; got != StateOK {
		t.Fatalf("state %s", got)
	}

	c.set(nil, checks.Finding{Key: "k", Severity: checks.WARN, Message: "low"})
	expectOne(t, h.round(time.Minute), "*WARN* `c` low")
	if v := h.check("c"); v.State != StateFiring || v.Severity != "WARN" {
		t.Fatalf("view %+v", v)
	}
	expectNone(t, h.round(time.Minute)) // still firing, before repeat_seconds

	expectOne(t, h.round(2*time.Hour), "*WARN* `c` low (firing for 2h")

	c.set(nil, checks.Finding{Key: "k", Severity: checks.CRIT, Message: "very low"})
	msgs := h.round(time.Minute)
	expectOne(t, msgs, "*CRIT* (was WARN) `c` very low", "@here")

	c.set(nil)
	expectOne(t, h.round(time.Minute), "*RESOLVED* `c` very low")
	if len(h.eng.Snapshot().Alerts) != 0 {
		t.Fatal("alert left after resolve")
	}
	expectNone(t, h.round(time.Minute))
}

func TestFailedSendIsRetried(t *testing.T) {
	c := &fakeCheck{name: "c"}
	h := newHarness(t, quiet, c)
	c.set(nil, checks.Finding{Key: "k", Severity: checks.CRIT, Message: "bad"})
	h.app.fail = true
	expectNone(t, h.round(0))
	if a := h.eng.Snapshot().Alerts; len(a) != 1 || !a[0].LastSent.IsZero() {
		t.Fatalf("alerts %+v", a)
	}
	h.app.fail = false
	expectOne(t, h.round(time.Minute), "*CRIT* `c` bad")
	expectNone(t, h.round(time.Minute))

	// Resolved never told to anyone is dropped silently; one that fired is told.
	h.app.fail = true
	c.set(nil)
	expectNone(t, h.round(time.Minute))
	h.app.fail = false
	expectOne(t, h.round(time.Minute), "*RESOLVED* `c` bad")
}

// A destination that keeps refusing (a channel the app was never invited to)
// must not make the others get the same alert and summary every round.
func TestPartialSendIsNotRetried(t *testing.T) {
	c := &fakeCheck{name: "c"}
	h := newHarness(t, `{"notify":{"startup_message":false}}`, c) // 01:00, summary at 08:00
	h.app.partial = true
	c.set(nil, checks.Finding{Key: "k", Severity: checks.CRIT, Message: "bad"})
	expectOne(t, h.round(0), "*CRIT* `c` bad")
	if a := h.eng.Snapshot().Alerts; len(a) != 1 || a[0].LastSent.IsZero() {
		t.Fatalf("alert not recorded as sent: %+v", a)
	}
	expectNone(t, h.round(time.Minute))
	// 08:01: the 2 h repeat and the daily summary, each once.
	msgs := h.round(7 * time.Hour)
	if len(msgs) != 2 || !strings.Contains(msgs[0], "*CRIT* `c` bad (firing for") || !strings.Contains(msgs[1], "daily summary") {
		t.Fatalf("messages %q", msgs)
	}
	expectNone(t, h.round(time.Minute))
}

func TestResolvedNeverSentIsDropped(t *testing.T) {
	c := &fakeCheck{name: "c"}
	h := newHarness(t, quiet, c)
	h.app.fail = true
	c.set(nil, checks.Finding{Key: "k", Severity: checks.WARN, Message: "blip"})
	h.round(0)
	c.set(nil)
	h.round(time.Minute)
	h.app.fail = false
	expectNone(t, h.round(time.Minute))
}

func TestOnceSentOnceAndKeptUntilDelivered(t *testing.T) {
	c := &fakeCheck{name: "ev"}
	h := newHarness(t, quiet, c)
	ev := checks.Finding{Key: "tx1", Severity: checks.WARN, Message: "reverted", Once: true}

	h.app.fail = true
	c.set(nil, ev)
	h.round(0)
	c.set(nil) // the check's cursor moved on: it never returns the event again
	h.round(time.Minute)
	h.app.fail = false
	expectOne(t, h.round(time.Minute), "*WARN* `ev` reverted")

	c.set(nil, ev) // a rescan of the same event
	expectNone(t, h.round(time.Minute))
	if len(h.eng.Snapshot().Alerts) != 0 {
		t.Fatal("a once finding became a firing alert")
	}
}

func TestCheckErrorAlert(t *testing.T) {
	c := &fakeCheck{name: "c"}
	h := newHarness(t, quiet, c)
	c.set(nil, checks.Finding{Key: "k", Severity: checks.WARN, Message: "low"})
	expectOne(t, h.round(0), "*WARN* `c` low")

	c.set(errors.New("rpc error calling " + testURL))
	for i := 1; i < errorRoundsBeforeAlert; i++ {
		expectNone(t, h.round(time.Minute))
	}
	if v := h.check("c"); v.State != StateError || strings.Contains(v.Error, "SECRETKEY") {
		t.Fatalf("view %+v", v)
	}
	msgs := h.round(time.Minute)
	expectOne(t, msgs, "`c` check failed 5 rounds in a row", "https://eth.example")
	if strings.Contains(msgs[0], "SECRETKEY") {
		t.Fatalf("URL key leaked: %s", msgs[0])
	}
	if a := h.eng.Snapshot().Alerts; len(a) != 2 {
		t.Fatalf("the failing check's alert was dropped: %+v", a)
	}

	c.set(nil, checks.Finding{Key: "k", Severity: checks.WARN, Message: "low"})
	expectOne(t, h.round(time.Minute), "*RESOLVED* `c` check failed")
	if a := h.eng.Snapshot().Alerts; len(a) != 1 || a[0].Key != "k" {
		t.Fatalf("alerts %+v", a)
	}
}

func TestBlockedCheckKeepsAlerts(t *testing.T) {
	probe := &fakeProber{fakeCheck: fakeCheck{name: "endpoint_down"}}
	c := &fakeCheck{name: "c", needs: []chain.Endpoint{chain.EthRPC}}
	other := &fakeCheck{name: "d", needs: []chain.Endpoint{chain.CosmosRPC}}
	h := newHarness(t, quiet, probe, c, other)

	c.set(nil, checks.Finding{Key: "k", Severity: checks.WARN, Message: "low"})
	expectOne(t, h.round(0), "`c` low")

	probe.down = []chain.Endpoint{chain.EthRPC}
	probe.set(nil, checks.Finding{Key: string(chain.EthRPC), Severity: checks.CRIT, Message: "eth down"})
	c.set(nil) // would resolve if it ran
	runs := c.runs
	expectOne(t, h.round(3*time.Hour), "`endpoint_down` eth down")
	if c.runs != runs {
		t.Fatal("blocked check ran")
	}
	if other.runs != 2 {
		t.Fatalf("unrelated check ran %d times, want 2", other.runs)
	}
	if v := h.check("c"); v.State != StateBlocked || !strings.Contains(v.Error, "eth_rpc_url") || v.Severity != "WARN" {
		t.Fatalf("view %+v", v)
	}

	probe.down = nil
	probe.set(nil)
	msgs := h.round(time.Minute)
	expectOne(t, msgs, "*RESOLVED* `endpoint_down`", "*RESOLVED* `c` low")
}

func TestSuppressOff(t *testing.T) {
	probe := &fakeProber{fakeCheck: fakeCheck{name: "endpoint_down"}, down: []chain.Endpoint{chain.EthRPC}}
	c := &fakeCheck{name: "c", needs: []chain.Endpoint{chain.EthRPC}}
	h := newHarness(t, `{"notify":{"startup_message":false,"daily_summary":false,"suppress_when_endpoint_down":false}}`, probe, c)
	h.round(0)
	if c.runs != 1 {
		t.Fatal("check held back with suppress_when_endpoint_down off")
	}
}

func TestStateSurvivesRestart(t *testing.T) {
	c := &fakeCheck{name: "c"}
	h := newHarness(t, quiet, c)
	c.set(nil, checks.Finding{Key: "k", Severity: checks.CRIT, Message: "bad"},
		checks.Finding{Key: "e", Severity: checks.INFO, Message: "event", Once: true})
	if msgs := h.round(0); len(msgs) != 1 {
		t.Fatalf("%q", msgs)
	}
	if err := h.state.Save("c", map[string]int{"cursor": 42}); err != nil {
		t.Fatal(err)
	}
	if err := h.state.Commit(h.now); err != nil {
		t.Fatal(err)
	}

	h.start(quiet, c) // restart: same state file
	expectNone(t, h.round(time.Minute))
	var cur map[string]int
	if ok, err := h.state.Load("c", &cur); !ok || err != nil || cur["cursor"] != 42 {
		t.Fatalf("check data %v %v %v", cur, ok, err)
	}
}

func TestStartupCleanupDropsAlertsOfChecksThatDoNotRun(t *testing.T) {
	c := &fakeCheck{name: "c"}
	d := &fakeCheck{name: "d"}
	h := newHarness(t, quiet, c, d)
	c.set(nil, checks.Finding{Key: "k", Severity: checks.WARN, Message: "x"})
	d.set(nil, checks.Finding{Key: "k", Severity: checks.WARN, Message: "y"})
	h.round(0)
	if err := h.state.Commit(h.now); err != nil {
		t.Fatal(err)
	}

	d2 := &fakeCheck{name: "d", initErr: checks.Skip("no wallet")}
	h.start(`{"checks":{"c":{"enabled":false}},"notify":{"startup_message":false,"daily_summary":false}}`, c, d2)
	if a := h.eng.Snapshot().Alerts; len(a) != 0 {
		t.Fatalf("alerts of a disabled and a skipped check kept: %+v", a)
	}
	if v := h.check("c"); v.State != StateDisabled {
		t.Fatalf("c %+v", v)
	}
	if v := h.check("d"); v.State != StateSkipped || v.SkipReason != "no wallet" {
		t.Fatalf("d %+v", v)
	}
	expectNone(t, h.round(time.Minute))
}

func TestResolvedMessageOff(t *testing.T) {
	c := &fakeCheck{name: "c"}
	h := newHarness(t, `{"notify":{"startup_message":false,"daily_summary":false,"resolved_message":false,"repeat_seconds":0,"mention_here_on_crit":false}}`, c)
	c.set(nil, checks.Finding{Key: "k", Severity: checks.CRIT, Message: "bad"})
	msgs := h.round(0)
	expectOne(t, msgs, "*CRIT* `c` bad")
	if strings.Contains(msgs[0], "@here") {
		t.Fatal("@here with mention_here_on_crit off")
	}
	expectNone(t, h.round(24*time.Hour)) // repeat off
	c.set(nil)
	expectNone(t, h.round(time.Minute))
	if len(h.eng.Snapshot().Alerts) != 0 {
		t.Fatal("alert left")
	}
}

func TestDailySummary(t *testing.T) {
	c := &fakeCheck{name: "spectre_client_expiry"}
	c.set(nil, checks.Finding{Key: "spectre", Severity: checks.OK, Message: "9h of trust left", Short: "SpectreClient trust 9h"})
	h := newHarness(t, `{"notify":{"startup_message":false}}`, c) // 01:00, summary at 08:00
	expectNone(t, h.round(0))
	expectNone(t, h.round(6*time.Hour)) // 07:00
	expectOne(t, h.round(time.Hour), "daily summary", "✅ *1 check OK* · SpectreClient trust 9h")
	expectNone(t, h.round(time.Hour))
	expectOne(t, h.round(23*time.Hour), "daily summary") // next day 08:00

	// First start after today's time: the first summary is tomorrow's.
	h2 := newHarness(t, `{"notify":{"startup_message":false}}`, &fakeCheck{name: "x"})
	h2.now = time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	h2.path = filepath.Join(t.TempDir(), "fresh.json")
	h2.start(`{"notify":{"startup_message":false}}`, &fakeCheck{name: "x"})
	expectNone(t, h2.round(0))
}

// The summary shows the round it is sent in. On the first round after a
// restart past the summary time, it once showed the snapshot New made: every
// check pending, no status line, 0 rounds.
func TestDailySummaryAfterRestart(t *testing.T) {
	c := &fakeCheck{name: "spectre_client_expiry"}
	c.set(nil, checks.Finding{Key: "spectre", Severity: checks.OK, Message: "9h of trust left", Short: "SpectreClient trust 9h"})
	alerts := `{"notify":{"startup_message":false}}`
	h := newHarness(t, alerts, c) // 01:00, summary at 08:00
	expectNone(t, h.round(0))
	expectOne(t, h.round(7*time.Hour), "daily summary") // day 1, 08:00

	h.now = h.now.Add(25 * time.Hour) // day 2, 09:00
	h.start(alerts, c)
	expectOne(t, h.round(0), "daily summary", "SpectreClient trust 9h", "_Bot test · up 0s_")
}

// A check that fails keeps its last good findings. Their Short must not reach
// the summary's ✅ line as if it were current: the client may have expired
// since.
func TestSummaryShortOnlyFromThisRound(t *testing.T) {
	c := &fakeCheck{name: "spectre_client_expiry"}
	c.set(nil, checks.Finding{Key: "spectre", Severity: checks.OK, Message: "20h of trust left (expires D 04:00 UTC)", Short: "SpectreClient trust 20h"})
	h := newHarness(t, quiet, c)
	h.round(0)
	in := h.eng.Snapshot().SummaryInfo()
	if len(in.Status) != 1 || in.Status[0].Short != "SpectreClient trust 20h" {
		t.Fatalf("good round: %+v", in.Status)
	}

	c.set(errors.New("rpc down"))
	h.round(time.Minute)
	in = h.eng.Snapshot().SummaryInfo()
	if len(in.Status) != 1 || in.Status[0].Short != "" || in.Status[0].Message != "20h of trust left (expires D 04:00 UTC)" {
		t.Fatalf("failed round: %+v", in.Status)
	}
	if text := notify.DailySummary(in, h.now).Text(); strings.Contains(text, "trust 20h") || !strings.Contains(text, "❌ *Error:* `spectre_client_expiry`") {
		t.Errorf("summary after a failed round:\n%s", text)
	}
}

func TestPanicIsAnError(t *testing.T) {
	c := &fakeCheck{name: "c", panics: true}
	h := newHarness(t, quiet, c)
	h.round(0)
	if v := h.check("c"); v.State != StateError || !strings.Contains(v.Error, "panic") {
		t.Fatalf("view %+v", v)
	}
}

func TestUnknownCheckAndBadInit(t *testing.T) {
	al, _ := config.ParseAlerts([]byte(`{"checks":{"nope":{}}}`))
	st, _ := LoadState(filepath.Join(t.TempDir(), "s.json"), false)
	opts := Options{Relayer: &config.Relayer{}, Alerts: al, State: st, Env: &chain.Env{}, Notifier: notify.New(slog.Default())}
	if _, err := New(opts, []checks.Check{&fakeCheck{name: "c"}}); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("unknown check: %v", err)
	}
	opts.Alerts, _ = config.ParseAlerts(nil)
	if _, err := New(opts, []checks.Check{&fakeCheck{name: "c", initErr: errors.New("bad param")}}); err == nil {
		t.Fatal("a bad Init did not stop startup")
	}
}

func TestStartupMessage(t *testing.T) {
	h := newHarness(t, `{"notify":{"daily_summary":false}}`, &fakeCheck{name: "a"}, &fakeCheck{name: "b", initErr: checks.Skip("no prover_addr")})
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Run sends the startup message, runs one round, then stops
	if err := h.eng.Run(ctx); err != nil {
		t.Fatal(err)
	}
	expectOne(t, h.app.take(), "started", "*Checks on:* 1", "`b`: no prover_addr")
}

func TestChainNamesInMessages(t *testing.T) {
	sepolia := chain.Names{Cosmos: "cosmos-1", ETH: "Sepolia (11155111)"}
	c := &fakeCheck{name: "c"}
	h := newHarness(t, quiet, c)
	calls := 0
	h.eng.opts.PathNames = func(context.Context) (chain.Names, error) {
		calls++
		if calls == 1 {
			return chain.Names{}, errors.New("dial " + testURL)
		}
		return sepolia, nil
	}

	// The read fails: messages keep the client ids.
	c.set(nil, checks.Finding{Key: "k", Severity: checks.WARN, Message: "low"})
	expectOne(t, h.round(0), "aio-bot · 08-wasm-1 <-> client-0")

	// Read: titles and the snapshot name the chains; gRPC keeps the client ids.
	c.set(nil, checks.Finding{Key: "k2", Severity: checks.WARN, Message: "lower"})
	expectOne(t, h.round(time.Minute), "aio-bot · cosmos-1 <-> Sepolia (11155111)")
	snap := h.eng.Snapshot()
	if snap.Label != "cosmos-1 <-> Sepolia (11155111)" || snap.Clients != "08-wasm-1 on cosmos-1, client-0 on Sepolia (11155111)" ||
		snap.RelayPath != "08-wasm-1 <-> client-0" {
		t.Errorf("snapshot label %q, clients %q, relay path %q", snap.Label, snap.Clients, snap.RelayPath)
	}
	h.round(time.Minute)
	if calls != 2 {
		t.Errorf("names read %d times, want 2: once known they are not read again", calls)
	}

	// Read before the startup message.
	h2 := newHarness(t, `{"notify":{"daily_summary":false}}`, &fakeCheck{name: "a"})
	h2.eng.opts.PathNames = func(context.Context) (chain.Names, error) { return sepolia, nil }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := h2.eng.Run(ctx); err != nil {
		t.Fatal(err)
	}
	expectOne(t, h2.app.take(), "aio-bot test started · cosmos-1 <-> Sepolia (11155111)\n• *Clients:* 08-wasm-1 on cosmos-1, client-0 on Sepolia (11155111)\n")
}

func TestStateFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	st, err := LoadState(path, false)
	if err != nil {
		t.Fatal(err)
	}
	st.f.OnceSent["old/x"] = time.Now().Add(-40 * 24 * time.Hour)
	st.f.OnceSent["new/x"] = time.Now()
	if err := st.Commit(time.Now()); err != nil {
		t.Fatal(err)
	}
	st2, err := LoadState(path, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st2.f.OnceSent["old/x"]; ok {
		t.Error("old once entry not pruned")
	}
	if _, ok := st2.f.OnceSent["new/x"]; !ok {
		t.Error("new once entry lost")
	}

	ro, _ := LoadState(filepath.Join(t.TempDir(), "ro.json"), true)
	if err := ro.Commit(time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadState(filepath.Join(t.TempDir(), "missing", "dir.json"), false); err != nil {
		t.Fatal("a missing file is not an error")
	}
	bad, _ := LoadState(filepath.Join(t.TempDir(), "missing", "dir.json"), false)
	if err := bad.Commit(time.Now()); err == nil {
		t.Fatal("commit into a missing directory succeeded")
	}
}

func TestRedactor(t *testing.T) {
	r := newRedactor("https://eth-sepolia.g.alchemy.com/v2/KEY123", "wss://u:pw@ws.example/x?key=1", "http://127.0.0.1:26657", "")
	in := `Post "https://eth-sepolia.g.alchemy.com/v2/KEY123": EOF; dial wss://u:pw@ws.example/x?key=1 failed; http://127.0.0.1:26657 ok`
	out := r.Replace(in)
	for _, secret := range []string{"KEY123", "pw", "key=1"} {
		if strings.Contains(out, secret) {
			t.Errorf("%q left in %q", secret, out)
		}
	}
	if !strings.Contains(out, "https://eth-sepolia.g.alchemy.com") || !strings.Contains(out, "http://127.0.0.1:26657") {
		t.Errorf("hosts lost: %q", out)
	}
}
