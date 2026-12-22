package notify

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// MaxMessageChars bounds one message's plain text. Slack shows long messages
// truncated; a round with more alerts is split over several messages.
const MaxMessageChars = 3500

// Severity names, as checks.Severity prints them.
const (
	SevOK   = "OK"
	SevInfo = "INFO"
	SevWarn = "WARN"
	SevCrit = "CRIT"
)

// Kind is why an alert line is sent.
type Kind int

const (
	Firing   Kind = iota // started firing
	Changed              // still firing, severity changed
	Repeat               // still firing, repeat_seconds passed
	Resolved             // cleared
	Event                // once: an event, sent once
)

// Line is one alert line of a round's message.
type Line struct {
	Kind     Kind
	Check    string
	Severity string
	Previous string // Changed: the severity sent before
	Message  string
	Since    time.Time
}

// Urgent reports whether the line asks for @here.
func (l Line) Urgent() bool {
	return l.Kind != Resolved && l.Severity == SevCrit
}

// Format prints one line, now for the age of Repeat and Resolved.
func (l Line) Format(now time.Time) string {
	switch l.Kind {
	case Resolved:
		return fmt.Sprintf("✅ RESOLVED [%s] %s (fired for %s)", l.Check, l.Message, age(now.Sub(l.Since)))
	case Changed:
		return fmt.Sprintf("%s %s (was %s) [%s] %s", icon(l.Severity), l.Severity, l.Previous, l.Check, l.Message)
	case Repeat:
		return fmt.Sprintf("%s %s [%s] %s (firing for %s)", icon(l.Severity), l.Severity, l.Check, l.Message, age(now.Sub(l.Since)))
	default:
		return fmt.Sprintf("%s %s [%s] %s", icon(l.Severity), l.Severity, l.Check, l.Message)
	}
}

func icon(sev string) string {
	switch sev {
	case SevCrit:
		return "🔴"
	case SevWarn:
		return "⚠️"
	case SevInfo:
		return "ℹ️"
	default:
		return "•"
	}
}

