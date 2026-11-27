package relay

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"relayer/chain"
	"relayer/services"
)

// batchRecordingDest records the size of every packet submission and can act in
// the middle of one: onRelay runs inside RelayPackets, with batchMu held.
type batchRecordingDest struct {
	mockDest
	sizes    []int
	receipts int // HasPacketReceipt calls
	onRelay  func(call int)
}

func (d *batchRecordingDest) RelayPackets(ctx context.Context, packets []chain.RelayPacket) (int, error) {
	d.sizes = append(d.sizes, len(packets))
	if d.onRelay != nil {
		d.onRelay(len(d.sizes))
	}
	return d.mockDest.RelayPackets(ctx, packets)
}

func (d *batchRecordingDest) HasPacketReceipt(ctx context.Context, raw []byte) (bool, error) {
	d.receipts++
	return d.mockDest.HasPacketReceipt(ctx, raw)
}

// errHookContext runs onErr on every Err call, on the caller's goroutine.
type errHookContext struct {
	context.Context
	onErr func()
}

func (c errHookContext) Err() error {
	c.onErr()
	return c.Context.Err()
}

func backlog(first uint64, n int, height uint64) []chain.Event {
	events := make([]chain.Event, n)
	for i := range events {
		seq := first + uint64(i)
		events[i] = chain.Event{Type: chain.SendPacket, Sequence: seq, Height: height, Raw: fmt.Appendf(nil, "backlog-%d", seq)}
	}
	return events
}

func relayedSequences(packets []chain.RelayPacket) []uint64 {
	seqs := make([]uint64, len(packets))
	for i, p := range packets {
		seqs[i] = p.Sequence
	}
	return seqs
}

