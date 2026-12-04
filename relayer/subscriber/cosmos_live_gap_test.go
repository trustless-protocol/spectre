package subscriber

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"relayer/services"
)

// #598 item 3: the live path scanned the gap up to the block before a live
// event and then set the recovery cursor to the event's height. The newest
// blocks may not be in the tx index yet, and TxSearch answers "nothing" for
// them, so a packet the live path had missed there was skipped for good.
func TestCosmosLiveGapRange(t *testing.T) {
	const lag = cosmosIndexerLagBlocks
	cases := []struct {
		name                     string
		cursor, liveHeight, head uint64
		from, to                 uint64
		ok                       bool
	}{
		{name: "head far above the event: up to the block before it", cursor: 100, liveHeight: 150, head: 1000, from: 100, to: 149, ok: true},
		{name: "event at the head: stops at the indexed height", cursor: 100, liveHeight: 150, head: 150, from: 100, to: 150 - lag, ok: true},
		{name: "event one below the head: still the indexed height", cursor: 100, liveHeight: 149, head: 150, from: 100, to: 150 - lag, ok: true},
		{name: "indexed height equals the block before the event", cursor: 100, liveHeight: 149, head: 148 + lag, from: 100, to: 148, ok: true},
		{name: "a single indexed height", cursor: 148, liveHeight: 150, head: 148 + lag, from: 148, to: 148, ok: true},
		{name: "cursor already past the indexed height", cursor: 149, liveHeight: 150, head: 150},
		{name: "cursor at the event", cursor: 150, liveHeight: 150, head: 1000},
		{name: "chain shorter than the lag", cursor: 1, liveHeight: 2, head: lag},
		{name: "no cursor", cursor: 0, liveHeight: 150, head: 1000},
		{name: "no event height", cursor: 100, liveHeight: 0, head: 1000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			from, to, ok := cosmosLiveGapRange(tc.cursor, tc.liveHeight, tc.head)
			if from != tc.from || to != tc.to || ok != tc.ok {
				t.Fatalf("cosmosLiveGapRange(%d, %d, %d) = [%d,%d] %v, want [%d,%d] %v",
					tc.cursor, tc.liveHeight, tc.head, from, to, ok, tc.from, tc.to, tc.ok)
			}
			if ok && to > cosmosIndexedHeight(tc.head) {
				t.Fatalf("range ends at %d, above the indexed height %d", to, cosmosIndexedHeight(tc.head))
			}
		})
	}
}

func TestProcessLiveCosmosEvent_StopsAtTheIndexedHeight(t *testing.T) {
	const head = emptyTxSearchHead // the stub's chain head
	indexed := cosmosIndexedHeight(head)

	for _, tc := range []struct {
		name       string
		liveHeight uint64
	}{
		{name: "an event in the head block", liveHeight: head},
		{name: "an event one block below the head", liveHeight: head - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const cursorBefore = uint64(900)
			deps, queries := emptyTxSearchCosmosDeps(t, "08-wasm-0", "eth-router-0")
			s := NewSubscriber()
			cursor := cursorBefore

			s.processLiveCosmosEvent(context.Background(), deps, services.NewBatchBuilder(), &cursor,
				map[cosmosEventKey]struct{}{}, &cosmosLiveHealth{}, liveEventAtHeight(int64(tc.liveHeight)))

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

	// The steady state: the cursor already sits just above the indexed height.
	// There is nothing safe to scan, so no query is sent and the cursor stays.
	t.Run("nothing indexed below the event leaves the cursor alone", func(t *testing.T) {
		deps, queries := emptyTxSearchCosmosDeps(t, "08-wasm-0", "eth-router-0")
		s := NewSubscriber()
		cursor := indexed + 1
		health := &cosmosLiveHealth{}

		s.processLiveCosmosEvent(context.Background(), deps, services.NewBatchBuilder(), &cursor,
			map[cosmosEventKey]struct{}{}, health, liveEventAtHeight(int64(head)))

		if asked := queries.all(); len(asked) != 0 {
			t.Fatalf("scanned %v although nothing below the event is indexed yet", asked)
		}
		if cursor != indexed+1 {
			t.Fatalf("cursor moved to %d without a scan", cursor)
		}
		if health.events != 1 {
			t.Fatalf("live health recorded %d events, want the event still counted", health.events)
		}
	})

	// What the change protects: after the live event, a periodic pass that sees
	// the chain two blocks further on starts at the heights the live path left.
	t.Run("the periodic pass reads the heights the live path left", func(t *testing.T) {
		deps, _ := emptyTxSearchCosmosDeps(t, "08-wasm-0", "eth-router-0")
		s := NewSubscriber()
		cursor := uint64(900)

		s.processLiveCosmosEvent(context.Background(), deps, services.NewBatchBuilder(), &cursor,
			map[cosmosEventKey]struct{}{}, &cosmosLiveHealth{}, liveEventAtHeight(int64(head)))

		from, to, ok := cosmosScanRange(cursor, head+cosmosIndexerLagBlocks)
		if !ok || from != indexed+1 || to != head {
			t.Fatalf("next pass scans [%d,%d] %v, want [%d,%d]: heights %d-%d would never be read",
				from, to, ok, indexed+1, head, indexed+1, head)
		}
	})
}
