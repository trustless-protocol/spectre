package relay

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"relayer/chain"
)

// junkFilter stands in for allowed_ports: a packet whose bytes start with
// "junk" came from an app the relayer does not serve, and one starting with
// "aimed" is aimed at such an app -- refused for delivery only, since an
// acknowledgement or timeout runs the source app alone.
func junkFilter(t chain.EventType, raw []byte) error {
	switch {
	case strings.HasPrefix(string(raw), "junk"):
		return errors.New(`source port "0xjunk" is not in allowed_ports`)
	case strings.HasPrefix(string(raw), "aimed") && t == chain.SendPacket:
		return errors.New(`destination port "0xjunk" is not in allowed_ports`)
	}
	return nil
}

// askedDest records which packets the module asked the destination about, so a
// test can tell a refused packet cost no receipt query.
type askedDest struct {
	mockDest
	asked []string
}

func (d *askedDest) HasPacketReceipt(ctx context.Context, raw []byte) (bool, error) {
	d.asked = append(d.asked, string(raw))
	return d.mockDest.HasPacketReceipt(ctx, raw)
}

func (d *askedDest) askedAbout(prefix string) bool {
	for _, raw := range d.asked {
		if strings.HasPrefix(raw, prefix) {
			return true
		}
	}
	return false
}

