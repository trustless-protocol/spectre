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

// updateRefusal is what the EVM handler returns for a client update the
// simulation shows reverting: a proof the on-chain verifier rejects.
var updateRefusal = fmt.Errorf("updateApplicationState would revert with ProofVerificationFailed() at block 100; "+
	"not broadcast, no gas spent: %w", services.ErrPermanentRelayFailure)

// unprovableBuilder is a builder whose prover reports it cannot make the proof.
type unprovableBuilder struct {
	mockBuilder
	err error
}

func (b *unprovableBuilder) Build(_ context.Context, _ []byte) (chain.ClientUpdate, error) {
	b.built++
	return chain.ClientUpdate{}, b.err
}

// updateSends counts the client updates a test destination was asked for,
// alone or folded into a packet transaction.
func updateSends(t *testing.T, d chain.Destination) int {
	t.Helper()
	switch d := d.(type) {
	case *foldingMockDest:
		return len(d.updates) + d.foldCalls
	case *mockDest:
		return len(d.updates)
	}
	t.Fatalf("unknown destination %T", d)
	return 0
}

// #606 P1-2: a refused client update was sent again on every pass. Each pass
// built a new update -- a Groth16 proof on a Cosmos->EVM path -- and, after a
// folded transaction failed, sent it alone to see which half the chain refused,
// with no backoff on any of it. Every place an update is refused now holds the
// direction.
func TestRefusedClientUpdateHoldsTheDirection(t *testing.T) {
	unprovable := map[string]bool{"a": true, "b": true, "c": true}
	cases := []struct {
		name    string
		dst     chain.Destination
		src     *mockSource
		builder chain.Builder
	}{
		{"refused update on a destination that does not fold", &mockDest{updateErr: updateRefusal}, &mockSource{latest: 100}, nil},
		{
			"refused folded transaction, then its update refused alone",
			&foldingMockDest{enabled: true, foldErr: chain.Permanent(updateRefusal), mockDest: mockDest{updateErr: updateRefusal}},
			&mockSource{latest: 100}, nil,
		},
		{
			"refused update sent with no provable packet",
			&foldingMockDest{enabled: true, mockDest: mockDest{updateErr: updateRefusal}},
			&mockSource{latest: 100, failMembershipOn: unprovable}, nil,
		},
		{
			"spending cap refused the folded transaction, then its update refused apart",
			&foldingMockDest{enabled: true, foldErr: capRefusal, mockDest: mockDest{updateErr: updateRefusal}},
			&mockSource{latest: 100}, nil,
		},
		{
			"prover cannot make the proof",
			&foldingMockDest{enabled: true},
			&mockSource{latest: 100},
			&unprovableBuilder{err: fmt.Errorf("build client update: proof 7 failed (permanent): bad witness: %w",
				services.ErrPermanentRelayFailure)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := tc.builder
			if b == nil {
				b = &mockBuilder{}
			}
			m := NewModule("cosmos->eth", "client-0", tc.src, tc.dst, b)

			var rq []int
			out := captureLog(func() { rq = m.handleBatch(context.Background(), threePackets()) })
			if len(rq) != 3 || strings.Contains(out, "DROP") {
				t.Fatalf("a refused update must keep every packet: rq=%v\n%s", rq, out)
			}
			if m.updateProbeAt.IsZero() || m.updateBackoff != time.Minute {
				t.Fatalf("a refused update must hold the direction for 1m: probeAt=%v backoff=%s\n%s",
					m.updateProbeAt, m.updateBackoff, out)
			}
			if !strings.Contains(out, "[ATTENTION]") {
				t.Fatalf("the first refusal must be an ATTENTION line:\n%s", out)
			}
			if !m.sourceProbeAt.IsZero() || !m.spendProbeAt.IsZero() || m.clientHold.Load() != nil {
				t.Fatal("a refused update must not be blamed on the source, the spending cap or the client")
			}

			// Held: the next batch builds nothing, proves nothing, sends nothing.
			built, proofs, sends, updates := builds(t, b), tc.src.membershipCalls, packetSends(t, tc.dst), updateSends(t, tc.dst)
			rq = m.handleBatch(context.Background(), threePackets())
			if len(rq) != 3 || builds(t, b) != built || tc.src.membershipCalls != proofs ||
				packetSends(t, tc.dst) != sends || updateSends(t, tc.dst) != updates {
				t.Fatalf("held batch must cost nothing: rq=%v builds %d->%d proofs %d->%d sends %d->%d updates %d->%d",
					rq, built, builds(t, b), proofs, tc.src.membershipCalls, sends, packetSends(t, tc.dst),
					updates, updateSends(t, tc.dst))
			}
		})
	}
}

