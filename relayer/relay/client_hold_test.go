package relay

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"relayer/chain"
	"relayer/services"
)

// statusDest is a mockDest that can report its client's status, like the EVM,
// Cosmos and L2 destinations do.
type statusDest struct {
	mockDest
	active      bool
	status      string
	statusErr   error
	statusCalls int
}

func (d *statusDest) ClientActive(context.Context) (bool, string, error) {
	d.statusCalls++
	return d.active, d.status, d.statusErr
}

// errFrozenRevert is what the EVM transaction handler returns for a receipt whose
// replay reverted with FrozenClientState().
var errFrozenRevert = fmt.Errorf("tx 0xabc reverted with FrozenClientState (status=0, gasUsed=1): %w", services.ErrClientNotActive)

func threePackets() []chain.Event {
	return []chain.Event{
		{Type: chain.SendPacket, Sequence: 1, Height: 3, Raw: []byte("a")},
		{Type: chain.AckPacket, Sequence: 2, Height: 4, Raw: []byte("b")},
		{Type: chain.SendPacket, Sequence: 3, Height: 5, Raw: []byte("c")},
	}
}

func TestClientHold(t *testing.T) {
	// #402: a frozen client's revert used to be permanent, so the batch was
	// isolated and every packet dropped one transaction at a time. It must hold
	// the whole batch instead, without a single extra transaction.
	t.Run("frozen revert holds every packet instead of dropping", func(t *testing.T) {
		dst := &mockDest{relayErr: errFrozenRevert}
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, dst, &mockBuilder{})

		var rq []int
		out := captureLog(func() { rq = m.handleBatch(context.Background(), threePackets()) })

		if len(rq) != 3 {
			t.Fatalf("every packet must be re-queued, got %v", rq)
		}
		if dst.relayCalls != 1 {
			t.Fatalf("a frozen client must not be isolated packet by packet: %d RelayPackets calls", dst.relayCalls)
		}
		if strings.Contains(out, "DROP") {
			t.Fatalf("nothing may be dropped on a frozen client:\n%s", out)
		}
		if !strings.Contains(out, "[ATTENTION] destination client client-0 is not active") {
			t.Fatalf("the freeze must be named once, loudly:\n%s", out)
		}
		if got := m.Status(context.Background()).ClientHeld; !strings.Contains(got, "client-0") {
			t.Fatalf("status must report the hold, got %q", got)
		}

		// Held: the next batch spends nothing -- no update, no proof, no tx.
		built := m.builder.(*mockBuilder).built
		rq = m.handleBatch(context.Background(), threePackets())
		if len(rq) != 3 || dst.relayCalls != 1 || m.builder.(*mockBuilder).built != built {
			t.Fatalf("held batch must be re-queued untouched: rq=%v relayCalls=%d built=%d->%d",
				rq, dst.relayCalls, built, m.builder.(*mockBuilder).built)
		}
	})

	// A revert that reached the relayer without its selector is still not charged
	// against the packet when the destination says its client is frozen.
	t.Run("permanent revert on a frozen client is not dropped", func(t *testing.T) {
		dst := &statusDest{mockDest: mockDest{relayErr: chain.Permanent(errors.New("reverted"))}, status: "Frozen"}
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, dst, &mockBuilder{})

		var rq []int
		out := captureLog(func() {
			rq = m.handleBatch(context.Background(), []chain.Event{{Type: chain.AckPacket, Sequence: 7, Height: 5, Raw: []byte("p")}})
		})
		if len(rq) != 1 {
			t.Fatalf("the packet must be kept, got %v", rq)
		}
		if strings.Contains(out, "DROP") || !strings.Contains(out, "is Frozen") {
			t.Fatalf("want a hold naming Frozen and no DROP:\n%s", out)
		}
	})

	// The guard only changes the frozen case: a poison packet on an active client
	// is still dropped, exactly as before.
	t.Run("permanent revert on an active client still drops", func(t *testing.T) {
		dst := &statusDest{mockDest: mockDest{relayErr: chain.Permanent(errors.New("reverted"))}, active: true, status: "Active"}
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, dst, &mockBuilder{})

		rq := m.handleBatch(context.Background(), []chain.Event{{Type: chain.SendPacket, Height: 5, Raw: []byte("p")}})
		if len(rq) != 0 {
			t.Fatalf("a poison packet on an active client must still drop, got %v", rq)
		}
		if m.clientHold.Load() != nil {
			t.Fatal("an active client must not be held")
		}
	})

	// The client freezes while a permanently-failed batch is being isolated: the
	// packet that hit the freeze and every one after it are held, not dropped.
	t.Run("freeze during isolation holds the rest", func(t *testing.T) {
		dst := &freezingIsolationDest{}
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, dst, &mockBuilder{})

		rq := m.handleBatch(context.Background(), threePackets())
		if len(dst.relayed) != 1 || string(dst.relayed[0].Packet) != "a" {
			t.Fatalf("the first singleton landed before the freeze, got %+v", dst.relayed)
		}
		if len(rq) != 2 || rq[0] != 1 || rq[1] != 2 {
			t.Fatalf("the packets after the freeze must be re-queued, got %v", rq)
		}
		// batch + "a" + "b": once the client refuses, "c" is not sent into it.
		if dst.relayCalls != 3 {
			t.Fatalf("isolation must stop at the freeze, got %d RelayPackets calls", dst.relayCalls)
		}
	})

	// The client update is what a frozen client refuses first on a path that is
	// not folding. That must arm the hold too, not read as a source failure.
	t.Run("refused client update holds", func(t *testing.T) {
		dst := &mockDest{updateErr: fmt.Errorf("evm: submit client update: %w", errFrozenRevert)}
		src := &mockSource{latest: 100}
		m := NewModule("cosmos->eth", "client-0", src, dst, &mockBuilder{})

		rq := m.handleBatch(context.Background(), threePackets())
		if len(rq) != 3 || dst.relayCalls != 0 {
			t.Fatalf("want all 3 held and no packet tx, got rq=%v relayCalls=%d", rq, dst.relayCalls)
		}
		if m.clientHold.Load() == nil {
			t.Fatal("a refused client update must arm the hold")
		}
		if !m.sourceProbeAt.IsZero() {
			t.Fatal("a frozen destination must not be blamed on the source")
		}
	})

	// The packet path's client update, refused without a selector: the status
	// fallback holds it, and the next batch spends no further update.
	t.Run("refused client update without selector holds", func(t *testing.T) {
		dst := &statusDest{mockDest: mockDest{updateErr: errBareRevert}, status: "Frozen"}
		b := &mockBuilder{}
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, dst, b)

		if rq := m.handleBatch(context.Background(), threePackets()); len(rq) != 3 {
			t.Fatalf("want all 3 held, got %v", rq)
		}
		if m.clientHold.Load() == nil || !m.sourceProbeAt.IsZero() {
			t.Fatal("a frozen client must be held, and not blamed on the source")
		}
		built := b.built
		m.handleBatch(context.Background(), threePackets())
		if b.built != built {
			t.Fatalf("held: no further update may be built, got %d -> %d", built, b.built)
		}
	})

	// The fallback only changes the frozen case: a permanent update failure on an
	// active client keeps its previous handling.
	t.Run("refused client update on an active client is not held", func(t *testing.T) {
		dst := &statusDest{mockDest: mockDest{updateErr: errBareRevert}, active: true, status: "Active"}
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, dst, &mockBuilder{})

		m.handleBatch(context.Background(), threePackets())
		if m.clientHold.Load() != nil {
			t.Fatal("an active client must not be held")
		}
	})

	// #402 task: a relayer restarted against an already-frozen client says so at
	// startup, and resumes by itself once the client is active again.
	t.Run("startup check holds, probe lifts", func(t *testing.T) {
		dst := &statusDest{status: "Frozen"}
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, dst, &mockBuilder{})

		out := captureLog(func() { m.checkClientAtStartup(context.Background()) })
		if !strings.Contains(out, "is Frozen") {
			t.Fatalf("startup must name the frozen client:\n%s", out)
		}
		if rq := m.handleBatch(context.Background(), threePackets()); len(rq) != 3 || dst.relayCalls != 0 {
			t.Fatalf("held at startup: want 3 re-queued and no tx, got rq=%v relayCalls=%d", rq, dst.relayCalls)
		}

		// Unfrozen. Before the probe is due nothing changes; once it is, the next
		// batch re-reads the status, lifts the hold and relays.
		dst.active, dst.status = true, "Active"
		m.handleBatch(context.Background(), threePackets())
		if dst.relayCalls != 0 {
			t.Fatal("the hold must not be re-checked before its probe is due")
		}
		m.batchMu.Lock()
		m.clientProbeAt = time.Now().Add(-time.Second)
		m.batchMu.Unlock()
		if rq := m.handleBatch(context.Background(), threePackets()); len(rq) != 0 || len(dst.relayed) != 3 {
			t.Fatalf("after unfreeze every packet relays: rq=%v relayed=%d", rq, len(dst.relayed))
		}
		if m.clientHold.Load() != nil {
			t.Fatal("the hold must be lifted")
		}
	})

	// A quiet path delivers no batch, so the refresh loop's check must be able to
	// lift the hold by itself -- or an unfrozen client is never refreshed again.
	t.Run("quiet path lifts the hold from the refresh check", func(t *testing.T) {
		dst := &statusDest{status: "Frozen"}
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, dst, &mockBuilder{})
		m.checkClientAtStartup(context.Background())
		if !m.clientStillHeld(context.Background()) {
			t.Fatal("frozen at startup must be held")
		}

		dst.active, dst.status = true, "Active"
		m.batchMu.Lock()
		m.clientProbeAt = time.Now().Add(-time.Second)
		m.batchMu.Unlock()
		if m.clientStillHeld(context.Background()) {
			t.Fatal("an active client must lift the hold from the refresh check")
		}
	})

	// "Do not know" is neither answer: an unreadable status at startup must not
	// hold a healthy path, and one while held must not lift the hold.
	t.Run("status read errors change nothing", func(t *testing.T) {
		dst := &statusDest{statusErr: errors.New("rpc down")}
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, dst, &mockBuilder{})
		m.checkClientAtStartup(context.Background())
		if m.clientHold.Load() != nil {
			t.Fatal("an unreadable status must not hold the path")
		}

		m.batchMu.Lock()
		m.noteClientInactive("Frozen", nil)
		m.clientProbeAt = time.Now().Add(-time.Second)
		m.batchMu.Unlock()
		if !m.clientStillHeld(context.Background()) {
			t.Fatal("an unreadable status must not lift the hold")
		}
	})
}

