// Package commands answers what a person asks the bot in chat: the text after
// an @mention. A bare mention asks for help. A reply only reads the engine's
// snapshot, so asking never touches a chain.
package commands

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"aio-bot/checks"
	"aio-bot/engine"
	"aio-bot/notify"
)

// trimmed comes off each word, so "status?", "*status*" and "`status`" work.
const trimmed = "?!.,:;`*_~\"'"

const (
	maxLineChars   = 600 // one line, e.g. a long check error
	listErrorChars = 100 // a check's detail in the checks list
)

// Reply answers text: the message without the mention of the bot, as plain
// text. Unknown commands get the help.
func Reply(snap engine.Snapshot, text string, now time.Time) notify.Message {
	words := strings.Fields(text)
	cmd := ""
	if len(words) > 0 {
		cmd = word(words[0])
		words = words[1:]
	}
	var m notify.Message
	switch cmd {
	case "", "help":
		m = help(snap)
	case "status":
		m = status(snap, now)
	case "alerts":
		m = alerts(snap, now)
	case "checks":
		m = checkList(snap)
	case "check":
		m = checkDetail(snap, words, now)
	default:
		m = help(snap)
		m.Lines = append([]string{fmt.Sprintf("I don't know %q.", cmd)}, m.Lines...)
	}
	return fit(m)
}

func word(w string) string { return strings.ToLower(strings.Trim(w, trimmed)) }

func help(snap engine.Snapshot) notify.Message {
	return notify.Message{
		Title: "aio-bot help · " + snap.Label,
		Lines: []string{
			"I watch this relay path and post its alerts here. Mention me with a command:",
			"• `status`: firing alerts, what each check sees, skipped checks",
			"• `alerts`: firing alerts only",
			"• `checks`: every check and its state",
			"• `check <name>`: one check in detail, e.g. `check spectre_client_expiry`",
			"• `help`: this list",
		},
	}
}

func status(snap engine.Snapshot, now time.Time) notify.Message {
	m := notify.Status(snap.SummaryInfo(), now)
	if snap.LastRound.IsZero() {
		m.Lines = append(m.Lines, "• No round has run yet")
	} else {
		m.Lines = append(m.Lines, notify.Item("Last round", when(snap.LastRound, now)))
	}
	return m
}

func alerts(snap engine.Snapshot, now time.Time) notify.Message {
	m := notify.Message{Title: "aio-bot alerts · " + snap.Label}
	if len(snap.Alerts) == 0 {
		m.Lines = []string{"No alert firing"}
		return m
	}
	m.Lines = append(m.Lines, fmt.Sprintf("*Firing (%d):*", len(snap.Alerts)))
	for _, a := range snap.Alerts { // CRIT first
		f := notify.FiringAlert{Check: a.Check, Severity: a.Severity, Message: a.Message, Since: a.Since}
		m.Lines = append(m.Lines, f.Format(now))
	}
	return m
}

var stateOrder = []string{
	engine.StateFiring, engine.StateError, engine.StateBlocked, engine.StateOK,
	engine.StatePending, engine.StateSkipped, engine.StateDisabled,
}

func checkList(snap engine.Snapshot) notify.Message {
	m := notify.Message{Title: "aio-bot checks · " + snap.Label}
	counts := map[string]int{}
	var lines []string
	for _, c := range snap.Checks {
		counts[c.State]++
		line := "• " + notify.Code(c.Name) + ": " + state(c)
		if d := detail(c); d != "" {
			line += " (" + clip(d, listErrorChars) + ")"
		}
		lines = append(lines, line)
	}
	var parts []string
	for _, st := range stateOrder {
		if counts[st] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", counts[st], st))
		}
	}
	m.Lines = append([]string{fmt.Sprintf("*%d checks:* %s", len(snap.Checks), strings.Join(parts, ", "))}, lines...)
	return m
}

func checkDetail(snap engine.Snapshot, args []string, now time.Time) notify.Message {
	m := notify.Message{Title: "aio-bot check · " + snap.Label}
	name := ""
	if len(args) > 0 {
		name = word(args[0])
	}
	if name == "" {
		m.Lines = []string{"Which check? For example `check packet_stuck`. `checks` lists them all."}
		return m
	}
	var c *engine.CheckView
	var near []string
	for i := range snap.Checks {
		switch n := snap.Checks[i].Name; {
		case n == name:
			c = &snap.Checks[i]
		case strings.Contains(n, name):
			near = append(near, "`"+n+"`")
		}
	}
	if c == nil {
		line := fmt.Sprintf("No check named %q.", name)
		if len(near) > 0 {
			line += " Did you mean " + strings.Join(near, ", ") + "?"
		} else {
			line += " `checks` lists them all."
		}
		m.Lines = []string{line}
		return m
	}

	m.Title = fmt.Sprintf("aio-bot check %s · %s", c.Name, snap.Label)
	m.Lines = append(m.Lines, notify.Item("State", state(*c)))
	switch {
	case c.State == engine.StateDisabled:
		m.Lines = append(m.Lines, "• Turned off in alerts.json")
	case c.State == engine.StatePending:
		m.Lines = append(m.Lines, "• Not run yet")
	case c.SkipReason != "":
		m.Lines = append(m.Lines, notify.Item("Skipped", c.SkipReason))
	case c.Error != "":
		m.Lines = append(m.Lines, notify.Item("Error", c.Error))
	}
	if !c.LastRun.IsZero() {
		m.Lines = append(m.Lines, notify.Item("Last run", when(c.LastRun, now)))
	}
	if len(c.Findings) == 0 {
		return m
	}
	since := map[string]time.Time{}
	for _, a := range snap.Alerts {
		if a.Check == c.Name {
			since[a.Key] = a.Since
		}
	}
	m.Lines = append(m.Lines, notify.Item("Findings of its last good run", ""))
	for _, f := range c.Findings {
		line := notify.SubItem(fmt.Sprintf("*%s* %s", f.Severity, f.Message))
		if s, ok := since[f.Key]; ok && f.Severity != checks.OK {
			line += " (firing for " + notify.Age(now.Sub(s)) + ")"
		}
		if f.Once {
			line += " (event, sent once)"
		}
		m.Lines = append(m.Lines, line)
	}
	return m
}

// state is the check's state, with the severity of its firing alerts.
func state(c engine.CheckView) string {
	if c.Severity != "" {
		return c.State + " " + c.Severity
	}
	return c.State
}

func detail(c engine.CheckView) string {
	if c.SkipReason != "" {
		return c.SkipReason
	}
	return c.Error
}

func when(t, now time.Time) string {
	return fmt.Sprintf("%s (%s ago)", t.UTC().Format("2006-01-02 15:04:05 UTC"), notify.Age(now.Sub(t)))
}

// fit keeps a reply within one chat message: long lines are cut, and lines
// past the limit are replaced by a count.
func fit(m notify.Message) notify.Message {
	room := notify.MaxMessageChars - len(m.Title) - 64
	lines := make([]string, 0, len(m.Lines))
	for i, l := range m.Lines {
		l = clip(l, maxLineChars)
		if room -= len(l) + 1; room < 0 {
			lines = append(lines, fmt.Sprintf("… %d more lines (gRPC Status has them all)", len(m.Lines)-i))
			break
		}
		lines = append(lines, l)
	}
	m.Lines = lines
	return m
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}
