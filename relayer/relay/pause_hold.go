// This file holds the receive hold for a paused router: what the module does
// while the destination's ICS26Router is paused (#613 9.1).
//
// A pause refuses recvPacket and nothing else this module sends: ackPacket,
// timeoutPacket and the client updates are not whenNotPaused, and refunds during
// a pause are by design (docs/runbooks/PRODUCTION_DEPLOYMENT.md). So it is not a
// direction hold like client_hold.go: only the receives wait.
//
// The router's EnforcedPause() revert used to be one more unrecognised revert,
// so a permanent failure. A lone receive was dropped and held for the drop
// ledger's ten minutes, and a batch was isolated, its receives dropped one
// transaction at a time. On a devnet a receive first tried during a four-minute
// pause was refunded by timeout instead of delivered after the unpause.
//
// Now the module asks the destination before it sends a batch with a receive in
// it. While the router reads paused, the receives are re-queued -- not dropped,
// not proven, and still tracked, so the timeout scanner refunds one whose
// timeout passes first -- and the rest of the batch is relayed. While the hold
// is armed, every batch and every flush pass asks again, so the hold lifts after
// the unpause even when no receive is left to send. A pause that
// lands between that read and the send fails the send with ErrRouterPaused, and
// the module asks the router again before holding anything: EnforcedPause() is
// OpenZeppelin Pausable's error, so a paused token reverts a refund with the same
// four bytes, and the selector alone is not trusted.
package relay

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"relayer/chain"
	"relayer/services"
)

// pauseChecker is the destination's pause read, or nil when it has none: a
// Cosmos destination has no router to pause.
func (m *Module) pauseChecker() chain.RecvPauseChecker {
	checker, _ := m.dst.(chain.RecvPauseChecker)
	return checker
}

// carriesReceive reports whether any packet is a receive, the only message a
// paused router refuses.
func carriesReceive(packets []chain.RelayPacket) bool {
	for _, p := range packets {
		if p.Type == chain.SendPacket {
			return true
		}
	}
	return false
}

// recvsHeldByPause asks the destination whether its router is paused, arms or
// lifts the hold on the answer, and reports whether the receives wait this pass.
// It runs before a batch with a receive in it is proven, and, while the hold is
// armed, for every batch and every flush pass (recheckRecvPause). The read is
// one view call, so receives resume with the first batch after the unpause.
//
// A failed read is "do not know": a held module keeps holding, and an unheld
// one sends the receives, so a pause that refuses them comes back as
// ErrRouterPaused (attributeRouterPause).
//
// Callers must hold batchMu.
func (m *Module) recvsHeldByPause(ctx context.Context) bool {
	checker := m.pauseChecker()
	if checker == nil {
		return false
	}
	paused, err := checker.RecvPaused(ctx)
	if err != nil {
		m.noteRecvPauseUnknown(err)
		return m.recvPaused
	}
	m.recvPauseReadFailing = false
	if paused {
		m.noteRecvPaused(nil)
		return true
	}
	m.noteRecvUnpaused()
	return false
}

// recheckRecvPause reads the router again while the hold is armed, and does
// nothing otherwise. The flush pass calls it, because a batch may never come: the
// held receives can all time out and be refunded during the pause, and on a path
// with nothing else outstanding the hold, and the HELD line in `relayer status`,
// then outlived the pause. A failed read keeps the hold.
//
// The unheld case is one atomic load and never touches batchMu, as in
// clientStillHeld: a live batch holds that lock across proving and sending, and
// the flush pass must not wait for it to find there is nothing to re-check.
// While held it takes batchMu, so callers must not hold it.
func (m *Module) recheckRecvPause(ctx context.Context) {
	if m.recvPauseHold.Load() == nil {
		return
	}
	m.batchMu.Lock()
	defer m.batchMu.Unlock()
	if m.recvPaused {
		m.recvsHeldByPause(ctx)
	}
}

