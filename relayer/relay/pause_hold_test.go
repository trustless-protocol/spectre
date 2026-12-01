package relay

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"relayer/chain"
	"relayer/services"
)

// errPausedRevert is what the EVM transaction handler returns when a receive hits
// a paused ICS26Router, in the pre-flight or in a mined receipt.
var errPausedRevert = fmt.Errorf("multicall labels=recvPacket: tx 0xabc reverted with EnforcedPause (status=0, gasUsed=1): %w",
	services.ErrRouterPaused)

// pausableRouterDest models an ICS26Router that can be paused: while paused it
// refuses any transaction with a receive in it, as recvPacket is whenNotPaused,
// and takes acknowledgements and timeouts.
type pausableRouterDest struct {
	mockDest
	paused bool
	// readAnswers, when non-empty, is consumed one per RecvPaused call before
	// paused is read: how a test puts a pause between the read and the send.
	readAnswers []bool
	readErr     error
	reads       int
	// onRelay, when set, replaces the router model for one call: the call's
	// 1-based number and its packets in, its result out.
	onRelay func(call int, packets []chain.RelayPacket) (int, error)
}

func (d *pausableRouterDest) RecvPaused(context.Context) (bool, error) {
	d.reads++
	if d.readErr != nil {
		return false, d.readErr
	}
	if len(d.readAnswers) > 0 {
		answer := d.readAnswers[0]
		d.readAnswers = d.readAnswers[1:]
		return answer, nil
	}
	return d.paused, nil
}

func (d *pausableRouterDest) RelayPackets(ctx context.Context, packets []chain.RelayPacket) (int, error) {
	if d.onRelay != nil {
		d.relayCalls++
		committed, err := d.onRelay(d.relayCalls, packets)
		if err == nil {
			d.relayed = append(d.relayed, packets...)
		}
		return committed, err
	}
	if d.paused && carriesReceive(packets) {
		d.relayCalls++
		return 0, errPausedRevert
	}
	return d.mockDest.RelayPackets(ctx, packets)
}

func twoSends() []chain.Event {
	return []chain.Event{
		{Type: chain.SendPacket, Sequence: 1, Height: 3, Raw: []byte("a")},
		{Type: chain.SendPacket, Sequence: 3, Height: 5, Raw: []byte("c")},
	}
}

