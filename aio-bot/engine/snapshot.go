package engine

import (
	"sort"
	"strings"
	"time"

	"aio-bot/chain"
	"aio-bot/checks"
	"aio-bot/notify"
)

// Snapshot is what the bot sees after its last round, for gRPC and the
// startup / summary messages. It is a copy: the caller may keep it.
type Snapshot struct {
	Version      string
	ConfigPath   string
	ConfigSHA256 string
	RelayPath    string // the two client ids, "<cosmos_wasm_client_id> <-> <ics26_client_id>"
	Label        string // the two chains once read, else RelayPath: what messages show
	Clients      string // on which chain each client id lives
	StartedAt    time.Time
	LastRound    time.Time // zero before the first round
	Rounds       uint64
	Checks       []CheckView
	Alerts       []AlertView // firing, CRIT first
}

// CheckView is one check's state.
type CheckView struct {
	Name       string
	State      string // ok | firing | skipped | error | disabled | blocked | pending
	Severity   string // highest firing severity; empty when none
	Findings   []checks.Finding
	LastRun    time.Time
	SkipReason string
	Error      string // state error: the error; state blocked: the down endpoints
}

// AlertView is one firing alert.
type AlertView struct {
	Check    string
	Key      string
	Severity string
	Message  string
	Since    time.Time
	LastSent time.Time // zero: no send succeeded yet
}

// SummaryInfo is the snapshot as the daily summary shows it.
func (s Snapshot) SummaryInfo() notify.SummaryInfo {
	in := notify.SummaryInfo{
		Version:   s.Version,
		Label:     s.Label,
		Clients:   s.Clients,
		StartedAt: s.StartedAt,
		Rounds:    s.Rounds,
	}
	for _, a := range s.Alerts {
		in.Firing = append(in.Firing, notify.FiringAlert{Check: a.Check, Severity: a.Severity, Message: a.Message, Since: a.Since})
	}
	for _, c := range s.Checks {
		detail := c.SkipReason
		if c.Error != "" {
			detail = c.Error
		}
		in.Checks = append(in.Checks, notify.CheckLine{Name: c.Name, State: c.State, Detail: detail})
		// A failed or blocked round keeps the last good run's findings. Their
		// Short ("trust 20h") carries no time of its own, so only a check that
		// ran this round feeds the summary's ✅ line.
		fresh := c.State == StateOK || c.State == StateFiring
		for _, f := range c.Findings {
			if f.Severity != checks.OK {
				continue
			}
			line := notify.StatusLine{Check: c.Name, Message: f.Message}
			if fresh {
				line.Short, line.Order = f.Short, f.ShortOrder
			}
			in.Status = append(in.Status, line)
		}
	}
	return in
}

// Snapshot returns the state after the last round.
func (e *Engine) Snapshot() Snapshot {
	e.snapMu.RLock()
	defer e.snapMu.RUnlock()
	s := e.snap
	s.Checks = make([]CheckView, len(e.snap.Checks))
	for i, c := range e.snap.Checks {
		c.Findings = append([]checks.Finding(nil), c.Findings...)
		s.Checks[i] = c
	}
	s.Alerts = append([]AlertView(nil), e.snap.Alerts...)
	return s
}

// updateSnapshot runs on the engine goroutine between rounds.
func (e *Engine) updateSnapshot() {
	st := e.opts.State
	st.mu.Lock()
	var alerts []AlertView
	firing := map[string]string{}
	for _, a := range st.f.Alerts {
		if a.Resolved {
			continue
		}
		alerts = append(alerts, AlertView{
			Check: a.Check, Key: a.Key, Severity: a.Severity, Message: a.Message, Since: a.Since, LastSent: a.LastSent,
		})
		if sevRank(a.Severity) > sevRank(firing[a.Check]) {
			firing[a.Check] = a.Severity
		}
	}
	st.mu.Unlock()
	sort.Slice(alerts, func(i, j int) bool {
		if ri, rj := sevRank(alerts[i].Severity), sevRank(alerts[j].Severity); ri != rj {
			return ri > rj
		}
		if alerts[i].Check != alerts[j].Check {
			return alerts[i].Check < alerts[j].Check
		}
		return alerts[i].Key < alerts[j].Key
	})

	views := make([]CheckView, 0, len(e.slots))
	for _, s := range e.slots {
		v := CheckView{
			Name:       s.name,
			Severity:   firing[s.name],
			Findings:   append([]checks.Finding(nil), s.findings...),
			LastRun:    s.lastRun,
			SkipReason: s.skip,
		}
		switch {
		case !s.on():
			v.State = s.static
		case s.outcome == notRun:
			v.State = StatePending
		case s.outcome == failed:
			v.State = StateError
			v.Error = s.roundErr.Error()
		case s.outcome == blocked:
			v.State = StateBlocked
			v.Error = "endpoint down: " + joinEndpoints(s.downNeeded)
		case v.Severity != "":
			v.State = StateFiring
		default:
			v.State = StateOK
		}
		views = append(views, v)
	}

	e.snapMu.Lock()
	e.snap = Snapshot{
		Version:      e.opts.Version,
		ConfigPath:   e.opts.Relayer.Path,
		ConfigSHA256: e.opts.Relayer.SHA256,
		RelayPath:    e.opts.Relayer.PathLabel(),
		Label:        e.label(),
		Clients:      e.clients(),
		StartedAt:    e.startedAt,
		LastRound:    e.lastRound,
		Rounds:       e.rounds,
		Checks:       views,
		Alerts:       alerts,
	}
	e.snapMu.Unlock()
}

func sevRank(s string) int {
	switch s {
	case checks.CRIT.String():
		return 3
	case checks.WARN.String():
		return 2
	case checks.INFO.String():
		return 1
	default:
		return 0
	}
}

func joinEndpoints(eps []chain.Endpoint) string {
	parts := make([]string, len(eps))
	for i, ep := range eps {
		parts[i] = string(ep)
	}
	return strings.Join(parts, ", ")
}
