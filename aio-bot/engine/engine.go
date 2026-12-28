// Package engine runs the checks every round, turns their findings into
// alerts (new, severity change, repeat, resolved, once), sends them, and keeps
// the state file. It never names a check: it runs whatever is registered.
package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"aio-bot/chain"
	"aio-bot/checks"
	"aio-bot/config"
	"aio-bot/notify"
)

const (
	// errorRoundsBeforeAlert: a check failing this many rounds in a row is a
	// blind spot worth an alert (notify.check_error_alert).
	errorRoundsBeforeAlert = 5
	// CheckErrorKey is the finding key of that alert, under the failing check.
	CheckErrorKey = "check_error"
	// maxParallel bounds the checks running at once, to stay polite with the
	// RPC providers.
	maxParallel = 4
)

// Check states, as gRPC and the messages print them.
const (
	StateOK       = "ok"
	StateFiring   = "firing"
	StateSkipped  = "skipped"
	StateError    = "error"
	StateDisabled = "disabled"
	StateBlocked  = "blocked"
	StatePending  = "pending" // on, not run yet
)

// Options wires an engine.
type Options struct {
	Relayer  *config.Relayer
	Alerts   *config.Alerts
	State    *State
	Env      *chain.Env
	Notifier *notify.Notifier
	Log      *slog.Logger
	Version  string
	// PathNames reads the two chains, for message titles; nil keeps the
	// client ids.
	PathNames func(ctx context.Context) (chain.Names, error)
	Now       func() time.Time // default time.Now
	// DryRun is the check command: run the checks, send nothing, write nothing.
	DryRun bool
}

type outcome int

const (
	notRun outcome = iota
	ran
	failed
	blocked
)

// slot is one registered check and what the engine knows about it.
type slot struct {
	check  checks.Check
	name   string
	static string // disabled | skipped | "" (on)
	skip   string // skip reason
	needs  []chain.Endpoint
	prober checks.EndpointProber

	// Written by the check's goroutine during a round, read by the engine
	// goroutine after the round's WaitGroup.
	outcome       outcome
	roundFindings []checks.Finding
	roundErr      error
	lastRun       time.Time
	downNeeded    []chain.Endpoint

	findings []checks.Finding // last round the check ran without error
}

func (s *slot) on() bool { return s.static == "" }

// Engine runs the rounds.
type Engine struct {
	opts         Options
	notify       config.Notify
	log          *slog.Logger
	now          func() time.Time
	slots        []*slot
	redact       *strings.Replacer
	checkTimeout time.Duration
	startedAt    time.Time
	names        chain.Names // read once; until then messages show the client ids

	rounds    uint64
	lastRound time.Time

	snapMu sync.RWMutex
	snap   Snapshot
}

// New initialises every registered check. A check that is off is disabled; one
// that lacks an input is skipped; any other Init error (bad params) is a
// startup error.
func New(opts Options, all []checks.Check) (*Engine, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	names := make([]string, len(all))
	for i, c := range all {
		names[i] = c.Name()
	}
	if unknown := opts.Alerts.UnknownChecks(names); len(unknown) > 0 {
		return nil, fmt.Errorf("alerts config %s: unknown checks %s (known: %s)",
			opts.Alerts.Path, strings.Join(unknown, ", "), strings.Join(names, ", "))
	}
	e := &Engine{
		opts:         opts,
		notify:       opts.Alerts.Notify,
		log:          opts.Log,
		now:          opts.Now,
		redact:       newRedactor(opts.Relayer.EthRPCURL, opts.Relayer.EthWSURL, opts.Relayer.BeaconURL, opts.Relayer.TmRPCURL),
		checkTimeout: max(2*opts.Alerts.Interval, 30*time.Second),
		startedAt:    opts.Now(),
	}
	for _, c := range all {
		s := &slot{check: c, name: c.Name()}
		entry := opts.Alerts.Entry(s.name)
		if !entry.Enabled {
			s.static = StateDisabled
			e.slots = append(e.slots, s)
			continue
		}
		err := c.Init(opts.Env, entry.Params)
		switch {
		case errors.Is(err, checks.ErrSkip):
			s.static = StateSkipped
			s.skip = strings.TrimPrefix(err.Error(), checks.ErrSkip.Error()+": ")
		case err != nil:
			return nil, fmt.Errorf("check %s: %w", s.name, err)
		default:
			s.needs = c.Needs()
			s.prober, _ = c.(checks.EndpointProber)
		}
		e.slots = append(e.slots, s)
	}
	sort.Slice(e.slots, func(i, j int) bool { return e.slots[i].name < e.slots[j].name })
	e.cleanupState()
	e.initDailySummary()
	e.updateSnapshot()
	return e, nil
}