// freezingIsolationDest reverts the full batch permanently while its client is
// still active, then freezes after the first singleton lands.
type freezingIsolationDest struct {
	mockDest
	frozen bool
}

func (d *freezingIsolationDest) RelayPackets(_ context.Context, packets []chain.RelayPacket) (int, error) {
	d.relayCalls++
	if len(packets) > 1 {
		return 0, chain.Permanent(errors.New("poison reverted the batch"))
	}
	if d.frozen {
		return 0, errFrozenRevert
	}
	d.relayed = append(d.relayed, packets...)
	d.frozen = true
	return 1, nil
}

// frozenUpdateDest refuses every client update the way a frozen SpectreClient
// does, and reports a client that is already due for refresh.
type frozenUpdateDest struct {
	mockDest
	updateCalls atomic.Int32
	// updateErr overrides the refusal; nil means the recognised errFrozenRevert.
	updateErr error
}

func (d *frozenUpdateDest) UpdateClient(context.Context, string, chain.ClientUpdate) error {
	d.updateCalls.Add(1)
	if d.updateErr != nil {
		return d.updateErr
	}
	return fmt.Errorf("evm: submit client update: %w", errFrozenRevert)
}

// selectorlessFrozenDest refuses updates the way a frozen client does through an
// RPC that omits revert data -- a bare permanent failure -- while its status
// query still says Frozen.
type selectorlessFrozenDest struct {
	frozenUpdateDest
}

