package subscriber

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"relayer/services"
)

// #598 item 3: the live path scanned the gap up to the block before a live
// event and then set the recovery cursor to the event's height. A node that has
// not indexed the newest blocks yet answers TxSearch with "nothing" for them, so
// gap recovery never read a packet the live path had missed there. It then
// waited for the packet flush, which runs every few minutes.
//
// It now follows the periodic pass's rule, with the event's own height as the
// head: it stops cosmosIndexerLagBlocks short of the event, and the cursor moves
// only as far as the scan read.
func TestProcessLiveCosmosEvent_StopsAtTheIndexedHeight(t *testing.T) {
	const head = emptyTxSearchHead // the stub's chain head

	for _, tc := range []struct {
		name       string
		liveHeight uint64
		// observedHead is the highest head an earlier read returned; zero means
		// the live path reads the head itself.
		observedHead uint64
	}{
		{name: "an event in the head block", liveHeight: head},
		// The head is known to be far above the event. The scan still stops short
		// of the event, not of the head.
		{name: "an event far below the head", liveHeight: head - 50, observedHead: head},
		// observedHead never goes down. A node behind it that answers now (another
		// node behind the same endpoint, or one that took over) has indexed no
		// further than its own head, which the event's height is the evidence for.
		{name: "an earlier head read above the node that answers now", liveHeight: head, observedHead: 2 * head},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const cursorBefore = uint64(900)
			indexed := cosmosIndexedHeight(tc.liveHeight)
			deps, queries := emptyTxSearchCosmosDeps(t, "08-wasm-0", "eth-router-0")
			s := NewSubscriber()
			cursor := cursorBefore

			s.processLiveCosmosEvent(context.Background(), deps, services.NewBatchBuilder(), &cursor,
				map[cosmosEventKey]struct{}{}, &cosmosLiveHealth{observedHead: tc.observedHead},
				liveEventAtHeight(int64(tc.liveHeight)))

			asked := queries.all()
			if len(asked) == 0 {
				t.Fatal("no tx_search was issued, so no gap was scanned")
			}
			wantRange := fmt.Sprintf("tx.height >= %d AND tx.height <= %d", cursorBefore, indexed)
			for _, q := range asked {
				if !strings.Contains(q, wantRange) {
					t.Fatalf("scanned %q, want the range %q: heights above %d may not be indexed yet",
						q, wantRange, indexed)
				}
			}
			if cursor != indexed+1 {
				t.Fatalf("cursor = %d, want %d: it must stop where the scan stopped, so the periodic "+
					"pass still reads heights %d-%d", cursor, indexed+1, indexed+1, tc.liveHeight)
			}
		})
	}

	// The steady state: the cursor already sits just above the indexed height,
	// as it does for a second event in the same block. There is nothing safe to
	// scan, so no query is sent and the cursor stays.
	t.Run("nothing indexed below the event leaves the cursor alone", func(t *testing.T) {
		deps, queries := emptyTxSearchCosmosDeps(t, "08-wasm-0", "eth-router-0")
		s := NewSubscriber()
		cursorBefore := cosmosIndexedHeight(head) + 1
		cursor := cursorBefore
		health := &cosmosLiveHealth{}

		s.processLiveCosmosEvent(context.Background(), deps, services.NewBatchBuilder(), &cursor,
			map[cosmosEventKey]struct{}{}, health, liveEventAtHeight(int64(head)))

		if asked := queries.all(); len(asked) != 0 {
			t.Fatalf("scanned %v although nothing below the event is indexed yet", asked)
		}
		if cursor != cursorBefore {
			t.Fatalf("cursor moved from %d to %d without a scan", cursorBefore, cursor)
		}
		if health.events != 1 {
			t.Fatalf("live health recorded %d events, want the event still counted", health.events)
		}
	})
}

// The loss itself, with the indexer lag played by the stub. A transaction sits
// in the block before a live event, the live path never delivered it, and the
// node has not indexed that block when the event arrives. Two blocks later it
// has, and the periodic pass must be the one that reads it.
func TestLiveCosmosEvent_LeavesUnindexedHeightsToThePeriodicPass(t *testing.T) {
	const (
		ours       = "eth-router-0"
		liveHeight = uint64(1000)
		missedAt   = liveHeight - 1
	)

	var mu sync.Mutex
	indexedUpTo := missedAt - 1 // the node has not written the missed height yet
	delivered := 0              // times the node returned the missed transaction
	answer := func(from, to uint64) (int, bool) {
		mu.Lock()
		defer mu.Unlock()
		if from <= missedAt && missedAt <= to && missedAt <= indexedUpTo {
			delivered++
			return 1, false
		}
		return 0, false
	}

	s := NewSubscriber()
	cursor := uint64(900)
	seen := map[cosmosEventKey]struct{}{}
	health := &cosmosLiveHealth{}

	atEvent := rangedTxSearchCosmosDeps(t, int64(liveHeight), ours, answer)
	s.processLiveCosmosEvent(context.Background(), atEvent, services.NewBatchBuilder(), &cursor,
		seen, health, liveEventAtHeight(int64(liveHeight)))

	if cursor > missedAt {
		t.Fatalf("cursor = %d after the live event: gap recovery will never read height %d, "+
			"which the node had not indexed", cursor, missedAt)
	}

	// Two blocks later the node has indexed everything up to the event.
	mu.Lock()
	indexedUpTo = liveHeight
	mu.Unlock()
	later := rangedTxSearchCosmosDeps(t, int64(liveHeight+cosmosIndexerLagBlocks), ours, answer)
	var quiet uint64
	if _, err := s.recoverCosmosGapToLatest(context.Background(), later, services.NewBatchBuilder(),
		&cursor, seen, &quiet, health, &blockRate{}); err != nil {
		t.Fatalf("periodic pass: %v", err)
	}

	mu.Lock()
	got := delivered
	mu.Unlock()
	if got == 0 {
		t.Fatalf("the periodic pass did not read the transaction at height %d", missedAt)
	}
	if cursor != liveHeight+1 {
		t.Fatalf("cursor = %d after the periodic pass, want %d", cursor, liveHeight+1)
	}
}