// cleanupState drops the alerts of checks that no longer run (off, skipped,
// removed): nothing would ever resolve them.
func (e *Engine) cleanupState() {
	on := map[string]bool{}
	for _, s := range e.slots {
		if s.on() {
			on[s.name] = true
		}
	}
	st := e.opts.State
	st.mu.Lock()
	defer st.mu.Unlock()
	for id, a := range st.f.Alerts {
		if !on[a.Check] {
			e.log.Info("dropping alert of a check that does not run", "check", a.Check, "key", a.Key)
			delete(st.f.Alerts, id)
		}
	}
	kept := st.f.OncePending[:0]
	for _, p := range st.f.OncePending {
		if on[p.Check] {
			kept = append(kept, p)
		} else {
			e.log.Info("dropping undelivered event of a check that does not run", "check", p.Check, "key", p.Key)
		}
	}
	st.f.OncePending = kept
	for name := range st.f.CheckErrors {
		if !on[name] {
			delete(st.f.CheckErrors, name)
		}
	}
}

// Run sends the startup message, then runs a round every interval until ctx
// ends. It first writes the state file, so an unwritable path fails at start.
func (e *Engine) Run(ctx context.Context) error {
	if err := e.opts.State.Commit(e.now()); err != nil {
		return err
	}
	e.resolveNames(ctx)
	if e.notify.StartupMessage {
		if err := e.opts.Notifier.Send(ctx, e.startupMessage()); err != nil {
			e.log.Error("startup message not delivered", "err", e.redactErr(err))
		}
	}
	ticker := time.NewTicker(e.opts.Alerts.Interval)
	defer ticker.Stop()
	for {
		e.Round(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// Round runs every check once, sends what changed, and commits the state.
func (e *Engine) Round(ctx context.Context) {
	now := e.now()
	e.opts.Env.BeginRound()

	var probers, others []*slot
	for _, s := range e.slots {
		if !s.on() {
			continue
		}
		s.outcome, s.roundFindings, s.roundErr, s.downNeeded = notRun, nil, nil, nil
		if s.prober != nil {
			probers = append(probers, s)
		} else {
			others = append(others, s)
		}
	}
	e.runAll(ctx, probers)
	down := map[chain.Endpoint]bool{}
	for _, p := range probers {
		if p.outcome == ran {
			for _, ep := range p.prober.DownEndpoints() {
				down[ep] = true
			}
		}
	}
	var run []*slot
	for _, s := range others {
		if e.notify.SuppressWhenEndpointDown {
			for _, ep := range s.needs {
				if down[ep] {
					s.downNeeded = append(s.downNeeded, ep)
				}
			}
			if len(s.downNeeded) > 0 {
				s.outcome = blocked
				continue
			}
		}
		run = append(run, s)
	}
	e.runAll(ctx, run)
	if ctx.Err() != nil {
		// Shutting down: the round is incomplete. Keep the last committed
		// state, so whatever this round read is read again after restart.
		return
	}
	e.resolveNames(ctx) // after the checks: their reads are cached

	lines, commits := e.process(now)
	if !e.opts.DryRun {
		e.send(ctx, now, lines, commits)
	}
	e.rounds++
	e.lastRound = now
	// Before the daily summary, which is built from the snapshot: else it
	// shows the previous round, and on the first round after a restart the
	// snapshot New made (every check pending, no status, 0 rounds).
	e.updateSnapshot()
	if !e.opts.DryRun {
		e.dailySummary(ctx, now)
		if err := e.opts.State.Commit(now); err != nil {
			e.log.Error("state file not written", "err", err)
		}
	}
}

func (e *Engine) runAll(ctx context.Context, slots []*slot) {
	sem := make(chan struct{}, maxParallel)
	var wg sync.WaitGroup
	for _, s := range slots {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			e.runOne(ctx, s)
		}()
	}
	wg.Wait()
}

func (e *Engine) runOne(ctx context.Context, s *slot) {
	cctx, cancel := context.WithTimeout(ctx, e.checkTimeout)
	defer cancel()
	var findings []checks.Finding
	err := func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				e.log.Error("check panicked", "check", s.name, "panic", r, "stack", string(debug.Stack()))
				err = fmt.Errorf("panic: %v", r)
			}
		}()
		findings = s.check.Run(cctx)
		if f, ok := s.check.(checks.Failer); ok {
			return f.Err()
		}
		return nil
	}()
	s.lastRun = e.now()
	if err != nil {
		s.outcome = failed
		s.roundErr = e.redactErr(err)
		e.log.Warn("check failed", "check", s.name, "err", s.roundErr)
		return
	}
	for i := range findings {
		findings[i].Message = e.redact.Replace(findings[i].Message)
		findings[i].Short = e.redact.Replace(findings[i].Short)
	}
	s.outcome = ran
	s.roundFindings = findings
}