func TestPauseHold(t *testing.T) {
	// #613 9.1: a receive the paused router refused was a permanent failure, so it
	// was dropped and refunded once its timeout passed, though the pause had
	// ended long before. Receives must wait; the rest of the batch must not.
	t.Run("receives wait while the router is paused and the acknowledgement goes through", func(t *testing.T) {
		dst := &pausableRouterDest{paused: true}
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, dst, &mockBuilder{})

		var rq []int
		out := captureLog(func() { rq = m.handleBatch(context.Background(), threePackets()) })

		if fmt.Sprint(rq) != "[0 2]" {
			t.Fatalf("re-queued %v, want both receives [0 2] and not the acknowledgement", rq)
		}
		if got := relayedSequences(dst.relayed); fmt.Sprint(got) != "[2]" || dst.relayCalls != 1 {
			t.Fatalf("relayed %v in %d call(s), want the acknowledgement [2] alone in 1", got, dst.relayCalls)
		}
		if strings.Contains(out, "DROP") {
			t.Fatalf("nothing may be dropped on a paused router:\n%s", out)
		}
		if !strings.Contains(out, "[ATTENTION] the destination's ICS26Router is paused") {
			t.Fatalf("the pause must be named once:\n%s", out)
		}
		if got := m.Status(context.Background()).ReceivesHeld; !strings.Contains(got, "receives held") {
			t.Fatalf("status must report the receive hold, got %q", got)
		}
		if dst.reads != 1 {
			t.Fatalf("read the pause %d times, want once for the batch", dst.reads)
		}
	})

	// The 588,500-gas update of the #613 run: a batch that is nothing but
	// receives must cost no update, no proof and no transaction while paused.
	t.Run("a batch of receives spends nothing while paused", func(t *testing.T) {
		dst := &pausableRouterDest{paused: true}
		builder := &mockBuilder{}
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, dst, builder)

		var rq []int
		out := captureLog(func() { rq = m.handleBatch(context.Background(), twoSends()) })

		if fmt.Sprint(rq) != "[0 1]" {
			t.Fatalf("re-queued %v, want both receives", rq)
		}
		if dst.relayCalls != 0 || dst.updateCalls != 0 || builder.built != 0 {
			t.Fatalf("spent work on held receives: relayCalls=%d updateCalls=%d built=%d",
				dst.relayCalls, dst.updateCalls, builder.built)
		}
		// Held receives are not "waiting for the source": that line names a
		// different cause and would send the operator after it.
		if strings.Contains(out, "waiting:") {
			t.Fatalf("held receives were reported as waiting:\n%s", out)
		}
	})

	t.Run("receives resume once the router is unpaused", func(t *testing.T) {
		dst := &pausableRouterDest{paused: true}
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, dst, &mockBuilder{})
		captureLog(func() { m.handleBatch(context.Background(), twoSends()) })

		dst.paused = false
		var rq []int
		out := captureLog(func() { rq = m.handleBatch(context.Background(), twoSends()) })

		if len(rq) != 0 || fmt.Sprint(relayedSequences(dst.relayed)) != "[1 3]" {
			t.Fatalf("after the unpause: re-queued %v, relayed %v; want nothing re-queued and both receives relayed",
				rq, relayedSequences(dst.relayed))
		}
		if !strings.Contains(out, "no longer paused; receives resume") {
			t.Fatalf("the unpause must be named:\n%s", out)
		}
		if got := m.Status(context.Background()).ReceivesHeld; got != "" {
			t.Fatalf("status still reports a hold after the unpause: %q", got)
		}
	})

	// The pause lands between the read and the send. The refusal must hold the
	// receives, drop nothing, and the next pass must relay the acknowledgement.
	t.Run("a pause that lands after the read holds the receives and drops nothing", func(t *testing.T) {
		dst := &pausableRouterDest{paused: true, readAnswers: []bool{false}}
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, dst, &mockBuilder{})

		var rq []int
		out := captureLog(func() { rq = m.handleBatch(context.Background(), threePackets()) })

		if fmt.Sprint(rq) != "[0 1 2]" {
			t.Fatalf("re-queued %v, want the whole batch kept", rq)
		}
		if dst.relayCalls != 1 {
			t.Fatalf("%d sends, want 1: a paused router must not be isolated packet by packet", dst.relayCalls)
		}
		if strings.Contains(out, "DROP") || !strings.Contains(out, "EnforcedPause") {
			t.Fatalf("want a hold naming EnforcedPause and no DROP:\n%s", out)
		}

		rq = m.handleBatch(context.Background(), threePackets())
		if fmt.Sprint(rq) != "[0 2]" || fmt.Sprint(relayedSequences(dst.relayed)) != "[2]" {
			t.Fatalf("next pass: re-queued %v, relayed %v; want the receives held and the acknowledgement relayed",
				rq, relayedSequences(dst.relayed))
		}
	})

	// EnforcedPause() is OpenZeppelin Pausable's error: a paused token reverts a
	// refund with it. With the router unpaused, the refusal is the packet's own.
	t.Run("EnforcedPause from something other than the router is the packet's own failure", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			event  chain.Event
			reason string
		}{
			{"acknowledgement", chain.Event{Type: chain.AckPacket, Sequence: 2, Height: 4, Raw: []byte("b")},
				"the transaction carried no receive"},
			{"receive on an unpaused router", chain.Event{Type: chain.SendPacket, Sequence: 1, Height: 3, Raw: []byte("a")},
				"the router reads not paused"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dst := &pausableRouterDest{mockDest: mockDest{relayErr: errPausedRevert}}
				m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, dst, &mockBuilder{})

				var rq []int
				out := captureLog(func() { rq = m.handleBatch(context.Background(), []chain.Event{tc.event}) })

				if len(rq) != 0 || !strings.Contains(out, "DROP") || !strings.Contains(out, tc.reason) {
					t.Fatalf("re-queued %v; want the packet dropped as before, naming %q:\n%s", rq, tc.reason, out)
				}
				if m.recvPauseHold.Load() != nil {
					t.Fatal("an unpaused router must not be held")
				}
			})
		}
	})

	t.Run("a pause that cannot be read sends the receives, and a pause refusal keeps them", func(t *testing.T) {
		dst := &pausableRouterDest{paused: true, readErr: errors.New("eth_call: connection refused")}
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, dst, &mockBuilder{})

		var rq []int
		out := captureLog(func() { rq = m.handleBatch(context.Background(), twoSends()) })

		if dst.relayCalls != 1 {
			t.Fatalf("%d sends, want 1: an unknown pause state must not stop the receives", dst.relayCalls)
		}
		if fmt.Sprint(rq) != "[0 1]" || strings.Contains(out, "DROP") {
			t.Fatalf("re-queued %v; want both receives kept and nothing dropped:\n%s", rq, out)
		}
		if strings.Count(out, "could not read whether the destination router is paused") != 1 {
			t.Fatalf("a run of failed reads must log once:\n%s", out)
		}
		if m.recvPauseHold.Load() != nil {
			t.Fatal("an unread pause must not arm the hold")
		}
	})

	t.Run("a held module keeps holding while the pause cannot be read", func(t *testing.T) {
		dst := &pausableRouterDest{paused: true}
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, dst, &mockBuilder{})
		captureLog(func() { m.handleBatch(context.Background(), twoSends()) })

		dst.readErr = errors.New("eth_call: timeout")
		var rq []int
		captureLog(func() { rq = m.handleBatch(context.Background(), twoSends()) })

		if fmt.Sprint(rq) != "[0 1]" || dst.relayCalls != 0 {
			t.Fatalf("re-queued %v with %d sends; an unknown answer must not lift the hold", rq, dst.relayCalls)
		}
	})

	// A revert whose EnforcedPause() was lost on the way (no revert data) is
	// still not charged against a receive while the router reads paused.
	t.Run("a revert without its reason on a paused router does not drop the receive", func(t *testing.T) {
		dst := &pausableRouterDest{
			readAnswers: []bool{false, true},
			onRelay: func(int, []chain.RelayPacket) (int, error) {
				return 0, chain.Permanent(errors.New("execution reverted"))
			},
		}
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, dst, &mockBuilder{})

		var rq []int
		out := captureLog(func() {
			rq = m.handleBatch(context.Background(), []chain.Event{{Type: chain.SendPacket, Sequence: 1, Height: 3, Raw: []byte("a")}})
		})
		if fmt.Sprint(rq) != "[0]" || strings.Contains(out, "DROP") {
			t.Fatalf("re-queued %v; want the receive kept, not dropped:\n%s", rq, out)
		}
		if m.recvPauseHold.Load() == nil {
			t.Fatal("the read that saw the pause must arm the hold")
		}
	})

	// The batch failed on a poison acknowledgement and is isolated; the router
	// pauses during the isolation. The receive that meets the pause and the ones
	// after it wait, unsent; the acknowledgement still gets its own verdict.
	t.Run("a pause during isolation holds the receives and still tries the rest", func(t *testing.T) {
		dst := &pausableRouterDest{readAnswers: []bool{false}}
		dst.onRelay = func(call int, packets []chain.RelayPacket) (int, error) {
			switch {
			case call == 1:
				return 0, chain.Permanent(errors.New("poison acknowledgement reverted the batch"))
			case carriesReceive(packets):
				dst.paused = true // the pause lands now
				return 0, errPausedRevert
			default:
				return 0, chain.Permanent(errors.New("poison acknowledgement"))
			}
		}
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, dst, &mockBuilder{})

		var rq []int
		out := captureLog(func() { rq = m.handleBatch(context.Background(), threePackets()) })

		if fmt.Sprint(rq) != "[0 2]" {
			t.Fatalf("re-queued %v, want both receives [0 2]", rq)
		}
		if dst.relayCalls != 3 {
			t.Fatalf("%d sends, want 3: the batch, the first receive, the acknowledgement; the second receive waits",
				dst.relayCalls)
		}
		if strings.Count(out, "DROP") != 1 || !strings.Contains(out, "seq=2") {
			t.Fatalf("want the poison acknowledgement alone dropped:\n%s", out)
		}
	})

	// The held receives can all time out and be refunded during the pause. The
	// router was asked only for a batch with an unsettled receive in it, so after
	// the unpause nothing asked again, and `relayer status` printed HELD for a
	// router that was no longer paused. Found in review.
	t.Run("the hold lifts after the unpause when every held receive has settled", func(t *testing.T) {
		settled := false
		dst := &pausableRouterDest{paused: true}
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, dst, &mockBuilder{},
			WithPendingSettlementGuard(func([]byte) bool { return settled }))
		captureLog(func() { m.handleBatch(context.Background(), twoSends()) })

		settled = true // both timed out and were refunded on the source chain
		dst.paused = false
		var rq []int
		out := captureLog(func() { rq = m.handleBatch(context.Background(), twoSends()) })

		if len(rq) != 0 || dst.relayCalls != 0 {
			t.Fatalf("re-queued %v with %d send(s); a settled receive is neither", rq, dst.relayCalls)
		}
		if !strings.Contains(out, "no longer paused; receives resume") {
			t.Fatalf("the unpause must be read with no receive left to send:\n%s", out)
		}
		if got := m.Status(context.Background()).ReceivesHeld; got != "" {
			t.Fatalf("status still reports a hold after the unpause: %q", got)
		}
	})

	// While the hold is armed, a batch with no receive asks too; without a hold
	// it does not, so acknowledgements and timeouts cost no read.
	t.Run("a batch without a receive reads the router only while the hold is armed", func(t *testing.T) {
		ack := []chain.Event{{Type: chain.AckPacket, Sequence: 2, Height: 4, Raw: []byte("b")}}
		dst := &pausableRouterDest{}
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, dst, &mockBuilder{})

		captureLog(func() { m.handleBatch(context.Background(), ack) })
		if dst.reads != 0 {
			t.Fatalf("an acknowledgement batch with no hold read the pause %d time(s), want 0", dst.reads)
		}

		dst.paused = true
		captureLog(func() { m.handleBatch(context.Background(), twoSends()) })
		captureLog(func() { m.handleBatch(context.Background(), ack) })
		if m.recvPauseHold.Load() == nil {
			t.Fatal("a read that still sees the pause lifted the hold")
		}

		dst.paused = false
		captureLog(func() { m.handleBatch(context.Background(), ack) })
		if m.recvPauseHold.Load() != nil {
			t.Fatal("an acknowledgement batch after the unpause left the hold armed")
		}
		if dst.reads != 3 {
			t.Fatalf("read the pause %d times, want 3: the receive batch and the two held acknowledgement batches",
				dst.reads)
		}
		if got := relayedSequences(dst.relayed); fmt.Sprint(got) != "[2 2 2]" {
			t.Fatalf("relayed %v, want the acknowledgement each time", got)
		}
	})

	// A path with nothing outstanding sends no batch at all. The flush pass asks
	// while the hold is armed, and only then.
	t.Run("the flush pass lifts the hold on a path with nothing outstanding", func(t *testing.T) {
		src := &listerSource{mockSource: mockSource{latest: 100}}
		dst := &pausableRouterDest{}
		m := NewModule("cosmos->eth", "client-0", src, dst, &mockBuilder{}, WithPacketFlush(0, 0))

		captureLog(func() { m.flushOnce(context.Background(), src) })
		if dst.reads != 0 {
			t.Fatalf("a flush with no hold read the pause %d time(s), want 0", dst.reads)
		}

		dst.paused = true
		captureLog(func() { m.handleBatch(context.Background(), twoSends()) })
		captureLog(func() { m.flushOnce(context.Background(), src) })
		if m.recvPauseHold.Load() == nil {
			t.Fatal("a flush that still reads the pause lifted the hold")
		}

		dst.paused = false
		out := captureLog(func() { m.flushOnce(context.Background(), src) })
		if !strings.Contains(out, "no longer paused; receives resume") {
			t.Fatalf("the flush must read the unpause:\n%s", out)
		}
		if got := m.Status(context.Background()).ReceivesHeld; got != "" {
			t.Fatalf("status still reports a hold after the unpause: %q", got)
		}
		if dst.reads != 3 || dst.relayCalls != 0 {
			t.Fatalf("reads=%d relayCalls=%d, want 3 reads (the batch, two flushes) and no send", dst.reads, dst.relayCalls)
		}
	})

	// A live batch holds batchMu across proving and sending, for minutes at a
	// time. With no hold armed, the flush pass must not wait for it just to find
	// nothing to re-check; it did, and so started its enumeration only after the
	// batch had finished. Found in review.
	t.Run("a flush with no hold does not wait for a live batch", func(t *testing.T) {
		src := &listerSource{mockSource: mockSource{latest: 100}}
		dst := &pausableRouterDest{}
		m := NewModule("cosmos->eth", "client-0", src, dst, &mockBuilder{}, WithPacketFlush(0, 0))

		m.batchMu.Lock() // a batch in flight
		done := make(chan struct{})
		go func() {
			defer close(done)
			captureLog(func() { m.flushOnce(context.Background(), src) })
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			m.batchMu.Unlock()
			<-done
			t.Fatal("the flush pass waited for the live batch's lock with no receive hold armed")
		}
		m.batchMu.Unlock()
		if src.callCount() != 1 || dst.reads != 0 {
			t.Fatalf("enumerations=%d reads=%d, want 1 enumeration and no read", src.callCount(), dst.reads)
		}
	})

	// A Cosmos destination has no router to pause: it is never asked, and a
	// batch goes out exactly as before.
	t.Run("a destination that cannot be paused is never asked", func(t *testing.T) {
		dst := &mockDest{}
		m := NewModule("eth->cosmos", "client-0", &mockSource{latest: 100}, dst, &mockBuilder{})

		if rq := m.handleBatch(context.Background(), threePackets()); len(rq) != 0 || len(dst.relayed) != 3 {
			t.Fatalf("re-queued %v, relayed %d; want all three relayed", rq, len(dst.relayed))
		}
	})
}