func (d *selectorlessFrozenDest) ClientActive(context.Context) (bool, string, error) {
	return false, "Frozen", nil
}

// errBareRevert is what the EVM handler returns when the replay carried no revert
// data to match a selector against.
var errBareRevert = fmt.Errorf("evm: submit client update: tx 0xabc reverted (status=0, gasUsed=1): %w",
	services.ErrPermanentRelayFailure)

func (d *frozenUpdateDest) ClientExpiresAt(context.Context, string) (time.Time, time.Duration, error) {
	return time.Now(), time.Hour, nil // inside the refresh margin: due now
}

// A client that freezes after startup on a QUIET path is noticed by the loops
// that keep running there. Each one must arm the hold on its first refused
// update and stop submitting, and Status must report HELD without waiting for a
// packet to reach handleBatch.
func TestClientHoldArmedByBackgroundUpdates(t *testing.T) {
	// How long the loop is left running after the hold is armed. Far more than
	// its fast cadence, far less than the hold's one-minute probe.
	const settle = 100 * time.Millisecond

	t.Run("refresh", func(t *testing.T) {
		withFastRefreshTick(t)
		dst := &frozenUpdateDest{}
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, dst, &mockBuilder{})

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		done := make(chan struct{})
		go func() { defer close(done); m.refreshLoop(ctx) }()

		waitFor(t, ctx, func() bool { return m.clientHold.Load() != nil }, "refresh never armed the hold")
		time.Sleep(settle)
		cancel()
		<-done

		if got := dst.updateCalls.Load(); got != 1 {
			t.Fatalf("refresh must stop after the first refused update, got %d submissions", got)
		}
		if got := m.Status(context.Background()).ClientHeld; got == "" {
			t.Fatal("status must report HELD on a quiet path")
		}
	})

	t.Run("periodic update", func(t *testing.T) {
		var calls atomic.Int32
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, &mockDest{}, &mockBuilder{},
			WithPeriodicUpdate(time.Millisecond, 0, func(context.Context) error {
				calls.Add(1)
				return fmt.Errorf("[RefreshCosmosClient] send tx (hop 0): %w", errFrozenRevert)
			}),
		)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		done := make(chan struct{})
		go func() { defer close(done); m.periodicUpdateLoop(ctx) }()

		waitFor(t, ctx, func() bool { return m.clientHold.Load() != nil }, "periodic update never armed the hold")
		time.Sleep(settle)
		cancel()
		<-done

		if got := calls.Load(); got != 1 {
			t.Fatalf("periodic update must stop after the first refused rotation, got %d", got)
		}
	})

	// The revert reached the relayer without its selector. The status query is the
	// fallback: one refused submission, then held.
	t.Run("refresh, revert without selector", func(t *testing.T) {
		withFastRefreshTick(t)
		dst := &selectorlessFrozenDest{frozenUpdateDest{updateErr: errBareRevert}}
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, dst, &mockBuilder{})

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		done := make(chan struct{})
		go func() { defer close(done); m.refreshLoop(ctx) }()

		waitFor(t, ctx, func() bool { return m.clientHold.Load() != nil }, "refresh never armed the hold")
		time.Sleep(settle)
		cancel()
		<-done

		if got := dst.updateCalls.Load(); got != 1 {
			t.Fatalf("want 1 refused submission, got %d", got)
		}
	})

	t.Run("periodic update, revert without selector", func(t *testing.T) {
		var calls atomic.Int32
		dst := &selectorlessFrozenDest{}
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, dst, &mockBuilder{},
			WithPeriodicUpdate(time.Millisecond, 0, func(context.Context) error {
				calls.Add(1)
				return fmt.Errorf("[RefreshCosmosClient] send tx (hop 0): %w", errBareRevert)
			}),
		)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		done := make(chan struct{})
		go func() { defer close(done); m.periodicUpdateLoop(ctx) }()

		waitFor(t, ctx, func() bool { return m.clientHold.Load() != nil }, "periodic update never armed the hold")
		time.Sleep(settle)
		cancel()
		<-done

		if got := calls.Load(); got != 1 {
			t.Fatalf("want 1 refused rotation, got %d", got)
		}
	})

	// Any other failure keeps its own backoff and must not hold the path.
	t.Run("ordinary failure does not hold", func(t *testing.T) {
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, &mockDest{}, &mockBuilder{})
		if m.armClientHoldFrom(context.Background(), errors.New("rpc unavailable")) || m.clientHold.Load() != nil {
			t.Fatal("an ordinary failure must not arm the hold")
		}
	})
}