func builds(t *testing.T, b chain.Builder) int {
	t.Helper()
	switch b := b.(type) {
	case *mockBuilder:
		return b.built
	case *unprovableBuilder:
		return b.built
	}
	t.Fatalf("unknown builder %T", b)
	return 0
}

// Only a deterministic refusal holds. A transient failure is retried as before,
// an abandoned nonce may still execute, and a frozen client has its own hold.
func TestClientUpdateHoldOnlyOnARefusal(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"RPC failure", errors.New("connection refused")},
		{"abandoned nonce", fmt.Errorf("evm: submit client update (height 100): wait timed out: %w",
			errors.Join(services.ErrUnresolvedEVMNonce, services.ErrPermanentRelayFailure))},
		{"frozen client", frozenRevert},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dst := &foldingMockDest{enabled: true, foldErr: chain.Permanent(errors.New("reverted")), mockDest: mockDest{updateErr: tc.err}}
			m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, dst, &mockBuilder{})

			if rq := m.handleBatch(context.Background(), threePackets()); len(rq) != 3 {
				t.Fatalf("want all 3 kept, got %v", rq)
			}
			if !m.updateProbeAt.IsZero() || m.updateBackoff != 0 {
				t.Fatalf("%s must not arm the client-update hold: probeAt=%v backoff=%s", tc.name, m.updateProbeAt, m.updateBackoff)
			}
		})
	}
}

// The hold is tried again once it expires: a repeat refusal widens it on the
// 1m -> 15m ladder, and an update that lands lifts it.
func TestClientUpdateHoldIsProbedAndLifted(t *testing.T) {
	dst := &foldingMockDest{enabled: true, foldErr: chain.Permanent(updateRefusal), mockDest: mockDest{updateErr: updateRefusal}}
	m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, dst, &mockBuilder{})

	m.handleBatch(context.Background(), threePackets())
	if m.updateBackoff != time.Minute {
		t.Fatalf("first hold = %s, want 1m", m.updateBackoff)
	}

	m.updateProbeAt = time.Now().Add(-time.Second) // the hold expired
	out := captureLog(func() { m.handleBatch(context.Background(), threePackets()) })
	if dst.foldCalls != 2 || m.updateBackoff != 2*time.Minute || !strings.Contains(out, "failed again") {
		t.Fatalf("an expired hold must be tried once and widened on a repeat refusal: folds=%d hold=%s\n%s",
			dst.foldCalls, m.updateBackoff, out)
	}

	m.updateProbeAt = time.Now().Add(-time.Second)
	dst.foldErr, dst.updateErr = nil, nil // the prover's keys were fixed
	var rq []int
	out = captureLog(func() { rq = m.handleBatch(context.Background(), threePackets()) })
	if len(rq) != 0 || dst.foldCalls != 3 {
		t.Fatalf("want the 3 packets relayed with the update once it is accepted: rq=%v folds=%d", rq, dst.foldCalls)
	}
	if m.updateBackoff != 0 || !m.updateProbeAt.IsZero() || !strings.Contains(out, "client-update hold lifted") {
		t.Fatalf("an accepted update must lift the hold: hold=%s probeAt=%v\n%s", m.updateBackoff, m.updateProbeAt, out)
	}
}