// item is one line to send and what to record once it is delivered.
type item struct {
	line   notify.Line
	commit func(sentAt time.Time)
}

// process folds the round's findings into the alert state and returns the
// lines to send. State changes that depend on delivery are in the commits.
func (e *Engine) process(now time.Time) ([]notify.Line, []func(time.Time)) {
	st := e.opts.State
	st.mu.Lock()
	defer st.mu.Unlock()
	f := &st.f

	var items []item
	for _, s := range e.slots {
		if !s.on() {
			continue
		}
		switch s.outcome {
		case failed:
			f.CheckErrors[s.name]++
			if n := f.CheckErrors[s.name]; e.notify.CheckErrorAlert && n >= errorRoundsBeforeAlert {
				e.upsert(s.name, checks.Finding{
					Key:      CheckErrorKey,
					Severity: checks.WARN,
					Message:  fmt.Sprintf("check failed %d rounds in a row, it sees nothing: %v", n, s.roundErr),
				}, now)
				items = append(items, e.alertItems(s.name, CheckErrorKey, now)...)
			}
		case ran:
			delete(f.CheckErrors, s.name)
			s.findings = s.roundFindings
			current := map[string]bool{}
			for _, fd := range s.roundFindings {
				switch {
				case fd.Severity == checks.OK:
				case fd.Once:
					e.queueOnce(s.name, fd, now)
				default:
					current[alertID(s.name, fd.Key)] = true
					e.upsert(s.name, fd, now)
				}
			}
			for id, a := range f.Alerts {
				if a.Check == s.name && !current[id] {
					a.Resolved = true
				}
			}
			items = append(items, e.alertItems(s.name, "", now)...)
		}
		// blocked, notRun: the check's alerts stay as they are, unsent.
	}
	for _, p := range f.OncePending {
		id := alertID(p.Check, p.Key)
		items = append(items, item{
			line: notify.Line{Kind: notify.Event, Check: p.Check, Severity: p.Severity, Message: p.Message, Since: p.Seen},
			commit: func(sentAt time.Time) {
				f.OnceSent[id] = sentAt
				for i, q := range f.OncePending {
					if alertID(q.Check, q.Key) == id {
						f.OncePending = append(f.OncePending[:i], f.OncePending[i+1:]...)
						break
					}
				}
			},
		})
	}
	sort.SliceStable(items, func(i, j int) bool { return lineRank(items[i].line) > lineRank(items[j].line) })
	lines := make([]notify.Line, len(items))
	commits := make([]func(time.Time), len(items))
	for i, it := range items {
		lines[i], commits[i] = it.line, it.commit
	}
	return lines, commits
}

// lineRank orders a message: CRIT first, resolved last.
func lineRank(l notify.Line) int {
	if l.Kind == notify.Resolved {
		return 0
	}
	switch l.Severity {
	case notify.SevCrit:
		return 4
	case notify.SevWarn:
		return 3
	case notify.SevInfo:
		return 2
	default:
		return 1
	}
}

