package evmflush

import (
	"testing"

	ethcommon "github.com/ethereum/go-ethereum/common"
)

func TestRefusedSends(t *testing.T) {
	var r RefusedSends
	junk := Slot{Sequence: 5, Value: ethcommon.HexToHash("0x01")}
	if r.Known(junk) {
		t.Fatal("an empty set knows a send")
	}
	r.Remember(junk)
	if !r.Known(junk) {
		t.Fatal("a remembered send is not known")
	}
	// A re-created client reuses sequences: same position, another packet.
	if r.Known(Slot{Sequence: 5, Value: ethcommon.HexToHash("0x02")}) {
		t.Fatal("a different packet at a remembered sequence was skipped; it must be resolved afresh")
	}

	far := Slot{Sequence: 900, Value: ethcommon.HexToHash("0x03")}
	r.Remember(far)
	// The probe of [1, 10] found nothing outstanding: seq 5 was cleared. Seq 900
	// is outside what this pass probed, so nothing is known about it.
	r.Prune(1, 10, nil)
	if r.Known(junk) || !r.Known(far) || r.Len() != 1 {
		t.Fatalf("after pruning [1,10]: junk known=%v far known=%v len=%d, want false, true, 1", r.Known(junk), r.Known(far), r.Len())
	}
	r.Prune(800, 1000, []Slot{far})
	if !r.Known(far) {
		t.Fatal("a send still outstanding was pruned")
	}
}
