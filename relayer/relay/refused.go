// This file holds the packet filter (#611): the check that keeps the relayer
// from spending anything on a packet it does not serve. It is separate from
// batch.go because it is not part of a batch's journey -- a refused packet never
// starts one -- and from module.go because the module only installs it.
package relay

import (
	"errors"
	"fmt"
	"log"
	"strings"

	"relayer/chain"
)

// refusedEvent is an event the packet filter turned away, with its reason.
type refusedEvent struct {
	event  chain.Event
	reason error
}

// refuseEvents runs the packet filter over a batch and reports, per event,
// whether it was refused, and whether a refused send failed to be tracked (both
// nil when nothing was refused). It logs one line for the whole batch, not one
// per packet: the packets it refuses are made by whoever wants the relayer to
// pay for them, so their number is theirs to choose.
//
// A refused event is not relayed, not re-queued and not held by the drop
// ledger, so widening allowed_ports later brings it back through the flush
// backstop for as long as its commitment is outstanding.
//
// A refused send is still handed to the track hook. The filter refuses it
// delivery, but when only its destination port is refused its source app is one
// this relayer serves, and the timeout -- which runs only that app -- refunds
// the user. The hook records nothing when the source port is refused too
// (services.trackSend), so a junk send still costs nothing.
func (m *Module) refuseEvents(events []chain.Event, where string) (refused, trackFailed []bool) {
	if m.filter == nil {
		return nil, nil
	}
	var list []refusedEvent
	for i, e := range events {
		err := m.filter(e.Type, e.Raw)
		if err == nil {
			continue
		}
		if refused == nil {
			refused = make([]bool, len(events))
		}
		refused[i] = true
		list = append(list, refusedEvent{event: e, reason: err})
		if !m.trackRefusedSend(e, err) {
			if trackFailed == nil {
				trackFailed = make([]bool, len(events))
			}
			trackFailed[i] = true
			log.Printf("WARN [%s Relay] track refused send seq=%d height=%d: durable write failed; re-queueing", m.name, e.Sequence, e.Height)
		}
	}
	if len(list) > 0 {
		log.Printf("[%s Relay] %s: ignoring %d packet(s) outside allowed_ports: %s",
			m.name, where, len(list), describeRefused(list))
	}
	return refused, trackFailed
}

// trackRefusedSend hands a refused send to the track hook, unless a terminal
// event already settled it or the filter could not read it (ErrUndecodable). It
// reports false only when the durable write failed.
func (m *Module) trackRefusedSend(e chain.Event, reason error) bool {
	if e.Type != chain.SendPacket || m.track == nil || errors.Is(reason, ErrUndecodable) {
		return true
	}
	if m.pendingSettled != nil && m.pendingSettled(e.Raw) {
		return true
	}
	return m.track(e.Raw, e.Height)
}

// allRefused reports whether refuseEvents refused every event of a batch.
func allRefused(refused []bool) bool {
	if refused == nil {
		return false
	}
	for _, r := range refused {
		if !r {
			return false
		}
	}
	return true
}

// keepAllowed returns the events the packet filter allows, logging the rest.
// A refused send whose tracking failed is not retried here: the flush finds it
// again on its next pass.
func (m *Module) keepAllowed(events []chain.Event, where string) []chain.Event {
	refused, _ := m.refuseEvents(events, where)
	if refused == nil {
		return events
	}
	kept := make([]chain.Event, 0, len(events))
	for i, e := range events {
		if !refused[i] {
			kept = append(kept, e)
		}
	}
	return kept
}

// describeRefused names the refused packets, capped like describeEvents.
func describeRefused(list []refusedEvent) string {
	shown := list
	if len(shown) > waitListLimit {
		shown = shown[:waitListLimit]
	}
	parts := make([]string, 0, len(shown))
	for _, r := range shown {
		parts = append(parts, fmt.Sprintf("%s seq=%d h=%d (%v)", r.event.Type, r.event.Sequence, r.event.Height, r.reason))
	}
	out := strings.Join(parts, ", ")
	if len(list) > len(shown) {
		out += fmt.Sprintf(", +%d more", len(list)-len(shown))
	}
	return out
}