// #611: a permissionless app's packets must cost the relayer nothing. A junk
// send that were tracked would expire and be timed out at the relayer's
// expense, into the junk app's own callback; one that were relayed, or whose
// acknowledgement were delivered, would pay for that callback directly.
func TestPacketFilter_Batch(t *testing.T) {
	t.Run("refuses junk packets and relays the rest", func(t *testing.T) {
		batch := []chain.Event{
			{Type: chain.SendPacket, Sequence: 1, Height: 10, Raw: []byte("junk-send")},
			{Type: chain.SendPacket, Sequence: 2, Height: 10, Raw: []byte("transfer-send")},
			{Type: chain.AckPacket, Sequence: 3, Height: 10, Raw: []byte("junk-ack")},
		}
		src := &mockSource{latest: 100, relayable: 100}
		dst := &askedDest{}
		// offered is what reached the track hook. The hook, not the module,
		// decides by source port whether to record (services.trackSend), so a
		// refused send is offered too.
		var offered []string
		m := NewModule("eth->cosmos", "client-0", src, dst, &mockBuilder{},
			WithPacketFilter(junkFilter),
			WithPacketTracker(func(raw []byte, _ uint64) bool {
				offered = append(offered, string(raw))
				return true
			}, nil))

		var requeue []int
		out := captureLog(func() { requeue = m.handleBatch(context.Background(), batch) })

		if len(requeue) != 0 {
			t.Fatalf("requeue = %v, want none: a refused packet is consumed, not retried", requeue)
		}
		if len(dst.relayed) != 1 || string(dst.relayed[0].Packet) != "transfer-send" {
			t.Fatalf("relayed %v, want only transfer-send", dst.relayed)
		}
		if strings.Join(offered, ",") != "junk-send,transfer-send" {
			t.Fatalf("offered %v to the track hook, want both sends and no acknowledgement", offered)
		}
		if src.membershipCalls != 1 {
			t.Fatalf("membership proofs = %d, want 1: a refused packet must not be proven", src.membershipCalls)
		}
		if dst.askedAbout("junk") {
			t.Fatalf("receipt queries %v include a refused packet", dst.asked)
		}
		if !strings.Contains(out, "ignoring 2 packet(s) outside allowed_ports") {
			t.Fatalf("refused packets must be reported in one line:\n%s", out)
		}
		if strings.Count(out, "outside allowed_ports") != 1 {
			t.Fatalf("want one line for the batch, not one per packet:\n%s", out)
		}
	})

	t.Run("a batch of only junk costs no RPC at all", func(t *testing.T) {
		batch := []chain.Event{
			{Type: chain.SendPacket, Sequence: 1, Height: 10, Raw: []byte("junk-1")},
			{Type: chain.AckPacket, Sequence: 2, Height: 10, Raw: []byte("junk-2")},
		}
		src := &mockSource{latest: 100, relayable: 100}
		dst := &askedDest{}
		m := NewModule("cosmos->eth", "client-0", src, dst, &mockBuilder{}, WithPacketFilter(junkFilter))

		var requeue []int
		captureLog(func() { requeue = m.handleBatch(context.Background(), batch) })

		if len(requeue) != 0 {
			t.Fatalf("requeue = %v, want none", requeue)
		}
		if src.relayableCalls != 0 || len(dst.asked) != 0 || len(dst.updates) != 0 || dst.relayCalls != 0 {
			t.Fatalf("relayable=%d receipts=%d updates=%d relay calls=%d, want all zero",
				src.relayableCalls, len(dst.asked), len(dst.updates), dst.relayCalls)
		}
	})

	// A send refused only for its destination port comes from an app the relayer
	// serves: it is not delivered, but it is tracked so its timeout refunds the
	// user. An acknowledgement of such a packet runs the source app alone, so it
	// is relayed.
	t.Run("a send aimed at a refused port is tracked, and its acknowledgement relays", func(t *testing.T) {
		batch := []chain.Event{
			{Type: chain.SendPacket, Sequence: 1, Height: 10, Raw: []byte("aimed-send")},
			{Type: chain.AckPacket, Sequence: 2, Height: 10, Raw: []byte("aimed-ack")},
		}
		dst := &askedDest{}
		var offered []string
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100, relayable: 100}, dst, &mockBuilder{},
			WithPacketFilter(junkFilter),
			WithPacketTracker(func(raw []byte, _ uint64) bool {
				offered = append(offered, string(raw))
				return true
			}, nil))

		captureLog(func() { m.handleBatch(context.Background(), batch) })

		if strings.Join(offered, ",") != "aimed-send" {
			t.Fatalf("offered %v to the track hook, want aimed-send", offered)
		}
		if len(dst.relayed) != 1 || string(dst.relayed[0].Packet) != "aimed-ack" {
			t.Fatalf("relayed %v, want only the acknowledgement", dst.relayed)
		}
	})

	// The tracker's durable write is what lets a refund survive a restart; a
	// refused send whose write failed is retried like any other.
	t.Run("a refused send whose tracking fails is re-queued", func(t *testing.T) {
		batch := []chain.Event{{Type: chain.SendPacket, Sequence: 1, Height: 10, Raw: []byte("aimed-send")}}
		src := &mockSource{latest: 100, relayable: 100}
		dst := &askedDest{}
		m := NewModule("cosmos->eth", "client-0", src, dst, &mockBuilder{},
			WithPacketFilter(junkFilter),
			WithPacketTracker(func([]byte, uint64) bool { return false }, nil))

		var requeue []int
		captureLog(func() { requeue = m.handleBatch(context.Background(), batch) })

		if len(requeue) != 1 || requeue[0] != 0 {
			t.Fatalf("requeue = %v, want [0]", requeue)
		}
		if src.relayableCalls != 0 || dst.relayCalls != 0 {
			t.Fatalf("relayable=%d relay calls=%d, want none for a refused send", src.relayableCalls, dst.relayCalls)
		}
	})

	// A packet the filter cannot read is refused, and the track hook -- which
	// cannot read it either -- is not asked: its failure would look like a failed
	// durable write and re-queue the packet on every batch, forever.
	t.Run("an undecodable send is dropped, not re-queued", func(t *testing.T) {
		batch := []chain.Event{{Type: chain.SendPacket, Sequence: 1, Height: 10, Raw: []byte{0xff}}}
		undecodable := func(chain.EventType, []byte) error { return fmt.Errorf("%w: bad wire type", ErrUndecodable) }
		offered := 0
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100, relayable: 100}, &mockDest{}, &mockBuilder{},
			WithPacketFilter(undecodable),
			WithPacketTracker(func([]byte, uint64) bool { offered++; return false }, nil))

		var requeue []int
		captureLog(func() { requeue = m.handleBatch(context.Background(), batch) })

		if len(requeue) != 0 || offered != 0 {
			t.Fatalf("requeue = %v, track hook asked %d time(s); want neither", requeue, offered)
		}
	})

	t.Run("without a filter every packet relays", func(t *testing.T) {
		batch := []chain.Event{{Type: chain.SendPacket, Sequence: 1, Height: 10, Raw: []byte("junk-send")}}
		dst := &mockDest{}
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100, relayable: 100}, dst, &mockBuilder{})

		captureLog(func() { m.handleBatch(context.Background(), batch) })

		if len(dst.relayed) != 1 {
			t.Fatalf("relayed %d, want 1: no filter installed means nothing is refused", len(dst.relayed))
		}
	})
}

