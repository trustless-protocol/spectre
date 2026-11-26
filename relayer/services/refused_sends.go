package services

import (
	"sync"

	ethcommon "github.com/ethereum/go-ethereum/common"
)

// RefusedSends remembers the outstanding EVM sends whose source app
// allowed_ports refuses (#611). Such a send is never relayed and never timed
// out, so its commitment stays on the router for good. Every enumeration pass
// that probes those commitments would otherwise pay for it again: the EVM and
// L2 send legs resolve its log (up to evmflush.MaxLogChunks queries), and the
// Cosmos ack leg, which probes the same router commitments, asks Cosmos for an
// acknowledgement. Anyone can make these: addIBCApp(address) is permissionless.
//
// One set per BatchBuilder, so every source of a Services sees what the others
// learned: the EVM (or L2) send leg finds out a send is refused, because only
// it reads the packet, and the Cosmos ack leg skips it too.
//
// Entries are keyed by router client and sequence and keep the commitment the
// slot held, so a re-created client that reuses a sequence for another packet
// is resolved afresh rather than skipped. The flush loops of a Services run on
// separate goroutines, hence the lock. A nil set remembers nothing.
type RefusedSends struct {
	mu   sync.Mutex
	sent map[refusedSendKey]ethcommon.Hash
}

type refusedSendKey struct {
	clientID string
	sequence uint64
}

// Known reports whether the send at clientID/sequence, holding commitment, was
// already found refused.
func (r *RefusedSends) Known(clientID string, sequence uint64, commitment ethcommon.Hash) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	held, ok := r.sent[refusedSendKey{clientID, sequence}]
	return ok && held == commitment
}

// Remember records the send at clientID/sequence, holding commitment, as
// refused.
func (r *RefusedSends) Remember(clientID string, sequence uint64, commitment ethcommon.Hash) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sent == nil {
		r.sent = make(map[refusedSendKey]ethcommon.Hash)
	}
	r.sent[refusedSendKey{clientID, sequence}] = commitment
}

// Prune forgets the refused sends of clientID in [lo, hi] that a probe of that
// window no longer found outstanding -- someone else timed them out -- so the
// set never holds more than the router still does. It walks whichever is
// smaller, the set or the window (one probe's worth of sequences), since it runs
// under the lock the other flush loops share on every pass.
func (r *RefusedSends) Prune(clientID string, lo, hi uint64, outstanding []uint64) {
	if r == nil || hi < lo {
		return
	}
	still := make(map[uint64]struct{}, len(outstanding))
	for _, seq := range outstanding {
		still[seq] = struct{}{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.sent) == 0 {
		return
	}
	if uint64(len(r.sent)) <= hi-lo {
		for key := range r.sent {
			if key.clientID != clientID || key.sequence < lo || key.sequence > hi {
				continue
			}
			if _, open := still[key.sequence]; !open {
				delete(r.sent, key)
			}
		}
		return
	}
	for seq := lo; ; seq++ {
		if _, open := still[seq]; !open {
			delete(r.sent, refusedSendKey{clientID, seq})
		}
		if seq == hi {
			return
		}
	}
}

// Len is how many refused sends are remembered.
func (r *RefusedSends) Len() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.sent)
}
