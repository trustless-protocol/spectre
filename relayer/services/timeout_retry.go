package services

import (
	"errors"
	"log"
	"time"

	client "relayer/client"
)

type timeoutSendOutcome int

const (
	timeoutSent timeoutSendOutcome = iota
	timeoutNotDue
	timeoutDeferred
	timeoutFailed
	timeoutAlreadyReceived
)

func (o timeoutSendOutcome) packetIsDone() bool {
	return o == timeoutSent || o == timeoutAlreadyReceived
}

// timeoutOutcomeForError charges only an error that proves this packet's own
// transaction cannot succeed: it was included and deterministically reverted,
// or Cosmos CheckTx refused the packet for what it carries (#606 P1-4,
// isCosmosPacketRejection in transaction/cosmos.go). RPC, other broadcast,
// proof-endpoint, and receipt-wait failures are infrastructure deferrals.
func timeoutOutcomeForError(err error) timeoutSendOutcome {
	if errors.Is(err, client.ErrPacketAlreadyReceived) {
		return timeoutAlreadyReceived
	}
	if errors.Is(err, ErrPermanentRelayFailure) {
		return timeoutFailed
	}
	return timeoutDeferred
}

// deferTimeoutRetries backs off packets whose OWN step failed after the shared
// prerequisites were met: a receipt check, a proof, a submission. A recovered
// shared prerequisite does not clear these (#575 L3).
//
// It returns false when the state transition was not durable. Callers must stop
// this scan: the tracker has entered its fail-closed circuit breaker and a later
// scan will first verify that persistence recovered.
func deferTimeoutRetries(tracker *PendingPacketTracker, pending []pendingPacketInfo, now time.Time, tag string) bool {
	return recordDeferrals(tracker.DeferTimeoutRetriesIfCurrent, pending, now, tag)
}

// deferSharedTimeoutRetries backs off packets because a prerequisite every
// timeout in the scan depends on failed (a header, the client update). The next
// cycle that gets past it clears these again.
func deferSharedTimeoutRetries(tracker *PendingPacketTracker, pending []pendingPacketInfo, now time.Time, tag string) bool {
	return recordDeferrals(tracker.DeferSharedTimeoutRetriesIfCurrent, pending, now, tag)
}

func recordDeferrals(
	deferFn func([]pendingPacketInfo, time.Time) ([]int, error),
	pending []pendingPacketInfo,
	now time.Time,
	tag string,
) bool {
	deferralCounts, err := deferFn(pending, now)
	if err != nil {
		log.Printf("ERROR [%sTimeoutScan][ATTENTION] timeout retry state was not durable: %v; pausing timeout work", tag, err)
		return false
	}
	for i, info := range pending {
		deferrals := deferralCounts[i]
		if deferralIsStuck(deferrals) {
			log.Printf("ERROR [%sTimeoutScan] STUCK: src=%s seq=%d has deferred timeout %d times; funds remain escrowed", tag, info.Packet.SourceClient, info.Packet.Sequence, deferrals)
		}
	}
	return true
}

func chargeTimeoutFailure(tracker *PendingPacketTracker, info pendingPacketInfo, now time.Time, tag string) bool {
	deadLettered, err := tracker.RecordTimeoutFailureIfCurrent(info, now)
	if err != nil {
		log.Printf("ERROR [%sTimeoutScan][ATTENTION] timeout attempt state was not durable: %v; pausing timeout work", tag, err)
		return false
	}
	if deadLettered {
		log.Printf("ERROR [%sTimeoutScan][ATTENTION] src=%s seq=%d exhausted timeout attempts; escrowed funds require operator action", tag, info.Packet.SourceClient, info.Packet.Sequence)
	}
	return true
}

func applyTimeoutOutcome(tracker *PendingPacketTracker, info pendingPacketInfo, outcome timeoutSendOutcome, now time.Time, tag string) bool {
	switch {
	case outcome.packetIsDone():
		if err := tracker.RemoveIfCurrent(info); err != nil {
			log.Printf("ERROR [%sTimeoutScan][ATTENTION] completed timeout state was not durable: %v; pausing timeout work", tag, err)
			return false
		}
		return true
	case outcome == timeoutNotDue:
		// The counterparty clock has not reached the packet deadline. This is not
		// chargeable, but leaving it immediately due makes every scan repeat the
		// shared client update and proof preparation while the clock is lagging.
		return deferTimeoutRetries(tracker, []pendingPacketInfo{info}, now, tag)
	case outcome == timeoutDeferred:
		return deferTimeoutRetries(tracker, []pendingPacketInfo{info}, now, tag)
	case outcome == timeoutFailed:
		return chargeTimeoutFailure(tracker, info, now, tag)
	}
	return true
}
