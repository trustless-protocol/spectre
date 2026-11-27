package relay

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"relayer/chain"
	"relayer/services"
)

// batchRecordingDest records the size of every packet submission and can act in
// the middle of one: onRelay runs inside RelayPackets, with batchMu held, and
// onReceipt inside HasPacketReceipt.
type batchRecordingDest struct {
	mockDest
	sizes     []int
	receipts  int // HasPacketReceipt calls
	onRelay   func(call int)
	onReceipt func(call int)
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
	if d.onReceipt != nil {
		d.onReceipt(d.receipts)
	}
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
	//
	// The between-batches ctx check is this test's only observation point. If it
	// goes, every remaining Err call runs under the lock and this test fails with
	// the message below although the lock may be free: read that failure as "no
	// Err call between batches" first.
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

	// The destination did not take the batch's transaction. The next batch would
	// build a client update and proofs of its own to fail the same way, and so
	// would every one after it.
	t.Run("a batch the destination did not take ends the pass", func(t *testing.T) {
		src := &listerSource{mockSource: mockSource{latest: 100, relayable: 100}, candidate: backlog(1, 15, 40)}
		dst := &batchRecordingDest{}
		dst.relayErr = errors.New("rpc down") // transient: every packet re-queued
		m := NewModule("cosmos->eth", "client-0", src, dst, &mockBuilder{}, WithPacketFlush(0, 5))

		out := captureLog(func() { m.flushOnce(context.Background(), src) })

		if !slices.Equal(dst.sizes, []int{5}) {
			t.Fatalf("submissions of %v packets, want [5]: the pass must stop after a batch that stalled", dst.sizes)
		}
		if !strings.Contains(out, "batch 1 of 3 stalled; leaving the other 10 packet(s) for the next pass") {
			t.Fatalf("stopping early must say how much was left:\n%s", out)
		}
		if note, _ := beatNote(m, workerPacketFlush); !strings.Contains(note, "batch 1 of 3 stalled; 10 left for the next pass") {
			t.Fatalf("flush heartbeat = %q, want it to say the pass stopped and what is left", note)
		}
	})

	// A held direction refuses every batch the same way, so the pass stops at the
	// first one rather than walking the rest through receipt queries for nothing.
	t.Run("a held direction ends the pass at the first batch", func(t *testing.T) {
		src := &listerSource{mockSource: mockSource{latest: 100, relayable: 100}, candidate: backlog(1, 15, 40)}
		dst := &batchRecordingDest{}
		m := NewModule("cosmos->eth", "client-0", src, dst, &mockBuilder{}, WithPacketFlush(0, 5))
		m.clientInactive = true
		m.clientProbeAt = time.Now().Add(time.Hour)

		out := captureLog(func() { m.flushOnce(context.Background(), src) })

		if len(dst.sizes) != 0 {
			t.Fatalf("submissions of %v packets, want none: the destination client is held", dst.sizes)
		}
		if !strings.Contains(out, "batch 1 of 3 stalled") {
			t.Fatalf("the hold must end the pass at the first batch:\n%s", out)
		}
	})

	// Found in review of the first version, which ended the pass on any batch
	// whose packets all came back re-queued. An acknowledgement whose proof keeps
	// failing is re-queued every pass and has no other exit; five of them at the
	// lowest heights made up the first batch, so every pass stopped there and the
	// packets behind them were never relayed. One packet's failure says nothing
	// about the next batch.
	t.Run("packets that keep failing to prove do not hold back the ones behind them", func(t *testing.T) {
		stuck := make([]chain.Event, 5)
		failing := map[string]bool{}
		for i := range stuck {
			raw := fmt.Appendf(nil, "stuck-ack-%d", i+1)
			stuck[i] = chain.Event{Type: chain.AckPacket, Sequence: uint64(i + 1), Height: 10, Raw: raw, AckBytes: [][]byte{[]byte("ok")}}
			failing[string(raw)] = true
		}
		src := &listerSource{
			mockSource: mockSource{latest: 100, relayable: 100, failMembershipOn: failing},
			candidate:  append(stuck, backlog(100, 5, 40)...),
		}
		dst := &batchRecordingDest{}
		m := NewModule("cosmos->eth", "client-0", src, dst, &mockBuilder{}, WithPacketFlush(0, 5))

		captureLog(func() { m.flushOnce(context.Background(), src) })

		if got := relayedSequences(dst.relayed); !slices.Equal(got, []uint64{100, 101, 102, 103, 104}) {
			t.Fatalf("relayed sequences %v, want [100 101 102 103 104]: five stuck acknowledgements in the first batch held back the second", got)
		}
	})

	// The same for packets above the source's provable height. They cost no
	// client update (relayLocked returns before one), and a later batch may hold
	// packets that are provable.
	t.Run("packets the source cannot prove yet do not hold back the ones behind them", func(t *testing.T) {
		candidates := append(backlog(1, 5, 150), backlog(6, 3, 40)...) // relayable is 100
		src := &listerSource{mockSource: mockSource{latest: 100, relayable: 100}, candidate: candidates}
		dst := &batchRecordingDest{}
		m := NewModule("cosmos->eth", "client-0", src, dst, &mockBuilder{}, WithPacketFlush(0, 5))

		captureLog(func() { m.flushOnce(context.Background(), src) })

		if got := relayedSequences(dst.relayed); !slices.Equal(got, []uint64{6, 7, 8}) {
			t.Fatalf("relayed sequences %v, want [6 7 8]: the three provable packets sit behind five that are not", got)
		}
	})

	// flushOnce leaves held packets out before the batches are cut, so the count
	// has to reach the pass's last heartbeat: with the rest delivered underneath
	// the pass, "settled while this pass ran" alone hid that one packet is held.
	t.Run("the heartbeat names packets held before the batches were cut", func(t *testing.T) {
		held := chain.Event{Type: chain.SendPacket, Sequence: 1, Height: 40, Raw: []byte("held-packet")}
		late := chain.Event{Type: chain.SendPacket, Sequence: 2, Height: 40, Raw: []byte("late-packet")}
		src := &listerSource{mockSource: mockSource{latest: 100, relayable: 100}, candidate: []chain.Event{held, late}}
		// Both outstanding at the first check; late is delivered by the time its
		// batch holds the lock.
		dst := &batchRecordingDest{mockDest: mockDest{receiptAnswers: []bool{false, false, true}}}
		m, _ := newLedgerModule(t, src, dst, &mockBuilder{})
		captureLog(func() { m.recordDrop(held.Type, held.Sequence, held.Raw, errors.New("reverted")) })

		captureLog(func() { m.flushOnce(context.Background(), src) })

		if len(dst.sizes) != 0 {
			t.Fatalf("submissions of %v packets, want none", dst.sizes)
		}
		if note, _ := beatNote(m, workerPacketFlush); note != "2 outstanding, 1 held after a permanent failure" {
			t.Fatalf("flush heartbeat = %q, want the held packet named", note)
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

	// A shutdown that lands inside a batch -- here during its receipt re-check
	// under the lock -- reaches relayLocked's own ctx check, which reports the
	// batch stalled. The pass still stops, but "leaving the rest for the next
	// pass" is false at shutdown, so it must not be logged or recorded.
	t.Run("a shutdown inside a batch ends the pass without a stall line", func(t *testing.T) {
		src := &listerSource{mockSource: mockSource{latest: 100, relayable: 100}, candidate: backlog(1, 15, 40)}
		dst := &batchRecordingDest{}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		dst.onReceipt = func(call int) {
			if call == 16 { // 15 before the batches are cut, then the first batch's re-check
				cancel()
			}
		}
		m := NewModule("cosmos->eth", "client-0", src, dst, &mockBuilder{}, WithPacketFlush(0, 5))

		out := captureLog(func() { m.flushOnce(ctx, src) })

		if len(dst.sizes) != 0 {
			t.Fatalf("submissions of %v packets, want none after shutdown", dst.sizes)
		}
		if strings.Contains(out, "stalled") {
			t.Fatalf("a shutdown is not a stall:\n%s", out)
		}
		if note, _ := beatNote(m, workerPacketFlush); strings.Contains(note, "stalled") {
			t.Fatalf("flush heartbeat = %q, want no stall recorded at shutdown", note)
		}
	})
}
