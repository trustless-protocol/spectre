// This file owns the owed-acknowledgement bookkeeping: the record a delivered
// receive creates, the settlement a relayed acknowledgement closes, the overdue
// report, and the retry ledger that survives a failed durable write.
//
// It lives beside the shared AckDueTracker rather than in relay.Module because
// the two halves of one debt land on DIFFERENT modules: cosmos->eth delivers the
// receive that owes the acknowledgement, and eth->cosmos relays the
// acknowledgement that settles it. Retry state owned by one module cannot be
// cancelled by the other -- which is exactly how a failed write, retried after
// the acknowledgement had already come back, recreated a debt nothing would ever
// clear.
package services

import (
	"fmt"
	"log"
	"sync"
	"time"

	channeltypesv2 "github.com/cosmos/ibc-go/v10/modules/core/04-channel/v2/types"
)

// ackDueIntent is the state the tracker must reach for one packet.
//
// One entry per packet, last write wins. That is the point: a settlement
// arriving while a record is still queued CANCELS the record instead of racing
// it, so the debt cannot be resurrected after the acknowledgement is home.
type ackDueIntent struct {
	packet channeltypesv2.Packet
	// settle false = the debt must be written; true = it must be removed.
	settle bool
}

// ackDueLedger holds the ack-due writes that did not reach disk.
//
// Its mutex is the single serialization point for ALL ack-due bookkeeping: every
// exported method below takes it and holds it across the tracker calls too. The
// record and the settlement run once per delivered packet. NoteAckObserved runs
// on every pass, once or twice per acknowledgement in the batch, and does no
// I/O of its own -- but it waits here behind a record or a settlement that is
// writing. One lock removes the whole class of races between the two module
// goroutines that share this ledger.
//
// Lock order is ledger -> tracker, and nothing takes the tracker first, so there
// is no cycle. The zero value is usable; the map is created on first write.
type ackDueLedger struct {
	mu sync.Mutex
	// pending is keyed by the (client, sequence) SLOT, which is what the tracker
	// can hold one of. Keying by full packet identity was tried and removed: two
	// intents for one slot can never both be written, forgetSlotLocked drops the
	// slot rather than one identity, and no test could tell the two keyings
	// apart. What actually prevents a stale write is the ORDER below, not a
	// finer key.
	pending map[packetKey]ackDueIntent
	// sightings is how far this process has got with the acknowledgement of a
	// recorded debt, by slot. In memory only: after a restart a debt reads as
	// not observed until a relay path is handed its acknowledgement again, which
	// the subscriber's recovery and the enumeration backstop both do. See
	// NoteAckObserved.
	sightings map[packetKey]ackSighting
}

// AckStage is how far this process has got with an acknowledgement it is owed.
// The overdue report says it, because the age of a debt alone cannot tell an
// acknowledgement nobody saw from one that is sitting in the relay queue (#643).
type AckStage int

const (
	// AckNotObserved: no relay path of this process has been handed the
	// acknowledgement since it started. The event was missed or never written,
	// or it lies behind a flush pass that has not reached it yet.
	AckNotObserved AckStage = iota
	// AckSeen: a relay path was handed it, and no pass has finished with it
	// yet. It is the one stage that never replaces another: a path notes it as
	// a pass starts, before it knows what the pass will do, and what the last
	// pass found stays true until this one ends.
	AckSeen
	// AckAwaitingHeight: it is parked until the source height it was written at
	// can be proven. On an Ethereum or L2 source that is finality, and it
	// outlasts the overdue threshold on an ordinary transfer.
	AckAwaitingHeight
	// AckAwaitingClient: the source can prove it, and the destination client
	// does not cover its height yet: the update the pass built stopped short,
	// which is the shape of a stuck L2 acknowledgement.
	AckAwaitingClient
	// AckHeld: this relayer is holding it back. A hold is armed on its path --
	// an inactive destination client, a source in permanent failure, the
	// spending cap, a client update the chain keeps refusing -- or the packet
	// filter refuses it.
	AckHeld
	// AckRelayFailing: the last pass tried and failed: the source frontier, the
	// client update, its proof or its submission. Or a flush pass stalled on
	// such a failure before it reached this one, or it is held after a
	// permanent failure.
	AckRelayFailing
	// AckSettledNotCleared: the acknowledgement is home and its record is still
	// open. Either the removal did not reach disk, and is retried on every
	// ack-due call; or the destination reports the packet settled and the
	// settlement event, which is what closes the record, has not been seen.
	AckSettledNotCleared
)

// ackSighting is the last stage noted for one acknowledgement. The identity is
// kept because a slot names two packets over its life when a client migration
// restarts sequences, and what was seen of the first says nothing about the
// second.
type ackSighting struct {
	identity packetIdentity
	stage    AckStage
}

// OverdueAck is one acknowledgement owed past the threshold. Name is rendered
// for the report (see OverdueAcks); Stage is what this process knows of it.
type OverdueAck struct {
	Name  string
	Stage AckStage
}

