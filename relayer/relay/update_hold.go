// This file holds the client-update hold: what the module does when the
// destination refuses a client update deterministically.
//
// Sending a refused update again cannot fix it. The destination checks the proof
// with the verifier it has, so a prover loaded with keys from another setup, a
// verifier the bucket registry does not match, or a hostile prover makes every
// update fail the same way until an operator changes one of them. The module
// nevertheless built a new update on every packet-driven pass -- a Groth16
// proof on a Cosmos->EVM path -- and, after a folded transaction failed, sent
// it alone to see which half the chain refused. Nothing on that path backed off
// (#606 P1-2). The EVM simulation now refuses such an update before it is
// broadcast, so what was left is the prover's time and the log.
//
// So the module holds the direction, on the same 1m -> 15m ladder as its other
// holds. Packets stay queued and tracked; the timeout scanner still sees them.
// Once the hold expires one pass goes through: a refusal re-arms it, and a pass
// that gets the client to the height it needs lifts it.
//
// An update overtaken by another one (services.ErrClientAdvanced) is not a
// refusal and does not hold: the next pass builds from the client's new height.
package relay

import (
	"errors"
	"log"
	"time"

	"relayer/services"
)

// isUpdateRefusal reports whether a client-update failure is deterministic: a
// refusal by the destination (simulated or mined), or a proof the prover
// reports it cannot make. An abandoned nonce is permanent too, but it is not a
// refusal -- that update may still execute -- so it does not hold.
func isUpdateRefusal(err error) bool {
	return errors.Is(err, services.ErrPermanentRelayFailure) &&
		!errors.Is(err, services.ErrUnresolvedEVMNonce)
}

// updateHeldOff reports whether the direction is inside a client-update hold.
// Once the hold expires one pass goes through: a refusal re-arms it, and
// noteUpdateAccepted lifts it.
//
// Callers must hold batchMu.
func (m *Module) updateHeldOff(now time.Time) bool {
	if m.updateProbeAt.IsZero() {
		return false
	}
	if now.Before(m.updateProbeAt) {
		return true
	}
	m.updateProbeAt = time.Time{} // try this pass; holdIfUpdateRefused re-arms it
	return false
}

// holdIfUpdateRefused arms or widens the hold when err is a deterministic
// refusal of a client update, and reports whether it did. what names the update.
//
// Call it after holdIfSpendCapped and holdIfClientInactive: a spending cap and
// an inactive client are refusals with their own holds, and either is checked
// first so that its own guidance is what the operator reads.
//
// Callers must hold batchMu.
func (m *Module) holdIfUpdateRefused(err error, what string) bool {
	if !isUpdateRefusal(err) {
		return false
	}
	first := m.updateBackoff == 0
	m.updateBackoff = nextPeriodicUpdateBackoff(m.updateBackoff)
	m.updateProbeAt = time.Now().Add(m.updateBackoff)
	if !first {
		log.Printf("WARN [%s Relay] %s failed again: %v; holding, trying again in %s",
			m.name, what, err, m.updateBackoff)
		return true
	}
	log.Printf("ERROR [%s Relay][ATTENTION] %s failed, and would fail the same way if sent again: %v. "+
		"Relaying is held for %s, then tried again on a widening interval. No packet is dropped: queued packets "+
		"stay queued and tracked, and still time out normally. On a Cosmos->EVM path, ProofVerificationFailed() "+
		"means the prover's keys, the deployed verifier and its bucket registration do not match, or the verifier "+
		"ran out of gas (raise ETH_GAS_LIMIT); fix the cause to clear it.",
		m.name, what, err, m.updateBackoff)
	return true
}

// noteUpdateAccepted lifts the hold once a pass got the destination client to
// the height it needed: an update landed, or none was needed.
//
// Callers must hold batchMu.
func (m *Module) noteUpdateAccepted() {
	if m.updateBackoff == 0 && m.updateProbeAt.IsZero() {
		return
	}
	m.updateBackoff = 0
	m.updateProbeAt = time.Time{}
	log.Printf("[%s Relay] the destination accepted a client update again; client-update hold lifted", m.name)
}