// errSDKSimulationRejection is what a folded Cosmos/L2 batch returns on a frozen
// client: the SDK re-wraps the Simulate handler's client/29 as sdk/6, so the
// error is neither the sentinel nor permanent (PR #536 review).
var errSDKSimulationRejection = fmt.Errorf("[SendCosmosTx] simulation failed; refusing to split atomic batch: %w",
	&services.CosmosTxFailure{
		Stage: services.CosmosStageSimulation, Code: 6, Codespace: "sdk",
		Log: "rpc error: code = Unknown desc = 08-wasm-0 is Frozen: client state is not active: unknown request",
	})

// foldingStatusDest is a folding Cosmos destination that can report its
// client's status, like chain/cosmos and chain/l2rollup.
type foldingStatusDest struct {
	foldingMockDest
	active      bool
	status      string
	statusCalls int
}

func (d *foldingStatusDest) ClientActive(context.Context) (bool, string, error) {
	d.statusCalls++
	return d.active, d.status, nil
}

func TestClientHoldOnSimulationRejection(t *testing.T) {
	t.Run("folded batch on a frozen client is held", func(t *testing.T) {
		dst := &foldingStatusDest{foldingMockDest: foldingMockDest{enabled: true, foldErr: errSDKSimulationRejection}, status: "Frozen"}
		b := &mockBuilder{}
		m := NewModule("eth->cosmos", "08-wasm-0", &mockSource{latest: 100}, dst, b)

		if rq := m.handleBatch(context.Background(), threePackets()); len(rq) != 3 {
			t.Fatalf("want all 3 kept, got %v", rq)
		}
		if m.clientHold.Load() == nil {
			t.Fatal("a Simulate rejection on a frozen client must arm the hold")
		}
		// Held: the next flush builds no update and submits nothing.
		built := b.built
		m.handleBatch(context.Background(), threePackets())
		if dst.foldCalls != 1 || b.built != built {
			t.Fatalf("held batch re-proved or re-submitted: foldCalls=%d built=%d->%d", dst.foldCalls, built, b.built)
		}
	})

	t.Run("unfolded batch on a frozen client is held", func(t *testing.T) {
		dst := &statusDest{mockDest: mockDest{relayErr: errSDKSimulationRejection}, status: "Frozen"}
		m := NewModule("eth->cosmos", "08-wasm-0", &mockSource{latest: 100}, dst, &mockBuilder{})

		if rq := m.handleBatch(context.Background(), threePackets()); len(rq) != 3 || m.clientHold.Load() == nil {
			t.Fatalf("want all 3 kept and the path held, got rq=%v held=%v", rq, m.clientHold.Load() != nil)
		}
		m.handleBatch(context.Background(), threePackets())
		if dst.relayCalls != 1 {
			t.Fatalf("held batch re-submitted: %d RelayPackets calls", dst.relayCalls)
		}
	})

	// A Simulate rejection on an ACTIVE client is a message failure, not the
	// client's: no hold. Where it goes from there is
	// TestFoldedRefusalIsAttributed.
	t.Run("active client is not held", func(t *testing.T) {
		dst := &foldingStatusDest{foldingMockDest: foldingMockDest{enabled: true, foldErr: errSDKSimulationRejection}, active: true, status: "Active"}
		m := NewModule("eth->cosmos", "08-wasm-0", &mockSource{latest: 100}, dst, &mockBuilder{})

		m.handleBatch(context.Background(), threePackets())
		if m.clientHold.Load() != nil || dst.statusCalls == 0 {
			t.Fatalf("want no hold after a status query, got held=%v statusCalls=%d",
				m.clientHold.Load() != nil, dst.statusCalls)
		}
	})

	// A transport failure carries no ABCI metadata and costs no status query.
	t.Run("transport failure does not query the status", func(t *testing.T) {
		dst := &foldingStatusDest{foldingMockDest: foldingMockDest{enabled: true, foldErr: errors.New("simulate ABCI query failed: connection refused")}, status: "Frozen"}
		m := NewModule("eth->cosmos", "08-wasm-0", &mockSource{latest: 100}, dst, &mockBuilder{})

		m.handleBatch(context.Background(), threePackets())
		if dst.statusCalls != 0 || m.clientHold.Load() != nil {
			t.Fatalf("a transport failure must not query or hold: statusCalls=%d", dst.statusCalls)
		}
	})
}

