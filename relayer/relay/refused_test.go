package relay

import (
	"context"
	"errors"
	"strings"
	"testing"

	"relayer/chain"
)

// junkFilter stands in for allowed_ports: a packet whose bytes start with
// "junk" came from (or is aimed at) an app the relayer does not serve.
func junkFilter(raw []byte) error {
	if strings.HasPrefix(string(raw), "junk") {
		return errors.New(`source port "0xjunk" is not in allowed_ports`)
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
		var tracked []string
		m := NewModule("eth->cosmos", "client-0", src, dst, &mockBuilder{},
			WithPacketFilter(junkFilter),
			WithPacketTracker(func(raw []byte, _ uint64) bool {
				tracked = append(tracked, string(raw))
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
		if strings.Join(tracked, ",") != "transfer-send" {
			t.Fatalf("tracked %v, want only transfer-send: a tracked junk send gets a paid timeout later", tracked)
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