// upsert records a firing finding. Called with the state lock held.
func (e *Engine) upsert(check string, fd checks.Finding, now time.Time) {
	f := &e.opts.State.f
	id := alertID(check, fd.Key)
	a := f.Alerts[id]
	if a == nil {
		a = &alertState{Check: check, Key: fd.Key, Since: now}
		f.Alerts[id] = a
	}
	a.Resolved = false
	a.Severity = fd.Severity.String()
	a.Message = fd.Message
}

// queueOnce records an event to send once. Called with the state lock held.
func (e *Engine) queueOnce(check string, fd checks.Finding, now time.Time) {
	f := &e.opts.State.f
	id := alertID(check, fd.Key)
	if _, sent := f.OnceSent[id]; sent {
		return
	}
	for _, p := range f.OncePending {
		if alertID(p.Check, p.Key) == id {
			return
		}
	}
	f.OncePending = append(f.OncePending, pendingEvent{
		Check: check, Key: fd.Key, Severity: fd.Severity.String(), Message: fd.Message, Seen: now,
	})
	if n := len(f.OncePending); n > maxPending {
		drop := f.OncePending[:n-maxPending]
		for _, p := range drop {
			e.log.Error("undelivered event dropped: too many waiting", "check", p.Check, "key", p.Key, "message", p.Message)
		}
		f.OncePending = append([]pendingEvent(nil), f.OncePending[n-maxPending:]...)
	}
}