// errPoisonSimulationRejection is a folded Cosmos batch refused by Simulate because
// one of its packets names a destination port the chain has no route for. Any
// app can send such a packet through the real client (#606 P1-4). The SDK
// reports it as sdk/6 like every Simulate refusal, so it names no message.
var errPoisonSimulationRejection = fmt.Errorf("[SendCosmosTx] simulation failed; refusing to split atomic batch: %w",
	&services.CosmosTxFailure{
		Stage: services.CosmosStageSimulation, Code: 6, Codespace: "sdk",
		Log: "rpc error: code = Unknown desc = recovered: no route for not-a-port: panic: unknown request",
	})

// transientPoisonFoldingDest is foldingStatusDest whose poison packets are
// refused with a transient error when sent alone, the way a Cosmos CheckTx
// refusal was classified before #606 P1-4.
type transientPoisonFoldingDest struct {
	foldingStatusDest
	transientPoison map[string]bool
}

func (d *transientPoisonFoldingDest) RelayPackets(ctx context.Context, packets []chain.RelayPacket) (int, error) {
	for _, p := range packets {
		if d.transientPoison[string(p.Packet)] {
			d.relayCalls++
			return 0, &services.CosmosTxFailure{Stage: "CheckTx", Code: 3, Codespace: "channelv2", Log: "payload version cannot be empty"}
		}
	}
	return d.foldingStatusDest.RelayPackets(ctx, packets)
}