func age(d time.Duration) string {
	if d < time.Minute {
		return d.Round(time.Second).String()
	}
	s := strings.TrimSuffix(d.Round(time.Minute).String(), "0s")
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// Chunk is one message of a round and the indexes of the lines it carries.
type Chunk struct {
	Message Message
	Lines   []int
}

// AlertMessages packs a round's lines into messages of at most
// MaxMessageChars, in order. A line too long for one message is cut.
func AlertMessages(title string, lines []Line, now time.Time, mention bool) []Chunk {
	var out []Chunk
	var cur *Chunk
	size := 0
	for i, l := range lines {
		text := l.Format(now)
		if room := MaxMessageChars - len(title) - 16; len(text) > room {
			text = cutUTF8(text, room) + "…"
		}
		if cur == nil || size+len(text)+1 > MaxMessageChars {
			out = append(out, Chunk{Message: Message{Title: title}})
			cur = &out[len(out)-1]
			size = len(title) + 16
		}
		cur.Message.Lines = append(cur.Message.Lines, text)
		cur.Lines = append(cur.Lines, i)
		if mention && l.Urgent() {
			cur.Message.Mention = true
		}
		size += len(text) + 1
	}
	return out
}

func cutUTF8(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	for n > 0 && n < len(s) && (s[n]&0xC0) == 0x80 {
		n--
	}
	return s[:n]
}

// CheckLine is one check's state for the startup message and daily summary.
type CheckLine struct {
	Name   string
	State  string // ok | firing | skipped | error | disabled | blocked | pending
	Detail string // skip reason, error, down endpoints
}

// StartupInfo feeds the startup message.
type StartupInfo struct {
	Version    string
	Label      string // the relay path, by its chains
	Clients    string // on which chain each client id lives
	ConfigPath string
	ConfigSHA  string
	Apps       []string
	Checks     []CheckLine
}

// Startup builds the startup message: which checks run, which are skipped.
func Startup(in StartupInfo) Message {
	m := Message{Title: fmt.Sprintf("aio-bot %s started · %s", in.Version, in.Label)}
	if in.Clients != "" {
		m.Lines = append(m.Lines, "Clients: "+in.Clients)
	}
	m.Lines = append(m.Lines, fmt.Sprintf("Config: %s (sha256 %s)", in.ConfigPath, short(in.ConfigSHA)))
	apps := "none (log only)"
	if len(in.Apps) > 0 {
		apps = strings.Join(in.Apps, ", ")
	}
	m.Lines = append(m.Lines, "Apps: "+apps)
	var on, disabled []string
	var skipped []string
	for _, c := range in.Checks {
		switch c.State {
		case "disabled":
			disabled = append(disabled, c.Name)
		case "skipped":
			skipped = append(skipped, fmt.Sprintf("  - %s: %s", c.Name, c.Detail))
		default:
			on = append(on, c.Name)
		}
	}
	m.Lines = append(m.Lines, fmt.Sprintf("Checks on (%d): %s", len(on), strings.Join(on, ", ")))
	if len(skipped) > 0 {
		m.Lines = append(m.Lines, fmt.Sprintf("Skipped (%d):", len(skipped)))
		m.Lines = append(m.Lines, skipped...)
	}
	if len(disabled) > 0 {
		m.Lines = append(m.Lines, fmt.Sprintf("Disabled (%d): %s", len(disabled), strings.Join(disabled, ", ")))
	}
	return m
}

// FiringAlert is one firing alert for the daily summary.
type FiringAlert struct {
	Check    string
	Severity string
	Message  string
	Since    time.Time
}

// Format prints the alert, now for its age.
func (a FiringAlert) Format(now time.Time) string {
	return fmt.Sprintf("%s %s [%s] %s (for %s)", icon(a.Severity), a.Severity, a.Check, a.Message, age(now.Sub(a.Since)))
}

// Age prints a duration the way alert lines do: "40s", "45m", "3h", "2h15m".
func Age(d time.Duration) string { return age(d) }

// StatusLine is one OK finding: a check's status line (e.g. trust left).
type StatusLine struct {
	Check   string
	Message string
}

// SummaryInfo feeds the daily summary.
type SummaryInfo struct {
	Version   string
	Label     string // the relay path, by its chains
	Clients   string // on which chain each client id lives
	StartedAt time.Time
	Rounds    uint64
	Firing    []FiringAlert
	Status    []StatusLine
	Checks    []CheckLine
}

// DailySummary builds the daily message. Its absence on a day means the bot
// itself is dead.
func DailySummary(in SummaryInfo, now time.Time) Message {
	m := Message{Title: fmt.Sprintf("aio-bot daily summary · %s", in.Label)}
	if in.Clients != "" {
		m.Lines = append(m.Lines, "Clients: "+in.Clients)
	}
	firing := append([]FiringAlert(nil), in.Firing...)
	sort.SliceStable(firing, func(i, j int) bool { return rank(firing[i].Severity) > rank(firing[j].Severity) })
	if len(firing) == 0 {
		m.Lines = append(m.Lines, "Firing: none")
	} else {
		m.Lines = append(m.Lines, fmt.Sprintf("Firing (%d):", len(firing)))
		for _, a := range firing {
			m.Lines = append(m.Lines, "  "+a.Format(now))
		}
	}
	if len(in.Status) > 0 {
		m.Lines = append(m.Lines, "Status:")
		for _, s := range in.Status {
			m.Lines = append(m.Lines, fmt.Sprintf("  [%s] %s", s.Check, s.Message))
		}
	}
	for _, state := range []string{"skipped", "error", "blocked", "disabled"} {
		var names []string
		for _, c := range in.Checks {
			if c.State != state {
				continue
			}
			if c.Detail != "" && state != "disabled" {
				names = append(names, fmt.Sprintf("%s (%s)", c.Name, c.Detail))
			} else {
				names = append(names, c.Name)
			}
		}
		if len(names) > 0 {
			m.Lines = append(m.Lines, fmt.Sprintf("%s%s (%d): %s", strings.ToUpper(state[:1]), state[1:], len(names), strings.Join(names, "; ")))
		}
	}
	m.Lines = append(m.Lines, fmt.Sprintf("Bot %s up since %s, %d rounds", in.Version, in.StartedAt.UTC().Format("2006-01-02 15:04 UTC"), in.Rounds))
	return m
}

// Test is the notify-test message.
func Test(label string) Message {
	return Message{
		Title: "aio-bot test message · " + label,
		Lines: []string{"If you can read this, aio-bot can post here."},
	}
}

func rank(sev string) int {
	switch sev {
	case SevCrit:
		return 3
	case SevWarn:
		return 2
	case SevInfo:
		return 1
	default:
		return 0
	}
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