func ackDueSlot(packet channeltypesv2.Packet) packetKey {
	return packetKey{sourceClient: packet.SourceClient, sequence: packet.Sequence}
}

// wantLocked records the state this packet must reach, replacing any earlier one
// for the SAME packet.
func (l *ackDueLedger) wantLocked(packet channeltypesv2.Packet, settle bool) {
	if l.pending == nil {
		l.pending = make(map[packetKey]ackDueIntent)
	}
	l.pending[ackDueSlot(packet)] = ackDueIntent{packet: packet, settle: settle}
}

// forgetSlotLocked drops every intent for this packet's (client, sequence) slot,
// not just the one matching its identity.
//
// The tracker can hold exactly one entry per slot, so two live debts there are
// not representable and a settlement for the slot supersedes any write still
// queued for it. Cancelling only the exact identity leaves the OTHER one to be
// replayed afterwards, and because RemovePacketIfCurrent no-ops on an identity
// mismatch -- returning nil, which reads as success -- that replayed debt is
// written durably with nothing left to settle it, and the overdue watcher names
// it forever. A client migration restarting sequences at 1 is what produces two
// identities in one slot.
func (l *ackDueLedger) forgetSlotLocked(packet channeltypesv2.Packet) {
	delete(l.pending, ackDueSlot(packet))
}

// RecordAckDue notes that a receive relay succeeded and its acknowledgement is
// now owed. False means the durable write failed; the debt is remembered here
// and retried on the next ack-due call from either module.
//
// It exists because waitTracker only follows packets it OBSERVED: an
// acknowledgement written while the relayer was down, or outside the scan
// window, produces no event to wait on, so a missing ack is indistinguishable
// from one that simply has not arrived. This record is what makes it nameable.
func (s *Services) RecordAckDue(packet channeltypesv2.Packet) bool {
	s.ackDue.mu.Lock()
	defer s.ackDue.mu.Unlock()
	// Clear this slot BEFORE replaying anything. A stale intent for the same
	// (client, sequence) must not be written ahead of the operation that is
	// happening now; see forgetSlotLocked.
	s.ackDue.forgetSlotLocked(packet)
	s.retryAckDueLocked()
	// What was seen of another packet in this slot -- one a client migration
	// superseded -- says nothing about this one.
	if seen, ok := s.ackDue.sightings[ackDueSlot(packet)]; ok && seen.identity != identifyPacket(packet) {
		delete(s.ackDue.sightings, ackDueSlot(packet))
	}

	if s.BatchBuilder.AckDueTracker.Add(packet, 0) {
		return true
	}
	s.ackDue.wantLocked(packet, false)
	return false
}

// ClearAckDue closes the record once the acknowledgement is relayed.
//
// Two failures are handled here, and both used to end as an alert that never
// stops firing. A record still queued for writing is DROPPED rather than
// written: the acknowledgement is already home, so recording the debt now would
// create one nothing can clear. And a removal the tracker rolled back is queued
// for retry, because the acknowledgement relay itself succeeded -- no event will
// bring us back here on its own.
func (s *Services) ClearAckDue(packet channeltypesv2.Packet) {
	s.ackDue.mu.Lock()
	defer s.ackDue.mu.Unlock()
	// Order matters: cancel the slot first, then replay the rest. Replaying
	// first would write a stale same-slot debt that this settlement can no
	// longer remove.
	s.ackDue.forgetSlotLocked(packet)
	s.retryAckDueLocked()
	// The acknowledgement is home: what was seen of it on the way is history. A
	// removal that fails below is reported as AckSettledNotCleared from the
	// queued intent, not from a sighting.
	delete(s.ackDue.sightings, ackDueSlot(packet))

	if !s.removeAckDueLocked(packet) {
		s.ackDue.wantLocked(packet, true)
	}
}

// NoteAckObserved records how far a relay path got with an acknowledgement it
// was handed. Both modules of a path call it, like the two hooks above: the
// acknowledgement of a debt is relayed by the module that did NOT record it.
//
// A path notes AckSeen as a pass starts and what the pass came to as it ends,
// so the stage on record is the last finished pass's answer. AckSeen never
// replaces another stage, for that reason: an acknowledgement whose last
// attempt failed has not stopped failing because it was looked at again.
//
// Only an open debt of this process is noted. Every path is handed
// acknowledgements for receives another relayer delivered, and a note for one
// of those would have nothing to clear it. A debt whose settlement is queued is
// closed too: a note taken then would outlive it.
func (s *Services) NoteAckObserved(packet channeltypesv2.Packet, stage AckStage) {
	if stage == AckNotObserved {
		return
	}
	s.ackDue.mu.Lock()
	defer s.ackDue.mu.Unlock()
	slot, identity := ackDueSlot(packet), identifyPacket(packet)
	intent, queued := s.ackDue.pending[slot]
	switch {
	case queued && intent.settle:
		return // home; only its removal is waiting for storage
	case queued && identifyPacket(intent.packet) == identity:
		// Its record is waiting for storage. It is owed all the same, and the
		// note is what the report says once the write lands.
	case !s.BatchBuilder.AckDueTracker.Tracks(packet):
		return
	}
	if seen, ok := s.ackDue.sightings[slot]; ok && seen.identity == identity && stage == AckSeen {
		return
	}
	if s.ackDue.sightings == nil {
		s.ackDue.sightings = make(map[packetKey]ackSighting)
	}
	s.ackDue.sightings[slot] = ackSighting{identity: identity, stage: stage}
}