// A folded Cosmos batch that Simulate refuses on an Active client used to be
// re-queued whole: the same batch was refused again every flush, so one packet
// held its batch-mates and the client update until it timed out (#606 P1-4). It
// now goes to the attribution the permanent path already had: the update alone,
// then every packet alone, and only a packet's own failure counts against it.
// A folded batch whose simulated gas no block holds goes the same way.
func TestFoldedRefusalIsAttributed(t *testing.T) {
	activeFolding := func() foldingStatusDest {
		return foldingStatusDest{
			foldingMockDest: foldingMockDest{enabled: true, foldErr: errPoisonSimulationRejection},
			active:          true, status: "Active",
		}
	}

	t.Run("the update lands alone, the batch-mates are delivered, the poison drops", func(t *testing.T) {
		dst := &foldingStatusDest{}
		*dst = activeFolding()
		dst.poison = map[string]bool{"b": true}
		m, _ := newLedgerModule(t, &mockSource{latest: 100}, dst, &mockBuilder{})

		var rq []int
		out := captureLog(func() { rq = m.handleBatch(context.Background(), threePackets()) })

		if len(rq) != 0 {
			t.Fatalf("nothing should be re-queued, got %v\n%s", rq, out)
		}
		if dst.foldCalls != 1 || len(dst.updates) != 1 {
			t.Fatalf("want one folded attempt then the update alone, got foldCalls=%d updates=%d", dst.foldCalls, len(dst.updates))
		}
		if got := relayedSeqs(dst.relayed); got != "1,3" {
			t.Fatalf("the batch-mates must be delivered, relayed %q", got)
		}
		drops := m.dropped.Snapshot()
		if len(drops) != 1 || drops[0].Sequence != 2 {
			t.Fatalf("only the poison may be dropped, ledger %+v", drops)
		}
		if m.clientHold.Load() != nil {
			t.Fatal("an Active client must not be held")
		}
	})

	// The halves of a batch no block holds may each fit: the update alone, then
	// every packet alone, and nothing is dropped.
	t.Run("a folded batch over the block gas limit is sent in parts", func(t *testing.T) {
		dst := &foldingStatusDest{}
		*dst = activeFolding()
		dst.foldErr = fmt.Errorf("[SendCosmosTx] simulated gas 30000000 exceeds max block gas 20000000; refusing to split atomic batch: %w",
			services.ErrAtomicBatchOverBlockGas)
		m, _ := newLedgerModule(t, &mockSource{latest: 100}, dst, &mockBuilder{})

		rq := m.handleBatch(context.Background(), threePackets())

		if len(rq) != 0 || len(dst.updates) != 1 {
			t.Fatalf("want nothing re-queued after the update alone, got rq=%v updates=%d", rq, len(dst.updates))
		}
		if got := relayedSeqs(dst.relayed); got != "1,2,3" {
			t.Fatalf("every packet must be delivered on its own, relayed %q", got)
		}
		if len(m.dropped.Snapshot()) != 0 {
			t.Fatal("nothing may be dropped")
		}
	})

	// The poison's own failure decides what happens to it, and to nothing else:
	// a transient one keeps it queued, alone.
	t.Run("a poison refused transiently stays queued alone", func(t *testing.T) {
		dst := &transientPoisonFoldingDest{foldingStatusDest: activeFolding(), transientPoison: map[string]bool{"b": true}}
		m, _ := newLedgerModule(t, &mockSource{latest: 100}, dst, &mockBuilder{})

		rq := m.handleBatch(context.Background(), threePackets())

		if len(rq) != 1 || rq[0] != 1 {
			t.Fatalf("want only the poison (index 1) re-queued, got %v", rq)
		}
		if got := relayedSeqs(dst.relayed); got != "1,3" {
			t.Fatalf("the batch-mates must be delivered, relayed %q", got)
		}
		if len(m.dropped.Snapshot()) != 0 {
			t.Fatal("a transient failure must not drop")
		}
	})

	// The refusal named nothing, so an update that fails alone proves nothing
	// about any packet: all kept, none dropped.
	t.Run("an update refused alone keeps every packet", func(t *testing.T) {
		dst := &foldingStatusDest{}
		*dst = activeFolding()
		dst.updateErr = errors.New("update refused")
		m, _ := newLedgerModule(t, &mockSource{latest: 100}, dst, &mockBuilder{})

		rq := m.handleBatch(context.Background(), threePackets())

		if len(rq) != 3 {
			t.Fatalf("want all 3 kept, got %v", rq)
		}
		if dst.relayCalls != 0 || len(m.dropped.Snapshot()) != 0 {
			t.Fatalf("no packet may be sent or dropped on the update's failure: relayCalls=%d drops=%d",
				dst.relayCalls, len(m.dropped.Snapshot()))
		}
	})

	// A packets-only send never returns a Simulate refusal: the transaction
	// handler splits a refused batch itself. The rule is for folded sends only.
	t.Run("no folded update, no attribution", func(t *testing.T) {
		dst := &statusDest{mockDest: mockDest{relayErr: errPoisonSimulationRejection}, active: true, status: "Active"}
		m := NewModule("eth->cosmos", "08-wasm-0", &mockSource{latest: 100}, dst, &mockBuilder{})

		if rq := m.handleBatch(context.Background(), threePackets()); len(rq) != 3 {
			t.Fatalf("want all 3 re-queued, got %v", rq)
		}
		if dst.relayCalls != 1 {
			t.Fatalf("an unfolded refusal must not be isolated: %d RelayPackets calls", dst.relayCalls)
		}
	})
}

func relayedSeqs(packets []chain.RelayPacket) string {
	seqs := make([]string, 0, len(packets))
	for _, p := range packets {
		seqs = append(seqs, fmt.Sprint(p.Sequence))
	}
	return strings.Join(seqs, ",")
}

// errForgedFrozenRevert is what the EVM pre-flight returns when a message reverts
// with the FrozenClientState() selector. The selector is four bytes any contract
// can revert with: here an ERC20 whose transfer reverts with it, reached by the
// refund of an acknowledgement or a timeout (#606 P1-1).
var errForgedFrozenRevert = fmt.Errorf("multicall would revert with FrozenClientState at block 12; not broadcast: %w",
	services.ErrClientNotActive)

// sentinelPoisonDest is an EVM destination with an Active client on which one
// packet's own callback reverts with the FrozenClientState() selector. A batch
// carrying that packet reverts as a whole, and commits nothing.
type sentinelPoisonDest struct {
	statusDest
	poison string
}

