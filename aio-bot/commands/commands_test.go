package commands

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"aio-bot/checks"
	"aio-bot/engine"
	"aio-bot/notify"
)

var now = time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

func snapshot() engine.Snapshot {
	return engine.Snapshot{
		Version:   "v1",
		RelayPath: "08-wasm-1 <-> client-0",
		Label:     "cosmos-1 <-> Sepolia (11155111)",
		Clients:   "08-wasm-1 on cosmos-1, client-0 on Sepolia (11155111)",
		StartedAt: now.Add(-26 * time.Hour),
		LastRound: now.Add(-40 * time.Second),
		Rounds:    1500,
		Checks: []engine.CheckView{
			{Name: "eth_client_expiry", State: engine.StateOK, LastRun: now.Add(-40 * time.Second),
				Findings: []checks.Finding{{Key: "expiry", Severity: checks.OK, Message: "ETH client: 7h left"}}},
			{Name: "gas_above_cap", State: engine.StateSkipped, SkipReason: "no gas cap set"},
			{Name: "packet_stuck", State: engine.StateFiring, Severity: "WARN", LastRun: now.Add(-40 * time.Second),
				Findings: []checks.Finding{
					{Key: "cosmos->eth/7", Severity: checks.WARN, Message: "packet 7 not received after 45m"},
					{Key: "open", Severity: checks.OK, Message: "1 open packet"},
				}},
			{Name: "packet_timeout_unrefunded", State: engine.StateOK},
			{Name: "prover_down", State: engine.StateError, Error: "dial prover: " + strings.Repeat("x", 300)},
			{Name: "paused", State: engine.StateDisabled},
		},
		Alerts: []engine.AlertView{
			{Check: "packet_stuck", Key: "cosmos->eth/7", Severity: "WARN", Message: "packet 7 not received after 45m", Since: now.Add(-3 * time.Hour)},
		},
	}
}

func TestBareMentionIsHelp(t *testing.T) {
	for _, text := range []string{"", "   ", "help", "HELP", "help?", "`help`", "*help*"} {
		m := Reply(snapshot(), text, now)
		if !strings.HasPrefix(m.Title, "aio-bot help") || !strings.Contains(m.Text(), "`check <name>`") {
			t.Errorf("%q: %q", text, m.Text())
		}
		if strings.Contains(m.Text(), "don't know") {
			t.Errorf("%q answered as unknown", text)
		}
	}
}

func TestUnknownCommandGetsHelp(t *testing.T) {
	m := Reply(snapshot(), "hey there", now)
	if m.Lines[0] != `I don't know "hey".` || !strings.Contains(m.Text(), "`status`") {
		t.Errorf("%q", m.Text())
	}
	if m.Mention {
		t.Error("a reply must never @here")
	}
}

func TestStatus(t *testing.T) {
	m := Reply(snapshot(), "Status", now)
	text := m.Text()
	for _, want := range []string{
		"aio-bot status · cosmos-1 <-> Sepolia (11155111)",
		"• *Clients:* 08-wasm-1 on cosmos-1, client-0 on Sepolia (11155111)",
		"• *Firing (1):*",
		"    ◦ ⚠️ *WARN* `packet_stuck` packet 7 not received after 45m (for 3h)",
		"    ◦ `eth_client_expiry` ETH client: 7h left",
		"• *Skipped (1):*\n    ◦ `gas_above_cap`: no gas cap set",
		"• *Off (1):* `paused`",
		"1500 rounds",
		"• *Last round:* 2026-12-22 09:59:20 UTC (40s ago)",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("status has no %q:\n%s", want, text)
		}
	}

	fresh := snapshot()
	fresh.LastRound = time.Time{}
	if m := Reply(fresh, "status", now); !strings.Contains(m.Text(), "• No round has run yet") {
		t.Errorf("before the first round: %s", m.Text())
	}
}

func TestAlerts(t *testing.T) {
	m := Reply(snapshot(), "alerts", now)
	if len(m.Lines) != 2 || m.Lines[0] != "*Firing (1):*" || !strings.HasPrefix(m.Lines[1], "⚠️ *WARN* `packet_stuck`") {
		t.Errorf("%q", m.Lines)
	}
	quiet := snapshot()
	quiet.Alerts = nil
	if m := Reply(quiet, "alerts", now); len(m.Lines) != 1 || m.Lines[0] != "No alert firing" {
		t.Errorf("%q", m.Lines)
	}
}

func TestCheckList(t *testing.T) {
	m := Reply(snapshot(), "checks", now)
	if m.Lines[0] != "*6 checks:* 1 firing, 1 error, 2 ok, 1 skipped, 1 disabled" {
		t.Errorf("counts: %q", m.Lines[0])
	}
	text := m.Text()
	for _, want := range []string{
		"• `packet_stuck`: firing WARN",
		"• `gas_above_cap`: skipped (no gas cap set)",
		"• `paused`: disabled",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("checks has no %q:\n%s", want, text)
		}
	}
	for _, l := range m.Lines {
		if strings.HasPrefix(l, "• `prover_down`") && len(l) > 140 {
			t.Errorf("long error not cut in the list: %d chars", len(l))
		}
	}
}

func TestCheckDetail(t *testing.T) {
	m := Reply(snapshot(), "check Packet_Stuck", now)
	want := []string{
		"• *State:* firing WARN",
		"• *Last run:* 2026-12-22 09:59:20 UTC (40s ago)",
		"• *Findings of its last good run:*",
		"    ◦ *WARN* packet 7 not received after 45m (firing for 3h)",
		"    ◦ *OK* 1 open packet",
	}
	if m.Title != "aio-bot check packet_stuck · cosmos-1 <-> Sepolia (11155111)" || fmt.Sprint(m.Lines) != fmt.Sprint(want) {
		t.Errorf("%s\n%q", m.Title, m.Lines)
	}

	for text, want := range map[string]string{
		"check":                     "Which check?",
		"check packet":              "Did you mean `packet_stuck`, `packet_timeout_unrefunded`?",
		"check nope":                "`checks` lists them all",
		"check gas_above_cap":       "• *Skipped:* no gas cap set",
		"check prover_down":         "• *Error:* dial prover: xxx",
		"check paused":              "Turned off in alerts.json",
		"check `eth_client_expiry`": "    ◦ *OK* ETH client: 7h left",
	} {
		if m := Reply(snapshot(), text, now); !strings.Contains(m.Text(), want) {
			t.Errorf("%q: no %q in\n%s", text, want, m.Text())
		}
	}
}

func TestReplyFitsOneMessage(t *testing.T) {
	snap := snapshot()
	for i := range 200 {
		snap.Alerts = append(snap.Alerts, engine.AlertView{
			Check: "packet_stuck", Key: fmt.Sprint(i), Severity: "WARN", Message: strings.Repeat("y", 80), Since: now,
		})
	}
	m := Reply(snap, "alerts", now)
	if n := len(m.Text()); n > notify.MaxMessageChars {
		t.Fatalf("reply is %d chars", n)
	}
	if last := m.Lines[len(m.Lines)-1]; !strings.Contains(last, "more lines") {
		t.Errorf("last line %q", last)
	}
}