// alertItems lists what to send for a check's alerts (only key, when set).
// Called with the state lock held.
func (e *Engine) alertItems(check, onlyKey string, now time.Time) []item {
	f := &e.opts.State.f
	repeat := time.Duration(e.notify.RepeatSeconds) * time.Second
	ids := make([]string, 0)
	for id, a := range f.Alerts {
		if a.Check == check && (onlyKey == "" || a.Key == onlyKey) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	var out []item
	for _, id := range ids {
		a := f.Alerts[id]
		line := notify.Line{Check: a.Check, Severity: a.Severity, Message: a.Message, Since: a.Since}
		sev := a.Severity
		switch {
		case a.Resolved:
			if !e.notify.ResolvedMessage || a.LastSent.IsZero() {
				delete(f.Alerts, id) // nobody was told it fired
				continue
			}
			line.Kind = notify.Resolved
			out = append(out, item{line: line, commit: func(time.Time) {
				if cur := f.Alerts[id]; cur != nil && cur.Resolved {
					delete(f.Alerts, id)
				}
			}})
		case a.LastSent.IsZero():
			line.Kind = notify.Firing
			out = append(out, item{line: line, commit: func(t time.Time) { a.LastSent, a.SentSeverity = t, sev }})
		case a.SentSeverity != a.Severity:
			line.Kind = notify.Changed
			line.Previous = a.SentSeverity
			out = append(out, item{line: line, commit: func(t time.Time) { a.LastSent, a.SentSeverity = t, sev }})
		case repeat > 0 && now.Sub(a.LastSent) >= repeat:
			line.Kind = notify.Repeat
			out = append(out, item{line: line, commit: func(t time.Time) { a.LastSent = t }})
		}
	}
	return out
}

// send delivers the round's lines, a message per chunk; a chunk's lines are
// recorded as sent only when the chunk is delivered, so a failed send is
// retried next round.
func (e *Engine) send(ctx context.Context, now time.Time, lines []notify.Line, commits []func(time.Time)) {
	if len(lines) == 0 {
		return
	}
	st := e.opts.State
	for _, chunk := range notify.AlertMessages("aio-bot · "+e.label(), lines, now, e.notify.MentionHereOnCrit) {
		if !e.deliver(ctx, chunk.Message, "alert message") {
			continue
		}
		st.mu.Lock()
		for _, i := range chunk.Lines {
			commits[i](now)
		}
		st.mu.Unlock()
	}
}

// initDailySummary: on a first start after today's summary time, the first
// summary is tomorrow's (the startup message already says the bot runs).
func (e *Engine) initDailySummary() {
	st := e.opts.State
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.f.LastDailySummary != "" {
		return
	}
	now := e.now().UTC()
	if at, ok := e.summaryTime(now); ok && !now.Before(at) {
		st.f.LastDailySummary = now.Format(time.DateOnly)
	}
}

func (e *Engine) summaryTime(now time.Time) (time.Time, bool) {
	h, m, err := e.notify.DailyAt()
	if err != nil {
		return time.Time{}, false
	}
	now = now.UTC()
	return time.Date(now.Year(), now.Month(), now.Day(), h, m, 0, 0, time.UTC), true
}

func (e *Engine) dailySummary(ctx context.Context, now time.Time) {
	if !e.notify.DailySummary {
		return
	}
	at, ok := e.summaryTime(now)
	if !ok || now.Before(at) {
		return
	}
	day := now.UTC().Format(time.DateOnly)
	st := e.opts.State
	st.mu.Lock()
	done := st.f.LastDailySummary >= day
	st.mu.Unlock()
	if done {
		return
	}
	if !e.deliver(ctx, e.summaryMessage(now), "daily summary") {
		return
	}
	st.mu.Lock()
	st.f.LastDailySummary = day
	st.mu.Unlock()
}

// deliver sends msg and reports whether it counts as sent: true when at least
// one destination got it. A destination that failed while another got it is
// logged, not retried: a retry would repeat the message every round to the
// destinations that already have it.
func (e *Engine) deliver(ctx context.Context, msg notify.Message, what string) bool {
	err := e.opts.Notifier.Send(ctx, msg)
	switch {
	case err == nil:
		return true
	case notify.Delivered(err):
		e.log.Error(what+" not delivered everywhere, not retried", "err", e.redactErr(err))
		return true
	default:
		e.log.Error(what+" not delivered, retrying next round", "err", e.redactErr(err))
		return false
	}
}

func (e *Engine) startupMessage() notify.Message {
	snap := e.Snapshot()
	in := notify.StartupInfo{
		Version:    e.opts.Version,
		Label:      e.label(),
		Clients:    e.clients(),
		ConfigPath: e.opts.Relayer.Path,
		ConfigSHA:  e.opts.Relayer.SHA256,
		Apps:       e.opts.Notifier.Apps(),
	}
	for _, c := range snap.Checks {
		in.Checks = append(in.Checks, notify.CheckLine{Name: c.Name, State: c.State, Detail: c.SkipReason})
	}
	return notify.Startup(in)
}

// namesTimeout bounds reading the chain names; at start it delays the startup
// message, so it is short. A failure is retried next round.
const namesTimeout = 10 * time.Second

// resolveNames reads the two chain names until it succeeds once: they do not
// change while the bot runs.
func (e *Engine) resolveNames(ctx context.Context) {
	if e.opts.PathNames == nil || e.names.Cosmos != "" {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, namesTimeout)
	defer cancel()
	names, err := e.opts.PathNames(cctx)
	if err != nil {
		e.log.Debug("chain names not read yet, messages show the client ids", "err", e.redactErr(err))
		return
	}
	e.names = names
	e.log.Info("relay path", "chains", e.label(), "clients", e.clients())
}

// label is what messages call the path; clients maps each client id to its
// chain. Both run on the engine goroutine, which alone writes e.names.
func (e *Engine) label() string   { return e.names.Label(e.opts.Relayer) }
func (e *Engine) clients() string { return e.names.Clients(e.opts.Relayer) }

func (e *Engine) summaryMessage(now time.Time) notify.Message {
	return notify.DailySummary(e.Snapshot().SummaryInfo(), now)
}

func (e *Engine) redactErr(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if red := e.redact.Replace(msg); red != msg {
		return errors.New(red)
	}
	return err
}

// newRedactor replaces each endpoint URL with scheme://host: a provider URL
// often carries an API key in its path or query, and must not reach Slack.
func newRedactor(urls ...string) *strings.Replacer {
	type pair struct{ from, to string }
	var pairs []pair
	for _, raw := range urls {
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			continue
		}
		short := u.Scheme + "://" + u.Host
		for _, from := range []string{raw, strings.TrimRight(raw, "/")} {
			if from != short && from != "" {
				pairs = append(pairs, pair{from, short})
			}
		}
		if u.User != nil {
			pairs = append(pairs, pair{u.User.String() + "@", ""})
		}
	}
	// Longest first: at one position the replacer takes the first match.
	sort.SliceStable(pairs, func(i, j int) bool { return len(pairs[i].from) > len(pairs[j].from) })
	args := make([]string, 0, 2*len(pairs))
	for _, p := range pairs {
		args = append(args, p.from, p.to)
	}
	return strings.NewReplacer(args...)
}