func (d *sentinelPoisonDest) RelayPackets(_ context.Context, packets []chain.RelayPacket) (int, error) {
	d.relayCalls++
	for _, p := range packets {
		if string(p.Packet) == d.poison {
			return 0, errForgedFrozenRevert
		}
	}
	d.relayed = append(d.relayed, packets...)
	return len(packets), nil
}

// foldingSentinelPoisonDest is sentinelPoisonDest on a destination that folds
// the client update into the packet transaction.
type foldingSentinelPoisonDest struct {
	sentinelPoisonDest
	foldCalls int
}

func (d *foldingSentinelPoisonDest) SupportsUpdatePacketFolding() bool { return true }

func (d *foldingSentinelPoisonDest) RelayWithUpdate(_ context.Context, _ string, update chain.ClientUpdate, packets []chain.RelayPacket) error {
	d.foldCalls++
	for _, p := range packets {
		if string(p.Packet) == d.poison {
			return errForgedFrozenRevert
		}
	}
	d.updates = append(d.updates, update)
	d.relayed = append(d.relayed, packets...)
	return nil
}

// freezingSentinelPoisonDest is sentinelPoisonDest whose client really freezes
// once a singleton lands: from then on every message reverts with
// FrozenClientState() and the status reads Frozen.
type freezingSentinelPoisonDest struct {
	sentinelPoisonDest
}

func (d *freezingSentinelPoisonDest) RelayPackets(ctx context.Context, packets []chain.RelayPacket) (int, error) {
	if !d.active {
		d.relayCalls++
		return 0, errFrozenRevert
	}
	n, err := d.sentinelPoisonDest.RelayPackets(ctx, packets)
	if err == nil {
		d.active, d.status = false, "Frozen"
	}
	return n, err
}

func relayedPayloads(packets []chain.RelayPacket) string {
	payloads := make([]string, len(packets))
	for i, p := range packets {
		payloads[i] = string(p.Packet)
	}
	return strings.Join(payloads, ",")
}

