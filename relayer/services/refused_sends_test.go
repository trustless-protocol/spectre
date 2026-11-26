package services

import (
	"sync"
	"testing"

	ethcommon "github.com/ethereum/go-ethereum/common"
)

func TestRefusedSends(t *testing.T) {
	var r RefusedSends
	junk := ethcommon.HexToHash("0x01")
	if r.Known("client-0", 5, junk) {
		t.Fatal("an empty set knows a send")
	}
	r.Remember("client-0", 5, junk)
	if !r.Known("client-0", 5, junk) {
		t.Fatal("a remembered send is not known")
	}
	// A re-created client reuses sequences: same position, another packet.
	if r.Known("client-0", 5, ethcommon.HexToHash("0x02")) {
		t.Fatal("a different packet at a remembered sequence was skipped; it must be resolved afresh")
	}
	// Another client's sequence 5 is another packet altogether.
	if r.Known("client-1", 5, junk) {
		t.Fatal("a send on another client was taken for a remembered one")
	}

	far := ethcommon.HexToHash("0x03")
	r.Remember("client-0", 900, far)
	r.Remember("client-1", 5, junk)
	// A probe of client-0's [1, 10] found nothing outstanding: seq 5 was
	// cleared. Seq 900 is outside the window and client-1 is another client.
	r.Prune("client-0", 1, 10, nil)
	if r.Known("client-0", 5, junk) || !r.Known("client-0", 900, far) || !r.Known("client-1", 5, junk) {
		t.Fatal("prune touched something outside the probed client and window, or kept a cleared send")
	}
	r.Prune("client-0", 800, 1000, []uint64{900})
	if !r.Known("client-0", 900, far) || r.Len() != 2 {
		t.Fatalf("a send still outstanding was pruned (len %d)", r.Len())
	}

	var none *RefusedSends
	none.Remember("client-0", 1, junk)
	none.Prune("client-0", 1, 2, nil)
	if none.Known("client-0", 1, junk) || none.Len() != 0 {
		t.Fatal("a nil set must remember nothing")
	}
}

// The send leg and the ack leg that share a set run on separate goroutines.
func TestRefusedSends_ConcurrentUse(t *testing.T) {
	var r RefusedSends
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for seq := uint64(1); seq <= 100; seq++ {
				r.Remember("client-0", seq, ethcommon.Hash{byte(g)})
				r.Known("client-0", seq, ethcommon.Hash{byte(g)})
				r.Prune("client-0", seq, seq, []uint64{seq})
			}
		}(g)
	}
	wg.Wait()
	if r.Len() != 100 {
		t.Fatalf("len = %d, want 100", r.Len())
	}
}