// attributeRouterPause decides what a send refused with ErrRouterPaused means,
// before anything is held or dropped on it.
//
// held reports that the whole batch is to be re-queued, nothing dropped: the
// router reads paused (the hold is now armed, and the next pass relays the
// batch's acknowledgements and timeouts without its receives), or the read
// failed and nothing is shown either way.
//
// Otherwise err comes back, permanent when the four bytes were not the router's
// -- the transaction carried no receive, or the router reads not paused -- so
// the batch is isolated and the packet that carries the cause is dropped, as for
// any other revert. Any other error comes back unchanged.
//
// Callers must hold batchMu.
func (m *Module) attributeRouterPause(
	ctx context.Context,
	err error,
	packets []chain.RelayPacket,
) (held bool, attributed error) {
	if !errors.Is(err, services.ErrRouterPaused) {
		return false, err
	}
	checker := m.pauseChecker()
	if checker == nil || !carriesReceive(packets) {
		return false, chain.Permanent(refusalNotByPause{cause: err, why: "the transaction carried no receive"})
	}
	paused, readErr := checker.RecvPaused(ctx)
	switch {
	case readErr != nil:
		m.noteRecvPauseUnknown(readErr)
		log.Printf("WARN [%s Relay] %d packet(s) refused with EnforcedPause(), and whether the router is paused "+
			"is unknown: re-queueing them, nothing dropped (%v)", m.name, len(packets), err)
		return true, err
	case paused:
		m.recvPauseReadFailing = false
		m.noteRecvPaused(err)
		return true, err
	default:
		m.recvPauseReadFailing = false
		m.noteRecvUnpaused()
		return false, chain.Permanent(refusalNotByPause{cause: err, why: "the router reads not paused"})
	}
}

// heldOnPausedRouter is the last check before a permanent failure drops a
// receive: a revert whose EnforcedPause() did not survive to the relayer (no
// revert data, an unrecognised wrapper) is still not charged against the packet
// when the router reads paused. It costs one read on a path that is already
// rare. A failed read keeps the drop, as destinationClientInactive does.
//
// Callers must hold batchMu.
func (m *Module) heldOnPausedRouter(ctx context.Context, packets []chain.RelayPacket, cause error) bool {
	checker := m.pauseChecker()
	if checker == nil || !carriesReceive(packets) {
		return false
	}
	paused, err := checker.RecvPaused(ctx)
	if err != nil || !paused {
		return false
	}
	m.recvPauseReadFailing = false
	m.noteRecvPaused(cause)
	return true
}

// refusalNotByPause is an EnforcedPause() refusal that the router's pause did
// not cause.
//
// It does not unwrap to its cause, on purpose: the sentinel underneath would
// send attributeRouterPause back to the router for an answer it already has.
type refusalNotByPause struct {
	cause error
	why   string
}

func (e refusalNotByPause) Error() string {
	return fmt.Sprintf("%v (%s, so the router's pause did not refuse it)", e.cause, e.why)
}

// noteRecvPaused arms the hold. The first one logs once, loudly; the router is
// read again on every batch with a receive, so a repeat is silent.
//
// Callers must hold batchMu.
func (m *Module) noteRecvPaused(cause error) {
	if m.recvPaused {
		return
	}
	m.recvPaused = true
	held := fmt.Sprintf("destination ICS26Router paused (seen %s): receives held; acknowledgements and "+
		"timeouts still relayed", time.Now().UTC().Format(time.RFC3339))
	m.recvPauseHold.Store(&held)
	reason := ""
	if cause != nil {
		reason = " (" + cause.Error() + ")"
	}
	log.Printf("WARN [%s Relay][ATTENTION] the destination's ICS26Router is paused%s. Receives are held: none is "+
		"dropped, each stays queued and tracked, and the timeout scanner refunds one whose timeout passes first. "+
		"Acknowledgements and timeouts are still relayed. Receives resume by themselves once the router is unpaused.",
		m.name, reason)
}

// noteRecvUnpaused lifts the hold.
//
// Callers must hold batchMu.
func (m *Module) noteRecvUnpaused() {
	if !m.recvPaused {
		return
	}
	m.recvPaused = false
	m.recvPauseHold.Store(nil)
	log.Printf("[%s Relay] the destination's ICS26Router is no longer paused; receives resume", m.name)
}

// noteRecvPauseUnknown logs a failed pause read, once per run of failures.
//
// Callers must hold batchMu.
func (m *Module) noteRecvPauseUnknown(err error) {
	if m.recvPauseReadFailing {
		return
	}
	m.recvPauseReadFailing = true
	if m.recvPaused {
		log.Printf("WARN [%s Relay] could not read whether the destination router is still paused: %v; "+
			"receives stay held until a read says otherwise", m.name, err)
		return
	}
	log.Printf("WARN [%s Relay] could not read whether the destination router is paused: %v; sending receives "+
		"anyway, and holding them if the router refuses them as paused", m.name, err)
}