// #606 P1-1: the not-active sentinel holds the direction only when the client
// does not answer Active. Before, any packet whose callback reverted with the
// FrozenClientState() selector held the whole direction, re-armed after every
// probe, and its batch-mates were never delivered.
func TestClientRefusalIsCheckedAgainstClientStatus(t *testing.T) {
	t.Run("active client: the poison drops alone and its batch-mates are delivered", func(t *testing.T) {
		dst := &sentinelPoisonDest{statusDest: statusDest{active: true, status: "Active"}, poison: "b"}
		m, _ := newLedgerModule(t, &mockSource{latest: 100}, dst, &mockBuilder{})

		var rq []int
		out := captureLog(func() { rq = m.handleBatch(context.Background(), threePackets()) })

		if len(rq) != 0 {
			t.Fatalf("nothing is left to retry, got %v", rq)
		}
		if got := relayedPayloads(dst.relayed); got != "a,c" {
			t.Fatalf("the batch-mates must be delivered, got %q", got)
		}
		// The batch, then one singleton each.
		if dst.relayCalls != 4 {
			t.Fatalf("want the batch isolated into singletons, got %d RelayPackets calls", dst.relayCalls)
		}
		if m.clientHold.Load() != nil {
			t.Fatalf("an Active client must not be held:\n%s", out)
		}
		if !strings.Contains(out, "DROP packet (ack seq=2") || !strings.Contains(out, "reads Active") {
			t.Fatalf("the poison must drop, naming the status read:\n%s", out)
		}
		if !m.heldAfterDrop(chain.AckPacket, []byte("b")) {
			t.Fatal("the poison must be recorded in the drop ledger")
		}

		// The next pass is not held either: the ledger keeps the poison out, and
		// the other packets go in one transaction.
		calls := dst.relayCalls
		captureLog(func() { rq = m.handleBatch(context.Background(), threePackets()) })
		if len(rq) != 0 || dst.relayCalls != calls+1 || m.clientHold.Load() != nil {
			t.Fatalf("second pass: want one transaction and no hold, got rq=%v relayCalls=%d->%d held=%v",
				rq, calls, dst.relayCalls, m.clientHold.Load() != nil)
		}
	})

	t.Run("active client, folded batch: the update lands alone and the poison drops alone", func(t *testing.T) {
		dst := &foldingSentinelPoisonDest{sentinelPoisonDest: sentinelPoisonDest{
			statusDest: statusDest{active: true, status: "Active"}, poison: "b",
		}}
		m, _ := newLedgerModule(t, &mockSource{latest: 100}, dst, &mockBuilder{})

		var rq []int
		out := captureLog(func() { rq = m.handleBatch(context.Background(), threePackets()) })

		if len(rq) != 0 || m.clientHold.Load() != nil {
			t.Fatalf("want nothing re-queued and no hold, got rq=%v held=%v:\n%s", rq, m.clientHold.Load() != nil, out)
		}
		if dst.foldCalls != 1 || len(dst.updates) != 1 {
			t.Fatalf("want one folded attempt, then the update alone: foldCalls=%d updates=%d", dst.foldCalls, len(dst.updates))
		}
		if got := relayedPayloads(dst.relayed); got != "a,c" {
			t.Fatalf("the batch-mates must be delivered, got %q", got)
		}
		if !m.heldAfterDrop(chain.AckPacket, []byte("b")) {
			t.Fatalf("the poison must be dropped into the ledger:\n%s", out)
		}
	})

	// The status read is the only thing that changed: a client that is really
	// frozen, or whose status cannot be read, is held exactly as before.
	for _, tc := range []struct {
		name string
		dst  statusDest
		held string // what the hold says: the status read, if there is one
	}{
		{"frozen client still holds", statusDest{status: "Frozen"}, "is Frozen"},
		{"unreadable status still holds", statusDest{statusErr: errors.New("rpc down")}, "is not active"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dst := &sentinelPoisonDest{statusDest: tc.dst, poison: "b"}
			m, _ := newLedgerModule(t, &mockSource{latest: 100}, dst, &mockBuilder{})

			var rq []int
			out := captureLog(func() { rq = m.handleBatch(context.Background(), threePackets()) })

			if len(rq) != 3 || dst.relayCalls != 1 {
				t.Fatalf("want all 3 held without isolation, got rq=%v relayCalls=%d", rq, dst.relayCalls)
			}
			if m.clientHold.Load() == nil || strings.Contains(out, "DROP") {
				t.Fatalf("want a hold and no DROP:\n%s", out)
			}
			if dst.statusCalls != 1 {
				t.Fatalf("want exactly one status read, got %d", dst.statusCalls)
			}
			if held := *m.clientHold.Load(); !strings.Contains(held, tc.held) {
				t.Fatalf("the hold must say %q, got %q", tc.held, held)
			}
		})
	}

	// A forged selector starts the isolation, and the client really freezes part
	// way through it. The status read inside the isolation says Frozen, so the
	// packet that hit the freeze and every one after it are held, not dropped.
	t.Run("real freeze during isolation holds the rest, naming the status", func(t *testing.T) {
		dst := &freezingSentinelPoisonDest{sentinelPoisonDest: sentinelPoisonDest{
			statusDest: statusDest{active: true, status: "Active"}, poison: "c",
		}}
		m, _ := newLedgerModule(t, &mockSource{latest: 100}, dst, &mockBuilder{})

		var rq []int
		out := captureLog(func() { rq = m.handleBatch(context.Background(), threePackets()) })

		if got := relayedPayloads(dst.relayed); got != "a" {
			t.Fatalf("the first singleton landed before the freeze, got %q", got)
		}
		if len(rq) != 2 || rq[0] != 1 || rq[1] != 2 {
			t.Fatalf("the packets after the freeze must be re-queued, got %v", rq)
		}
		// batch + "a" + "b": once the client refuses, "c" is not sent into it.
		if dst.relayCalls != 3 {
			t.Fatalf("isolation must stop at the freeze, got %d RelayPackets calls", dst.relayCalls)
		}
		if strings.Contains(out, "DROP") || m.heldAfterDrop(chain.AckPacket, []byte("b")) ||
			m.heldAfterDrop(chain.SendPacket, []byte("c")) {
			t.Fatalf("nothing may be dropped on a real freeze:\n%s", out)
		}
		held := m.clientHold.Load()
		if held == nil {
			t.Fatalf("a real freeze must arm the hold:\n%s", out)
		}
		if !strings.Contains(*held, "is Frozen") {
			t.Fatalf("the hold must name the status it read, got %q", *held)
		}
	})

	// The same check guards the client-update holds, in handleBatch and in the
	// loops beside it.
	t.Run("refused client update on an active client is not held", func(t *testing.T) {
		dst := &statusDest{mockDest: mockDest{updateErr: fmt.Errorf("evm: submit client update: %w", errFrozenRevert)},
			active: true, status: "Active"}
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 100}, dst, &mockBuilder{})

		var rq []int
		captureLog(func() { rq = m.handleBatch(context.Background(), threePackets()) })
		if len(rq) != 3 || m.clientHold.Load() != nil {
			t.Fatalf("want all 3 re-queued and no hold, got rq=%v held=%v", rq, m.clientHold.Load() != nil)
		}
		var held bool
		captureLog(func() { held = m.armClientHoldFrom(context.Background(), errFrozenRevert) })
		if held || m.clientHold.Load() != nil {
			t.Fatal("the refresh and periodic loops must not hold an Active client")
		}
	})
}
