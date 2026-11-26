// This file holds the packet filter (#611): the check that keeps the relayer
// from spending anything on a packet it does not serve. It is separate from
// batch.go because it is not part of a batch's journey -- a refused packet never
// starts one -- and from module.go because the module only installs it.
package relay

import (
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
// whether it was refused (nil when nothing was). It logs one line for the whole
// batch, not one per packet: the packets it refuses are made by whoever wants the
// relayer to pay for them, so their number is theirs to choose.
//
// A refused event is not relayed, not tracked, not re-queued and not held by
// the drop ledger. Nothing is written about it, so widening allowed_ports later
// brings it back through the flush backstop for as long as its commitment is
// outstanding.
func (m *Module) refuseEvents(events []chain.Event, where string) []bool {
	if m.filter == nil {
		return nil
	}
	var refused []bool
	var list []refusedEvent
	for i, e := range events {
		err := m.filter(e.Raw)
		if err == nil {
			continue
		}
		if refused == nil {
			refused = make([]bool, len(events))
		}
		refused[i] = true
		list = append(list, refusedEvent{event: e, reason: err})
	}
	if len(list) > 0 {
		log.Printf("[%s Relay] %s: ignoring %d packet(s) outside allowed_ports: %s",
			m.name, where, len(list), describeRefused(list))
	}
	return refused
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
func (m *Module) keepAllowed(events []chain.Event, where string) []chain.Event {
	refused := m.refuseEvents(events, where)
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
