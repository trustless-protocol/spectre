package relay

import (
	"time"

	"relayer/chain"
	"relayer/services"
)

// How far a relay path got with an acknowledgement, for the overdue report
// (#643). The owed-acknowledgement ledger (services/ackdue.go) keeps one stage
// per debt; this file is where a module decides which.
//
// A pass notes twice. AckSeen as it is handed the acknowledgement, which only
// moves a debt off "not observed": the pass may run for minutes before it has
// an answer, and the answer of the pass before stays true until then. And the
// answer itself as the pass ends (noteAckPass), which replaces whatever was
// there -- so the stage on record is what the LAST pass found, and "waiting for
// a relayable source height" does not outlive the wait.

// noteAck tells the owed-acknowledgement ledger how far this path got with an
// acknowledgement. A no-op for any other packet type and when no ledger is
// wired.
func (m *Module) noteAck(typ chain.EventType, raw []byte, stage services.AckStage) {
	if typ != chain.AckPacket || m.ackObserved == nil {
		return
	}
	m.ackObserved(raw, stage)
}

// noteAckSettled notes an acknowledgement the destination reports as already
// settled. It is skipped, and its debt is NOT closed here: the settlement event
// closes it, and on an EVM or L2 destination this answer is a read at `latest`
// that a reorg can take back. If that event was missed the debt stays open, and
// the report must then say settled, not "not observed".
func (m *Module) noteAckSettled(e chain.Event) {
	m.noteAck(e.Type, e.Raw, services.AckSettledNotCleared)
}

// ackPass is what one pass of relayLocked came to for each acknowledgement it
// was handed, by event index. The zero stage means the pass has nothing to
// say of that event: it is not an acknowledgement, it was skipped before the
// pass took it on, or it was delivered.
type ackPass []services.AckStage

// take puts an acknowledgement the pass is going to work on under its care.
// AckSeen is "no answer yet", and noted as that it changes nothing.
func (p ackPass) take(i int, e chain.Event) {
	if e.Type == chain.AckPacket {
		p[i] = services.AckSeen
	}
}

// set records the answer for the events at indices, where the pass took them.
func (p ackPass) set(stage services.AckStage, indices ...int) {
	for _, i := range indices {
		if p[i] != services.AckNotObserved {
			p[i] = stage
		}
	}
}

// setAll records one answer for every acknowledgement the pass took.
func (p ackPass) setAll(stage services.AckStage) {
	for i := range p {
		p.set(stage, i)
	}
}

// delivered drops the events at indices from the pass: their settlement closed
// the debt, and a note after it would describe an acknowledgement that is home.
func (p ackPass) delivered(indices ...int) { p.set(services.AckNotObserved, indices...) }

// noteAckPass writes down what a pass came to, as it ends.
//
// A hold armed on the path outranks every other answer. It is why the pass
// stopped, or why its submission was refused, and it is what the next passes
// will meet before they reach any gate -- so an acknowledgement that was
// waiting for its height, or whose batch the hold refused, is held back like
// the rest.
//
// Callers hold batchMu.
func (m *Module) noteAckPass(events []chain.Event, pass ackPass) {
	if m.ackObserved == nil {
		return
	}
	held := m.pathHeld()
	for i, stage := range pass {
		if stage == services.AckNotObserved {
			continue
		}
		if held {
			stage = services.AckHeld
		}
		m.noteAck(events[i].Type, events[i].Raw, stage)
	}
}

// noteAcksNotReachedLocked notes the acknowledgements a flush pass listed and
// did not get to, because an earlier batch stalled. They were handed to this relayer
// all the same, and unnoted they would read as not observed -- after a restart,
// with a backlog larger than one batch behind a hold, that is every
// acknowledgement but the first batch's.
//
// What stalled the batch is not about its packets (relayLocked): a hold, or the
// source frontier, the client update or the submission failing. A hold or a
// failing frontier stops the next batch before anything else, so its
// acknowledgements are held or failing like the first batch's. A failing
// update or submission comes after the height check, which an acknowledgement
// above the frontier the stalled pass read (relayable, zero for none) would
// not have passed: that one is still waiting for its height. A stage left from
// an earlier pass is replaced either way: waiting for a height that has come
// since would no longer be true. A shutdown stalls too; the flush does not come
// here then.
//
// Callers hold batchMu, the hold of the pass that stalled: a pathHeld read or a
// frontier taken after another pass would describe that pass, not this one.
func (m *Module) noteAcksNotReachedLocked(events []chain.Event, relayable uint64) {
	if m.ackObserved == nil {
		return
	}
	held := m.pathHeld()
	for _, e := range events {
		switch {
		case held:
			m.noteAck(e.Type, e.Raw, services.AckHeld)
		case relayable > 0 && e.Height > relayable:
			m.noteAck(e.Type, e.Raw, services.AckAwaitingHeight)
		default:
			m.noteAck(e.Type, e.Raw, services.AckRelayFailing)
		}
	}
}

// pathHeld reports whether a hold that stops every packet of this path is
// armed right now: the destination client (client_hold.go), the source in
// permanent failure (sourceHeldOff), the spending cap (spend_hold.go) or the
// client update (update_hold.go). Each of the last three clears its probe time
// when it lets a pass through, so a time still set is a hold still in force.
//
// The paused router is not one of them: it holds receives only, and the next
// pass relays the acknowledgements without them (pause_hold.go).
//
// Callers hold batchMu.
func (m *Module) pathHeld() bool {
	return m.clientInactive && time.Now().Before(m.clientProbeAt) ||
		!m.sourceProbeAt.IsZero() || !m.spendProbeAt.IsZero() || !m.updateProbeAt.IsZero()
}