// #606 P1-5. The flush handed everything one pass enumerated -- up to 200 sends
// and 200 acknowledgements after an outage -- to a single relayLocked call, and
// so to one destination transaction: on an EVM destination one multicall the size
// of the backlog, at a gas limit that does not grow with it, with every proof
// built under batchMu. The live path never sends more than batch_size at once.
func TestFlushOnce_SendsTheBacklogInBatches(t *testing.T) {
	t.Run("a backlog goes out in batches of the configured size", func(t *testing.T) {
		src := &listerSource{mockSource: mockSource{latest: 100, relayable: 100}, candidate: backlog(1, 12, 40)}
		dst := &batchRecordingDest{}
		m := NewModule("cosmos->eth", "client-0", src, dst, &mockBuilder{}, WithPacketFlush(0, 5))

		out := captureLog(func() { m.flushOnce(context.Background(), src) })

		if !slices.Equal(dst.sizes, []int{5, 5, 2}) {
			t.Fatalf("submissions of %v packets, want [5 5 2]: one transaction per batch_size, as the live path sends", dst.sizes)
		}
		if len(dst.relayed) != 12 {
			t.Fatalf("relayed %d packets, want all 12", len(dst.relayed))
		}
		for _, want := range []string{"(batch 1 of 3)", "(batch 3 of 3)"} {
			if !strings.Contains(out, want) {
				t.Fatalf("the flush line must say which batch it is (%q):\n%s", want, out)
			}
		}
	})

	t.Run("a module without the option batches at the default size", func(t *testing.T) {
		src := &listerSource{mockSource: mockSource{latest: 100, relayable: 100}, candidate: backlog(1, services.DefaultBatchSize+2, 40)}
		dst := &batchRecordingDest{}
		m := NewModule("cosmos->eth", "client-0", src, dst, &mockBuilder{})

		captureLog(func() { m.flushOnce(context.Background(), src) })

		if want := []int{services.DefaultBatchSize, 2}; !slices.Equal(dst.sizes, want) {
			t.Fatalf("submissions of %v packets, want %v", dst.sizes, want)
		}
	})

	// The receipt re-check under batchMu is what stops the flush submitting a
	// duplicate receive for a packet a live batch relayed underneath it. With one
	// lock per batch, every batch has to make that check for itself.
	t.Run("each batch re-checks receipts under its own lock", func(t *testing.T) {
		src := &listerSource{mockSource: mockSource{latest: 100, relayable: 100}, candidate: backlog(1, 10, 40)}
		dst := &batchRecordingDest{}
		// Everything still outstanding is delivered by someone else while the
		// first batch is on its way.
		dst.onRelay = func(call int) {
			if call == 1 {
				dst.hasReceipt = true
			}
		}
		m := NewModule("cosmos->eth", "client-0", src, dst, &mockBuilder{}, WithPacketFlush(0, 5))

		out := captureLog(func() { m.flushOnce(context.Background(), src) })

		if !slices.Equal(dst.sizes, []int{5}) {
			t.Fatalf("submissions of %v packets, want [5]: the second batch was delivered before its lock was taken", dst.sizes)
		}
		if strings.Contains(out, "(batch 2 of 2)") {
			t.Fatalf("a batch whose packets were all relayed underneath it must stay quiet:\n%s", out)
		}
	})

	// Releasing batchMu between batches is the point of taking it per batch: the
	// live path gets in during a long pass instead of after all of it.
	//
	// Observed from the context, whose Err the pass consults between batches,
	// outside any lock. Once the first batch is submitted, a free batchMu at one
	// of those calls is a moment the live path could have taken it. The flush
	// used to hold it from the first batch to the last, so every Err call after
	// the submission found it held.
	t.Run("batchMu is free between batches", func(t *testing.T) {
		src := &listerSource{mockSource: mockSource{latest: 100, relayable: 100}, candidate: backlog(1, 15, 40)}
		dst := &batchRecordingDest{}
		m := NewModule("cosmos->eth", "client-0", src, dst, &mockBuilder{}, WithPacketFlush(0, 5))

		freeBetween := false
		ctx := errHookContext{Context: context.Background(), onErr: func() {
			if len(dst.sizes) == 0 || len(dst.sizes) == 3 {
				return // before the first batch, or after the last
			}
			if m.batchMu.TryLock() {
				m.batchMu.Unlock()
				freeBetween = true
			}
		}}

		captureLog(func() { m.flushOnce(ctx, src) })

		if !slices.Equal(dst.sizes, []int{5, 5, 5}) {
			t.Fatalf("submissions of %v packets, want [5 5 5]", dst.sizes)
		}
		if !freeBetween {
			t.Fatal("batchMu was held from the first batch to the last: the live path waits for the whole pass")
		}
	})

	// Every packet of the batch came back re-queued: a failed submission here.
	// The next batch would build a client update and proofs of its own to fail
	// the same way, and so would every one after it.
	t.Run("a batch that relays none of its packets ends the pass", func(t *testing.T) {
		src := &listerSource{mockSource: mockSource{latest: 100, relayable: 100}, candidate: backlog(1, 15, 40)}
		dst := &batchRecordingDest{}
		dst.relayErr = errors.New("rpc down") // transient: every packet re-queued
		m := NewModule("cosmos->eth", "client-0", src, dst, &mockBuilder{}, WithPacketFlush(0, 5))

		out := captureLog(func() { m.flushOnce(context.Background(), src) })

		if !slices.Equal(dst.sizes, []int{5}) {
			t.Fatalf("submissions of %v packets, want [5]: the pass must stop after a batch that moved nothing", dst.sizes)
		}
		if !strings.Contains(out, "batch 1 of 3 relayed none of its 5 packet(s); leaving the other 10 for the next pass") {
			t.Fatalf("stopping early must say how much was left:\n%s", out)
		}
	})

	// The stop rule is only sound because batches go out lowest height first: a
	// batch the source cannot prove yet then means nothing after it can be proven
	// either. Listed in enumeration order instead, the unprovable packets came
	// first and the provable ones behind them were never reached.
	t.Run("packets the source cannot prove yet do not hold back older ones", func(t *testing.T) {
		candidates := append(backlog(1, 5, 150), backlog(6, 3, 40)...) // relayable is 100
		src := &listerSource{mockSource: mockSource{latest: 100, relayable: 100}, candidate: candidates}
		dst := &batchRecordingDest{}
		m := NewModule("cosmos->eth", "client-0", src, dst, &mockBuilder{}, WithPacketFlush(0, 5))

		captureLog(func() { m.flushOnce(context.Background(), src) })

		if got := relayedSequences(dst.relayed); !slices.Equal(got, []uint64{6, 7, 8}) {
			t.Fatalf("relayed sequences %v, want [6 7 8]: the three provable packets sit behind five that are not", got)
		}
	})

	// Every receipt check on a cancelled context fails and logs that its packet is
	// relayed anyway, so a shutdown in the middle of a long pass must not walk the
	// remaining batches.
	t.Run("a cancelled context stops the pass between batches", func(t *testing.T) {
		src := &listerSource{mockSource: mockSource{latest: 100, relayable: 100}, candidate: backlog(1, 15, 40)}
		dst := &batchRecordingDest{}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		atCancel := -1
		dst.onRelay = func(call int) {
			if call == 1 {
				cancel()
				atCancel = dst.receipts
			}
		}
		m := NewModule("cosmos->eth", "client-0", src, dst, &mockBuilder{}, WithPacketFlush(0, 5))

		captureLog(func() { m.flushOnce(ctx, src) })

		if !slices.Equal(dst.sizes, []int{5}) {
			t.Fatalf("submissions of %v packets, want [5]", dst.sizes)
		}
		if dst.receipts != atCancel {
			t.Fatalf("%d receipt queries after shutdown, want none", dst.receipts-atCancel)
		}
	})
}