// The flush backstop lists every outstanding commitment, and a junk send is
// never relayed, so its commitment stays outstanding and every pass lists it
// again. The filter has to run before the per-packet receipt queries.
func TestPacketFilter_Flush(t *testing.T) {
	junk := chain.Event{Type: chain.SendPacket, Sequence: 1, Height: 40, Raw: []byte("junk-send")}
	transfer := chain.Event{Type: chain.SendPacket, Sequence: 2, Height: 40, Raw: []byte("transfer-send")}

	t.Run("refuses junk before the receipt queries", func(t *testing.T) {
		src := &listerSource{mockSource: mockSource{latest: 100, relayable: 100}, candidate: []chain.Event{junk, transfer}}
		dst := &askedDest{}
		m := NewModule("eth->cosmos", "client-0", src, dst, &mockBuilder{}, WithPacketFilter(junkFilter))

		out := captureLog(func() { m.flushOnce(context.Background(), src) })

		if len(dst.relayed) != 1 || string(dst.relayed[0].Packet) != "transfer-send" {
			t.Fatalf("relayed %v, want only transfer-send", dst.relayed)
		}
		if dst.askedAbout("junk") {
			t.Fatalf("receipt queries %v include a refused packet", dst.asked)
		}
		if !strings.Contains(out, "packet flush: ignoring 1 packet(s) outside allowed_ports") {
			t.Fatalf("the pass must report what it refused:\n%s", out)
		}
	})

	// The flush is how a send the live scan missed gets tracked at all; one
	// refused only for its destination port still needs its timeout refund.
	t.Run("a send aimed at a refused port is tracked but not relayed", func(t *testing.T) {
		aimed := chain.Event{Type: chain.SendPacket, Sequence: 3, Height: 40, Raw: []byte("aimed-send")}
		src := &listerSource{mockSource: mockSource{latest: 100, relayable: 100}, candidate: []chain.Event{aimed}}
		dst := &askedDest{}
		var offered []string
		m := NewModule("cosmos->eth", "client-0", src, dst, &mockBuilder{},
			WithPacketFilter(junkFilter),
			WithPacketTracker(func(raw []byte, _ uint64) bool {
				offered = append(offered, string(raw))
				return true
			}, nil))

		captureLog(func() { m.flushOnce(context.Background(), src) })

		if strings.Join(offered, ",") != "aimed-send" {
			t.Fatalf("offered %v to the track hook, want aimed-send", offered)
		}
		if dst.relayCalls != 0 || len(dst.asked) != 0 {
			t.Fatalf("relay calls=%d receipts=%d, want none", dst.relayCalls, len(dst.asked))
		}
	})

	t.Run("a pass of only junk says so and relays nothing", func(t *testing.T) {
		src := &listerSource{mockSource: mockSource{latest: 100, relayable: 100}, candidate: []chain.Event{junk}}
		dst := &askedDest{}
		m := NewModule("eth->cosmos", "client-0", src, dst, &mockBuilder{}, WithPacketFilter(junkFilter))

		captureLog(func() { m.flushOnce(context.Background(), src) })

		if dst.relayCalls != 0 || len(dst.asked) != 0 {
			t.Fatalf("relay calls=%d receipts=%d, want none", dst.relayCalls, len(dst.asked))
		}
		note, ok := beatNote(m, workerPacketFlush)
		if !ok || !strings.Contains(note, "all outside allowed_ports") {
			t.Fatalf("flush note = %q, want it to say every outstanding packet was refused", note)
		}
	})
}

// flushOnce filters its candidates before the receipt queries; the batch it
// then relays must not decode and check them a second time.
func TestPacketFilter_FlushChecksEachCandidateOnce(t *testing.T) {
	transfer := chain.Event{Type: chain.SendPacket, Sequence: 2, Height: 40, Raw: []byte("transfer-send")}
	src := &listerSource{mockSource: mockSource{latest: 100, relayable: 100}, candidate: []chain.Event{transfer}}
	dst := &mockDest{}
	calls := 0
	m := NewModule("eth->cosmos", "client-0", src, dst, &mockBuilder{},
		WithPacketFilter(func(t chain.EventType, raw []byte) error { calls++; return junkFilter(t, raw) }))

	captureLog(func() { m.flushOnce(context.Background(), src) })

	if len(dst.relayed) != 1 {
		t.Fatalf("relayed %d, want the transfer send", len(dst.relayed))
	}
	if calls != 1 {
		t.Fatalf("filter ran %d times for one candidate, want once", calls)
	}
}

func TestJoinCapped(t *testing.T) {
	name := func(i int) string { return fmt.Sprintf("p%d", i) }
	for _, tc := range []struct {
		n    int
		want string
	}{
		{0, ""},
		{2, "p0, p1"},
		{waitListLimit, "p0, p1, p2, p3, p4"},
		{waitListLimit + 2, "p0, p1, p2, p3, p4, +2 more"},
	} {
		if got := joinCapped(tc.n, name); got != tc.want {
			t.Errorf("joinCapped(%d) = %q, want %q", tc.n, got, tc.want)
		}
	}
}