// stageLocked is what this process knows of the acknowledgement of one
// recorded debt.
func (l *ackDueLedger) stageLocked(packet channeltypesv2.Packet) AckStage {
	slot := ackDueSlot(packet)
	if intent, ok := l.pending[slot]; ok && intent.settle {
		return AckSettledNotCleared
	}
	if seen, ok := l.sightings[slot]; ok && seen.identity == identifyPacket(packet) {
		return seen.stage
	}
	return AckNotObserved
}

// removeAckDueLocked removes the record and reports whether the removal reached
// disk. A false return means the tracker rolled the deletion back, so the debt
// is still recorded and has to be retried -- the acknowledgement relay itself
// succeeded, and nothing will bring us back here on its own.
func (s *Services) removeAckDueLocked(packet channeltypesv2.Packet) bool {
	// By SLOT, not by identity. RemovePacketIfCurrent no-ops when the slot holds a
	// superseded identity -- and returns nil, which reads as success -- so a debt
	// recorded before a client migration survived the acknowledgement of the
	// packet that replaced it and was reported overdue for the life of the state
	// file. Nothing else could ever settle it: the packet it belonged to no longer
	// exists on the source. See RemoveSlotIfPresent.
	if _, err := s.BatchBuilder.AckDueTracker.RemoveSlotIfPresent(packet.SourceClient, packet.Sequence); err != nil {
		log.Printf("ERROR [AckWatch][ATTENTION] failed to persist settlement of owed acknowledgement seq=%d: %v; queued for retry",
			packet.Sequence, err)
		return false
	}
	return true
}

// retryAckDueLocked re-applies the intents whose durable write failed before.
//
// It is driven by the ack-due calls AND by the ack-watch tick through
// OverdueAcks. The calls alone are not enough: they only happen while packets
// are moving, and the case that matters most is storage recovering while the
// relayer is idle and the acknowledgement never comes back. Left to the calls,
// that debt stays in RAM until the process restarts and then vanishes -- which
// is precisely the restart this record exists to survive.
func (s *Services) retryAckDueLocked() {
	for key, intent := range s.ackDue.pending {
		var done bool
		if intent.settle {
			done = s.removeAckDueLocked(intent.packet)
			if done {
				delete(s.ackDue.sightings, key) // ClearAckDue dropped it already; NoteAckObserved re-adds none while the removal is queued
			}
		} else {
			done = s.BatchBuilder.AckDueTracker.Add(intent.packet, 0)
		}
		if done {
			delete(s.ackDue.pending, key)
		}
	}
}

// PendingAckDueWrites is the number of ack-due records that have not reached
// disk. It is reported rather than acted on: a durable write that keeps failing
// is a storage problem, and the count is what says whether it is one packet or
// every packet.
func (s *Services) PendingAckDueWrites() int {
	s.ackDue.mu.Lock()
	defer s.ackDue.mu.Unlock()
	return len(s.ackDue.pending)
}

// OverdueAcks names the packets whose acknowledgement has been owed longer than
// threshold, oldest first, each with how far this process got with it. It
// returns rendered identities rather than packets because the caller reports
// them: the sequence and the client are what an operator needs, and handing
// back packets would invite the report to grow into a second decision point.
//
// The selection is by age alone and the stage only describes it: an
// acknowledgement that was observed is still owed, and still listed.
func (s *Services) OverdueAcks(threshold time.Duration) []OverdueAck {
	// Flush before reporting. This runs on the ack-watch tick, which is the only
	// clock this bookkeeping has: without it a debt whose write failed is retried
	// only when the next packet moves, so an idle relayer whose storage came back
	// keeps the record in RAM and loses it at the next restart. Reporting what is
	// overdue is also exactly the moment to make sure what we know is on disk.
	s.ackDue.mu.Lock()
	defer s.ackDue.mu.Unlock()
	s.retryAckDueLocked()

	due := s.BatchBuilder.AckDueTracker.OlderThan(threshold)
	overdue := make([]OverdueAck, 0, len(due))
	for _, packet := range due {
		overdue = append(overdue, OverdueAck{
			Name:  fmt.Sprintf("seq=%d src=%s", packet.Sequence, packet.SourceClient),
			Stage: s.ackDue.stageLocked(packet),
		})
	}
	return overdue
}
