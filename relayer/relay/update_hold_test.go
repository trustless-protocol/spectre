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

// errUpdateRefusal is what the EVM handler returns for a client update the
// simulation shows reverting: a proof the on-chain verifier rejects.
var errUpdateRefusal = fmt.Errorf("updateApplicationState would revert with ProofVerificationFailed() at block 100; "+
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
// alone or folded into a packet transaction, refused ones included.
func updateSends(t *testing.T, d chain.Destination) int {
	t.Helper()
	switch d := d.(type) {
	case *foldingMockDest:
		return d.updateCalls + d.foldCalls
	case *mockDest:
		return d.updateCalls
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
		{"refused update on a destination that does not fold", &mockDest{updateErr: errUpdateRefusal}, &mockSource{latest: 100}, nil},
		{
			"refused folded transaction, then its update refused alone",
			&foldingMockDest{enabled: true, foldErr: chain.Permanent(errUpdateRefusal), mockDest: mockDest{updateErr: errUpdateRefusal}},
			&mockSource{latest: 100}, nil,
		},
		{
			"refused update sent with no provable packet",
			&foldingMockDest{enabled: true, mockDest: mockDest{updateErr: errUpdateRefusal}},
			&mockSource{latest: 100, failMembershipOn: unprovable}, nil,
		},
		{
			"spending cap refused the folded transaction, then its update refused apart",
			&foldingMockDest{enabled: true, foldErr: errCapRefusal, mockDest: mockDest{updateErr: errUpdateRefusal}},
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
// an abandoned nonce may still execute, a frozen client has its own hold, and an
// update another one overtook is rebuilt on the next pass.
func TestClientUpdateHoldOnlyOnARefusal(t *testing.T) {
	cases := []struct {
		name string
		err  error
		// quiet: the failure is routine, so it must not raise an ATTENTION line.
		quiet bool
	}{
		{"RPC failure", errors.New("connection refused"), false},
		{"abandoned nonce", fmt.Errorf("evm: submit client update (height 100): wait timed out: %w",
			errors.Join(services.ErrUnresolvedEVMNonce, services.ErrPermanentRelayFailure)), false},
		{"frozen client", errFrozenRevert, false},
		{
			"client moved past the update",
			fmt.Errorf("evm: submit client update (height 100): updateApplicationState would revert with "+
				"NonMonotonicHeightUpdate at block 9: the client moved past this update after it was built; "+
				"not broadcast: %w", services.ErrClientAdvanced),
			true,
		},
		// #613 9.3: the Ethereum client on Cosmos refuses the slower relayer's
		// beacon update. Its DeliverTx cause carries ErrPermanentRelayFailure,
		// which must not reach the hold through the error the destination returns.
		{
			"Ethereum client on Cosmos moved past the update",
			fmt.Errorf("cosmos dest: beacon update (exec block 456) was built on slot 16, but the client is "+
				"already at slot 24 (%v): %w", &services.CosmosTxFailure{
				Stage: "DeliverTx", Code: 14, Codespace: "08-wasm",
				Log: "trusted slot 16 is not the latest slot 24: wasm contract call failed",
				Err: services.ErrPermanentRelayFailure,
			}, services.ErrClientAdvanced),
			true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dst := &foldingMockDest{enabled: true, foldErr: chain.Permanent(errors.New("reverted")), mockDest: mockDest{updateErr: tc.err}}
			m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, dst, &mockBuilder{})

			var rq []int
			out := captureLog(func() { rq = m.handleBatch(context.Background(), threePackets()) })
			if len(rq) != 3 || strings.Contains(out, "DROP") {
				t.Fatalf("want all 3 kept, got %v\n%s", rq, out)
			}
			if !m.updateProbeAt.IsZero() || m.updateBackoff != 0 {
				t.Fatalf("%s must not arm the client-update hold: probeAt=%v backoff=%s", tc.name, m.updateProbeAt, m.updateBackoff)
			}
			if tc.quiet && strings.Contains(out, "[ATTENTION]") {
				t.Fatalf("%s is a race the next pass rebuilds past, not something to page on:\n%s", tc.name, out)
			}
		})
	}
}

// Every place a pass gets the destination client to the height it needs lifts
// the hold, so the next refusal starts the ladder again at 1m.
func TestClientUpdateHoldIsLiftedWhereverTheClientCatchesUp(t *testing.T) {
	unprovable := map[string]bool{"a": true, "b": true, "c": true}
	cases := []struct {
		name    string
		dst     chain.Destination
		src     *mockSource
		builder *mockBuilder
	}{
		{"folded transaction lands", &foldingMockDest{enabled: true}, &mockSource{latest: 100}, &mockBuilder{}},
		{"client already covers the height", &foldingMockDest{enabled: true}, &mockSource{latest: 100}, &mockBuilder{noPayload: true}},
		{"update lands on a destination that does not fold", &mockDest{}, &mockSource{latest: 100}, &mockBuilder{}},
		{
			"update lands alone after the folded transaction failed",
			&foldingMockDest{enabled: true, foldErr: chain.Permanent(errors.New("a packet reverted"))},
			&mockSource{latest: 100}, &mockBuilder{},
		},
		{
			"update lands apart after the spending cap refused the folded transaction",
			&foldingMockDest{enabled: true, foldErr: errCapRefusal},
			&mockSource{latest: 100}, &mockBuilder{},
		},
		{
			"update lands with no provable packet",
			&foldingMockDest{enabled: true},
			&mockSource{latest: 100, failMembershipOn: unprovable}, &mockBuilder{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := NewModule("cosmos->eth", "client-0", tc.src, tc.dst, tc.builder)
			m.updateBackoff = 2 * time.Minute              // refused twice before
			m.updateProbeAt = time.Now().Add(-time.Second) // and the hold has expired

			out := captureLog(func() { m.handleBatch(context.Background(), threePackets()) })
			if m.updateBackoff != 0 || !m.updateProbeAt.IsZero() || !strings.Contains(out, "client-update hold lifted") {
				t.Fatalf("the client caught up, so the hold must be lifted: hold=%s probeAt=%v\n%s",
					m.updateBackoff, m.updateProbeAt, out)
			}
		})
	}
}

// The hold is tried again once it expires: a repeat refusal widens it on the
// 1m -> 15m ladder, and an update that lands lifts it.
func TestClientUpdateHoldIsProbedAndLifted(t *testing.T) {
	dst := &foldingMockDest{enabled: true, foldErr: chain.Permanent(errUpdateRefusal), mockDest: mockDest{updateErr: errUpdateRefusal}}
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

// A client-update hold refuses every batch the same way, so the packet flush
// stops at the first one, as it does for the other holds (#606 P1-5).
func TestClientUpdateHoldEndsTheFlushPass(t *testing.T) {
	t.Run("already held", func(t *testing.T) {
		src := &listerSource{mockSource: mockSource{latest: 100, relayable: 100}, candidate: backlog(1, 15, 40)}
		dst := &batchRecordingDest{}
		m := NewModule("cosmos->eth", "client-0", src, dst, &mockBuilder{}, WithPacketFlush(0, 5))
		m.updateBackoff = time.Minute
		m.updateProbeAt = time.Now().Add(time.Hour)

		out := captureLog(func() { m.flushOnce(context.Background(), src) })
		if len(dst.sizes) != 0 || !strings.Contains(out, "batch 1 of 3 stalled") {
			t.Fatalf("a held direction must end the pass at the first batch: submissions %v\n%s", dst.sizes, out)
		}
	})

	t.Run("refused during the pass", func(t *testing.T) {
		src := &listerSource{mockSource: mockSource{latest: 100, relayable: 100}, candidate: backlog(1, 15, 40)}
		dst := &batchRecordingDest{mockDest: mockDest{updateErr: errUpdateRefusal}}
		m := NewModule("cosmos->eth", "client-0", src, dst, &mockBuilder{}, WithPacketFlush(0, 5))

		out := captureLog(func() { m.flushOnce(context.Background(), src) })
		if dst.updateCalls != 1 || len(dst.sizes) != 0 || !strings.Contains(out, "batch 1 of 3 stalled") {
			t.Fatalf("a refused update must end the pass at the first batch: %d update(s), submissions %v\n%s",
				dst.updateCalls, dst.sizes, out)
		}
	})
}
