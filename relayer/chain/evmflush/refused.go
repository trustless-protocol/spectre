package evmflush

import ethcommon "github.com/ethereum/go-ethereum/common"

// RefusedSends remembers the outstanding sends whose source app allowed_ports
// refuses (#611). Such a send is never relayed and never timed out, so its
// commitment stays on the router for good, and without this every pass of the
// enumeration backstop would resolve its log again -- up to MaxLogChunks log
// queries each, out of the same budget the sends the block scan really missed
// need. Anyone can make these: addIBCApp(address) is permissionless.
//
// Entries are keyed by sequence and keep the commitment the slot held, so a
// re-created client that reuses a sequence for another packet is resolved
// afresh rather than skipped.
//
// It belongs to the flush state and is touched only by the flush goroutine, so
// it has no lock.
type RefusedSends struct {
	bySequence map[uint64]ethcommon.Hash
}

// Known reports whether slot holds a send this backstop already refused.
func (r *RefusedSends) Known(slot Slot) bool {
	value, ok := r.bySequence[slot.Sequence]
	return ok && value == slot.Value
}

// Remember records the send in slot as refused.
func (r *RefusedSends) Remember(slot Slot) {
	if r.bySequence == nil {
		r.bySequence = make(map[uint64]ethcommon.Hash)
	}
	r.bySequence[slot.Sequence] = slot.Value
}

// Prune forgets the refused sends in [lo, hi] that the probe no longer found
// outstanding -- someone else timed them out -- so the set never holds more
// than the router still does.
func (r *RefusedSends) Prune(lo, hi uint64, outstanding []Slot) {
	if len(r.bySequence) == 0 {
		return
	}
	still := make(map[uint64]struct{}, len(outstanding))
	for _, slot := range outstanding {
		still[slot.Sequence] = struct{}{}
	}
	for seq := range r.bySequence {
		if seq < lo || seq > hi {
			continue
		}
		if _, ok := still[seq]; !ok {
			delete(r.bySequence, seq)
		}
	}
}

// Len is how many refused sends are remembered.
func (r *RefusedSends) Len() int { return len(r.bySequence) }
