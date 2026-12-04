// Package relay drives one relay path (source -> destination) using only the
// chain adapter contract. Chain-specific work (RPC, event decode, proof/attest,
// gap recovery) lives inside the adapters, so this loop is generic and depends
// only on the chain interfaces — no god-object, testable with mock adapters.
package relay

import (
	"context"
	"errors"
	"fmt"
	"log"
	"relayer/chain"
	"relayer/services"
	workergroup "relayer/workers"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// defaultRefreshMargin is used only when the destination cannot report a
// trusting period. A margin fixed in absolute time is wrong in both directions:
// against a period measured in days it acts far earlier than needed, and against
// one shorter than the margin itself the condition below is ALWAYS true, so the
// routine refreshes on every tick forever instead of when the client needs it.
//
// The real margin is a fraction of the period the destination reports; see
// services.RefreshSafetyMargin, which is the same rule the refresh-interval
// calculation already uses. Keeping a second rule here is what produced a
// hard-coded 30 minutes with no relation to any client's real trusting period.
const defaultRefreshMargin = 30 * time.Minute

// refreshTick is how often the refresh routine re-checks client expiry.
// It is a var, not a const, only so tests can drive the loop without waiting a
// minute; nothing outside the package reassigns it (same arrangement as
// l2rollup's l2SubscribeInterval).
var refreshTick = time.Minute

// refreshBackoffCeiling is the widest spacing the retry ever uses, whatever the
// client's own window allows. Five minutes fits eight attempts into the default
// one-hour margin and keeps no gap longer than a twelfth of it.
const refreshBackoffCeiling = 5 * time.Minute

// refreshBackoffFloor keeps the retry from becoming a hot loop on a client whose
// margin is seconds wide.
const refreshBackoffFloor = time.Second

// defaultScanInterval is the default timeout scan cadence.
const defaultScanInterval = 30 * time.Second

// defaultAckWatchInterval is how often the owed-acknowledgement records are
// checked, and defaultAckOverdueAfter how long an acknowledgement may be owed
// before it is named.
//
// Fifteen minutes is past every normal round trip on the paths this drives -- a
// finalized L2 frontier is the slowest and sits tens of minutes behind the head,
// so the threshold has to clear that or a perfectly healthy packet would be
// reported as overdue.
//
// It does not always clear it: an acknowledgement written on an Ethereum or L2
// source waits for finality, and that can outlast the threshold on an ordinary
// transfer. Such a packet is still reported -- the age is the alert -- but as
// observed and waiting for its height, not as missing (reportOverdueAcks).
const (
	defaultAckWatchInterval = 5 * time.Minute
	defaultAckOverdueAfter  = 15 * time.Minute
)

// defaultFlushInterval is the cadence of the enumeration backstop. Five minutes
// rather than the scan's thirty seconds: each pass is real queries against both
// chains, and since a query finds a packet at ANY age, running it more often
// buys nothing -- unlike the block scan, which only ever sees its own window.
const defaultFlushInterval = 5 * time.Minute

// Periodic-update failure backoff bounds (exponential 1m→15m), mirroring the legacy
// routineBackoff: a persistently failing client-update — e.g. a rotation tx that
// keeps reverting — must not resubmit every interval and drain the signer's gas.
const (
	periodicUpdateBackoffMin = time.Minute
	periodicUpdateBackoffMax = 15 * time.Minute
)

// defaultPeriodicUpdateInterval is the fallback force-rotation cadence when the
// caller does not derive one from the on-chain trusting period (matches the
// legacy DEFAULT_REFRESH_INTERVAL).
const defaultPeriodicUpdateInterval = 24 * time.Hour

// Module drives a single source -> destination relay path.
type Module struct {
	name     string
	clientID string
	src      chain.Source
	dst      chain.Destination
	builder  chain.Builder

	// Optional timeout-recovery wiring (nil when the path has no timeout scanner,
	// e.g. a mock or a permissioned client that cannot time out).
	scan                ScanFunc
	scanInterval        time.Duration
	ackDue              AckDueFunc
	ackSettled          AckSettledFunc
	overdueAcks         OverdueAcksFunc
	ackObserved         AckObservedFunc
	ackWatchInterval    time.Duration
	ackOverdueAfter     time.Duration
	flushInterval       time.Duration
	flushBatchSize      int // packets per flush batch, <= 0 = services.DefaultBatchSize; see flushBatches
	track               TrackFunc
	untrack             UntrackFunc
	pendingSettled      PendingSettledFunc
	observeClientUpdate ClientUpdateObserver
	// filter refuses packets this relayer does not serve (nil: none refused).
	// See refused.go.
	filter PacketFilterFunc
	// dropped holds packets out of the relay path after a permanent failure
	// (nil: a drop lasts only until the next flush pass). See dropped.go.
	dropped *services.DropLedger
	// clock replaces time.Now for the drop ledger in tests.
	clock func() time.Time

	// Optional fixed-cadence forced update (nil when the destination client's
	// freshness is fully captured by ClientExpiresAt, e.g. the beacon client).
	periodicUpdate             PeriodicUpdateFunc
	periodicUpdateInterval     time.Duration
	periodicUpdateInitialDelay time.Duration

	// waits records how long each parked packet has been waiting, so the waiting
	// logs report an age and not just a count. Purely observational — it never
	// gates a relay decision.
	waits *waitTracker
	// beats records when each background loop last completed a pass, so a quiet
	// direction can be told from a wedged one without a goroutine dump.
	beats *heartbeats

	// maintenance is held by whichever of refreshLoop and periodicUpdateLoop is
	// refreshing the client, across its freshness check and its update, and
	// records when the last refresh finished. See maintenance.go.
	maintenance *maintenanceGate

	// lastHeight is the highest source height whose ClientUpdate we have
	// submitted. It enforces the append-only / monotonic invariant across the
	// event and refresh goroutines, so a lower or stale update (e.g. a builder
	// returning "no update needed") is skipped rather than replayed.
	mu         sync.Mutex
	lastHeight uint64

	// sourceProbeAt is when the source may be asked again after it returned a
	// PERMANENT failure, and sourceBackoff is the interval that produced it. Both
	// zero while the source is healthy. Guarded by batchMu, like lastWait.
	//
	// A permanent source failure -- a misconfigured attestor route, a malformed
	// request, an RPC the daemon does not implement -- cannot be fixed by asking
	// again, but it CAN be fixed by an operator editing config, and nothing tells
	// us when. So it is still probed, just not at the relay loop's own cadence:
	// l2SubscribeInterval is 4s, and re-offering a queued packet at that rate turns
	// one bad config line into ~21,600 attestor calls and log lines a day, each one
	// looking like an ordinary transient RPC failure.
	//
	// This changes only HOW OFTEN the source is asked. It does not drop a packet
	// and does not stop the module, both of which would be decisions about what
	// chain.Permanent means for every adapter rather than about this cost.
	sourceProbeAt time.Time
	sourceBackoff time.Duration

	// spendProbeAt is when the destination may be sent to again after an operator
	// spending cap refused a transaction, and spendBackoff is the interval that
	// produced it. Both zero while the caps allow sending. Guarded by batchMu. See
	// spend_hold.go.
	spendProbeAt time.Time
	spendBackoff time.Duration

	// updateProbeAt is when a client update may be built again after the
	// destination refused one deterministically, and updateBackoff is the
	// interval that produced it. Both zero while updates land. Guarded by
	// batchMu. See update_hold.go.
	updateProbeAt time.Time
	updateBackoff time.Duration

	// passRelayable is the relayable source height the last relayLocked pass
	// read, zero when it stopped before reading one. A stalled flush pass says
	// with it which of the acknowledgements it did not reach are still above the
	// frontier (noteAcksNotReachedLocked). Guarded by batchMu.
	passRelayable uint64

	// clientInactive is set while the destination's light client refuses every
	// message (frozen, or on Cosmos otherwise not Active); clientProbeAt and
	// clientBackoff space the re-checks the same way the source hold does. All
	// three are guarded by batchMu. See client_hold.go.
	//
	// clientHold mirrors the hold for Status, which runs on another goroutine and
	// must not wait on batchMu behind a batch that is proving.
	clientInactive bool
	clientProbeAt  time.Time
	clientBackoff  time.Duration
	clientHold     atomic.Pointer[string]

	// recvPaused is set while the destination's router reads paused: receives
	// wait, everything else is relayed. recvPauseReadFailing remembers that the
	// last read of the pause failed, so a run of failures logs once. Both are
	// guarded by batchMu. See pause_hold.go.
	//
	// recvPauseHold mirrors the hold for Status, as clientHold does.
	recvPaused           bool
	recvPauseReadFailing bool
	recvPauseHold        atomic.Pointer[string]

	// batchMu serializes handleBatch.
	//
	// It has two callers now, not one: the Subscribe callback and the flush loop,
	// on separate goroutines. Without it they can build and submit a client update
	// at the same time, and relay the same packet twice -- the flush enumerates
	// outstanding commitments, which includes packets the scan is delivering at
	// that moment. The lock is held across the whole batch, proving included,
	// because that is the work that must not overlap; a flush waiting on a live
	// batch is the intended outcome.
	//
	// It is NOT m.mu: that one guards lastHeight and is taken inside the batch.
	batchMu sync.Mutex

	// lastWait is the last "not yet relayable" state logged, so a wait that is not
	// progressing prints once instead of once per flush. Guarded by batchMu --
	// handleBatch is its only reader and writer.
	lastWait waitLogState
}

// waitLogState is the identity of a wait: an identical value means nothing changed
// since the last line, so there is nothing new to tell the operator.
//
// description carries the per-packet detail (type, sequence, height, age), so a
// packet whose reported age advances re-logs even while the frontier is static —
// which is the case the age was added to expose.
type waitLogState struct {
	packets     int
	relayable   uint64
	description string
	logged      bool
}

// NewModule wires a relay path. name is a human label for logs; clientID is the
// destination client this path advances. Optional timeout-recovery behavior is
// added via WithTimeoutScanner / WithPacketTracker.
func NewModule(name, clientID string, src chain.Source, dst chain.Destination, builder chain.Builder, opts ...Option) *Module {
	m := &Module{
		name: name, clientID: clientID, src: src, dst: dst, builder: builder,
		waits:       newWaitTracker(),
		beats:       newHeartbeats(),
		maintenance: newMaintenanceGate(),
	}
	for _, opt := range opts {
		opt(m)
	}
	return m
}

// Run drives the path until ctx is cancelled: it subscribes to source packet
// events (the adapter owns gap recovery) and runs a background refresh routine
// that keeps the destination client from expiring.
func (m *Module) Run(ctx context.Context) error {
	m.checkClientAtStartup(ctx)

	runCtx, cancel := context.WithCancel(ctx)
	workers := workergroup.New()
	subscribeErr := make(chan error, 1)

	workers.Go(workerSubscriber, func() {
		subscribeErr <- m.src.Subscribe(runCtx, m.handleBatch)
	})
	workers.Go(workerRefresh, func() { m.refreshLoop(runCtx) })
	if m.scan != nil {
		workers.Go(workerTimeoutScan, func() { m.scanLoop(runCtx) })
	}
	if m.periodicUpdate != nil {
		workers.Go(workerPeriodicUpdate, func() { m.periodicUpdateLoop(runCtx) })
	}
	if m.overdueAcks != nil {
		workers.Go("ack-watch", func() { m.ackWatchLoop(runCtx) })
	}
	if lister, ok := m.src.(chain.PacketLister); ok && m.flushInterval > 0 {
		workers.Go("packet-flush", func() { m.flushLoop(runCtx, lister) })
	}

	var runErr error
	select {
	case <-ctx.Done():
		runErr = ctx.Err()
	case err := <-subscribeErr:
		runErr = err
	case err := <-workers.Failed():
		// A worker panicked and has stopped. Stop the rest rather than run on
		// without it: a path with no flush loop or no refresh loop looks alive.
		runErr = err
	}
	cancel()

	running := workers.Drain(workergroup.ShutdownDrainTimeout)
	// A panic may also arrive while the others are stopping, so it is read again
	// after the drain, once every worker that will report has.
	var panicked error
	if errors.Is(runErr, workergroup.ErrWorkerPanicked) {
		panicked = runErr
	} else {
		select {
		case panicked = <-workers.Failed():
		default:
		}
	}
	if len(running) > 0 {
		stuck := fmt.Errorf("relay %s: shutdown drain timed out after %s; workers still running: %v", m.name, workergroup.ShutdownDrainTimeout, running)
		// A panic is the usual reason a worker cannot stop: it left a mutex
		// locked. Report the cause together with the symptom.
		if panicked != nil {
			return errors.Join(fmt.Errorf("relay %s: %w", m.name, panicked), stuck)
		}
		return stuck
	}
	if panicked != nil {
		return fmt.Errorf("relay %s: %w", m.name, panicked)
	}

	// On SIGTERM the select above takes ctx.Done() and never reads subscribeErr,
	// so whatever Subscribe returned was dropped -- including a report that one of
	// its own goroutines never stopped. The drain has just waited for that worker,
	// so its value is in the buffered channel now; prefer it over a bare
	// cancellation, which the normalisation below would turn into a clean exit.
	if isShutdownCancellation(runErr) {
		select {
		case err := <-subscribeErr:
			if err != nil && !isShutdownCancellation(err) {
				runErr = err
			}
		default:
		}
	}

	if runErr != nil {
		if ctx.Err() != nil && isShutdownCancellation(runErr) {
			return nil
		}
		return fmt.Errorf("relay %s: subscribe: %w", m.name, runErr)
	}
	return nil
}

// isShutdownCancellation reports whether err is the ordinary "we asked it to
// stop" signal, as opposed to something that went wrong while stopping.
func isShutdownCancellation(err error) bool {
	return err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// scanLoop periodically runs the timeout-recovery sweep so packets that were
// recv-relayed but never delivered are refunded on the source chain before the
// pending set grows unbounded. It is a no-op path when no scanner is configured
// (Run does not start it in that case).
func (m *Module) scanLoop(ctx context.Context) {
	ticker := time.NewTicker(m.scanInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if ctx.Err() != nil { // select may pick the tick even when ctx is done
				return
			}
			m.scan(ctx)
			// After the sweep, not before: the beat means "a pass finished", and a
			// sweep that hangs must not look like one that ran.
			m.beats.record(workerTimeoutScan, "")
		}
	}
}

// flushLoop is the enumeration backstop: it asks the source which packets are
// still outstanding and relays the ones the destination has not settled.
//
// Unlike scanLoop it does not run on the first tick alone -- it runs one pass
// IMMEDIATELY. The situation it exists for (a fresh process with no cursor, on a
// path with an old unrelayed packet) is at its worst at startup, and waiting a
// full interval before the first query is waiting exactly where the block scan
// is already blind.
func (m *Module) flushLoop(ctx context.Context, lister chain.PacketLister) {
	m.flushOnce(ctx, lister)
	ticker := time.NewTicker(m.flushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if ctx.Err() != nil { // select may pick the tick even when ctx is done
				return
			}
			m.flushOnce(ctx, lister)
		}
	}
}

// flushOnce runs one enumeration pass.
//
// The requeue list handleBatch returns is deliberately DISCARDED. The query is
// the source of truth here: anything still outstanding is found again by the
// next pass, so keeping a second pending buffer beside the subscriber's would
// duplicate state and give a packet two independent retry clocks.
func (m *Module) flushOnce(ctx context.Context, lister chain.PacketLister) {
	// Before the enumeration and whatever it returns: a dropped packet that
	// settled is no longer listed, so no later step would see it again.
	m.reconcileDropped(ctx)
	// Before the enumeration too: a path with nothing outstanding sends no batch,
	// and only a read lifts a receive hold (pause_hold.go).
	m.recheckRecvPause(ctx)

	candidates, err := lister.UnrelayedPackets(ctx)
	if err != nil {
		log.Printf("WARN [%s Relay] packet flush: %v", m.name, err)
		// A failed pass beats too, which is heartbeats.record's stated contract.
		// Reported by @DongLieu: this loop recorded nothing at all, so `relayer
		// status` omitted it entirely -- and it is the ENUMERATION backstop, the
		// one that finds packets a lost cursor or an outage hid from the block
		// scan. An operator asking "is anything still looking for my old packet"
		// got no answer at all, which reads as a loop that never started.
		m.beats.record(workerPacketFlush, "enumeration failed: "+err.Error())
		return
	}
	if len(candidates) == 0 {
		m.beats.record(workerPacketFlush, "nothing outstanding")
		return
	}
	// Before the receipt queries below, which cost one RPC per packet: a junk
	// send is never relayed, so its commitment stays outstanding and every pass
	// lists it again.
	allowed := m.keepAllowed(candidates, "packet flush")
	if len(allowed) == 0 {
		m.beats.record(workerPacketFlush, strconv.Itoa(len(candidates))+" outstanding, all outside allowed_ports")
		return
	}
	candidates = allowed
	// Filter once outside the lock. This is the bulk of the work after downtime
	// -- one receipt query per outstanding commitment -- and holding batchMu
	// across all of it would stall the live relay path for the whole pass.
	unsettled := m.dropSettled(ctx, candidates)
	if len(unsettled) == 0 {
		m.beats.record(workerPacketFlush, strconv.Itoa(len(candidates))+" outstanding, all already settled")
		return
	}
	// A packet dropped after a permanent failure is still outstanding, so the
	// enumeration returns it on every pass. Leave it out until its backoff
	// expires, or this pass re-proves and re-submits what already failed. Here,
	// before the batches are cut, so a held packet does not take a batch's slot;
	// each batch asks the ledger again under the lock.
	unsettled, held := m.dropHeld(unsettled)
	if len(unsettled) == 0 {
		m.beats.record(workerPacketFlush, strconv.Itoa(len(candidates))+" outstanding, "+strconv.Itoa(held)+" held after a permanent failure")
		return
	}
	m.flushBatches(ctx, len(candidates), held, unsettled)
}

// flushBatches relays what a flush pass found, flushBatchSize packets at a time.
//
// One submission for the whole pass was #606 P1-5. After an outage a pass lists
// up to 200 sends and 200 acknowledgements, and relayLocked turns whatever it is
// handed into ONE destination transaction: on an EVM destination a multicall the
// size of the backlog, at a gas limit that does not grow with it
// (ETH_MULTICALL_GAS_LIMIT), with every proof built while batchMu kept the live
// path waiting. The live batch builder never sends more than batch_size packets
// at once (services/batch.go), so the flush now sends the transactions the live
// path would have sent.
//
// Each batch takes batchMu on its own, so the live path gets in between batches
// of a long pass instead of after all of them.
//
// A batch that stalls ends the pass (relayLocked says when): a hold, the source
// frontier or the client update failing, or a transaction the destination did
// not take. The next batch would meet the same thing, after a failed submission
// with a client update and proofs of its own. The next pass finds the rest.
//
// Nothing about one packet stops the pass. A packet that keeps failing to prove
// is re-queued every pass -- an acknowledgement whose proof never comes, for
// good -- and stopping on a batch made only of such packets held back every
// packet behind it for as long as they stayed stuck. Found in review.
//
// The cost of the split: each batch may build its own client update, because
// relayLocked targets the source's relayable height at the moment it runs, and
// the source moves on between batches. The live batch builder already pays the
// same for a backlog it queued.
//
// held is what flushOnce already left out for the drop ledger, so the pass's
// heartbeat still says so when nothing else was relayed.
func (m *Module) flushBatches(ctx context.Context, outstanding, held int, unsettled []chain.Event) {
	size := m.flushBatchSize
	if size <= 0 {
		size = services.DefaultBatchSize
	}
	total := (len(unsettled) + size - 1) / size
	offered := 0
	for n, start := 1, 0; start < len(unsettled); n, start = n+1, start+size {
		// Before the receipt checks: on a cancelled context each one fails and
		// logs that its packet is relayed anyway, once per packet left.
		if ctx.Err() != nil {
			return
		}
		batch := unsettled[start:min(start+size, len(unsettled))]
		sent, heldLate, stalled := m.flushBatch(ctx, batch, unsettled[start+len(batch):], n, total)
		offered += sent
		held += heldLate
		if stalled {
			// A shutdown that landed inside the batch stalls it too, but there is
			// no next pass in this process to leave anything for.
			if ctx.Err() != nil {
				return
			}
			if rest := len(unsettled) - start - len(batch); rest > 0 {
				log.Printf("[%s Relay] packet flush: batch %d of %d stalled; leaving the other %d packet(s) for the next pass",
					m.name, n, total, rest)
				m.beats.record(workerPacketFlush, fmt.Sprintf("batch %d of %d stalled; %d left for the next pass", n, total, rest))
			}
			return
		}
	}
	if offered > 0 {
		return
	}
	if held > 0 {
		m.beats.record(workerPacketFlush, strconv.Itoa(outstanding)+" outstanding, "+strconv.Itoa(held)+" held after a permanent failure")
		return
	}
	m.beats.record(workerPacketFlush, strconv.Itoa(outstanding)+" outstanding, settled while this pass ran")
}

// flushBatch relays one batch of a flush pass under batchMu. It reports how many
// packets it handed to relayLocked, how many the drop ledger held back, and
// whether the batch stalled (see relayLocked).
//
// rest is what the pass listed behind this batch. When the batch stalls, the
// pass stops there, and their acknowledgements are noted before the lock is
// let go: a live pass that takes it next then writes over these notes, never
// the other way round (noteAcksNotReachedLocked).
func (m *Module) flushBatch(ctx context.Context, batch, rest []chain.Event, n, total int) (sent, held int, stalled bool) {
	m.batchMu.Lock()
	defer m.batchMu.Unlock()
	// Re-check under the lock. The filter in flushOnce is an optimisation and
	// carries no guarantee: a live subscription batch can relay any of these
	// between that check and this point, and the flush would then submit a
	// duplicate receive -- an on-chain revert and wasted gas, and one that can
	// poison a batch carrying other packets with it. The drop ledger is asked
	// again for the same reason: the live path may have dropped one since.
	batch = m.dropSettled(ctx, batch)
	batch, held = m.dropHeld(batch)
	if len(batch) == 0 {
		return 0, held, false
	}
	of := ""
	if total > 1 {
		of = fmt.Sprintf(" (batch %d of %d)", n, total)
	}
	// Worth a line every time. A flush that finds work means the block scan
	// missed it, which is the condition an operator wants to know about even
	// though the packet is now being relayed.
	//
	// Info, not a warning: the enumeration lists every outstanding commitment, so
	// it also returns packets the live path already holds while it waits for the
	// source to become provable. On an Ethereum source that wait outlasts the flush
	// interval, so this fires on an ordinary transfer -- seen in the local devnet
	// run, three packets the subscriber had logged a minute earlier.
	log.Printf("[%s Relay] packet flush found %d packet(s) the scan did not%s: %s",
		m.name, len(batch), of, describeEvents(batch))
	m.beats.record(workerPacketFlush, "relaying "+strconv.Itoa(len(batch))+" the scan did not find"+of)
	// The re-queue list is discarded, as flushOnce explains: the next pass lists
	// whatever is still outstanding.
	_, stalled = m.relayLocked(ctx, batch, false) // keepAllowed in flushOnce already filtered them
	if stalled && ctx.Err() == nil {
		m.noteAcksNotReachedLocked(rest, m.passRelayable)
	}
	return len(batch), held, stalled
}

// dropSettled removes candidates the destination has already delivered. An
// outstanding source commitment only says the packet was never acknowledged
// BACK -- the destination may hold a receipt already, with the ack still in
// flight. Relaying those would re-prove and re-submit the same packets every
// pass for as long as the ack takes.
//
// A receipt query that fails KEEPS the packet: dropping on an RPC error would
// silently skip exactly the packet this loop exists to find, and a duplicate
// receive costs gas where a missed packet costs the user their funds.
//
// This is NOT a guarantee on its own -- handleBatch does not re-check receipts.
// flushOnce calls it a second time under batchMu, and that call is what makes
// the decision hold until submission.
func (m *Module) dropSettled(ctx context.Context, candidates []chain.Event) []chain.Event {
	unsettled := make([]chain.Event, 0, len(candidates))
	for _, e := range candidates {
		settled, err := m.packetSettled(ctx, e)
		if err != nil {
			log.Printf("WARN [%s Relay] packet flush: settlement check for %s seq=%d: %v; relaying anyway",
				m.name, e.Type, e.Sequence, err)
			unsettled = append(unsettled, e)
			continue
		}
		if !settled {
			unsettled = append(unsettled, e)
			continue
		}
		m.clearDrop(e.Type, e.Raw)
		m.noteAckSettled(e)
	}
	return unsettled
}

// packetSettled asks the destination the question that fits the event's type.
//
// A destination that implements chain.SettlementChecker answers for every type;
// one that does not can only answer the receive question, and an
// acknowledgement or timeout it is handed is left unsettled -- relayed, and
// answered on chain with a no-op -- rather than judged by a receipt that lives
// on the other chain and would say "not delivered" forever.
func (m *Module) packetSettled(ctx context.Context, e chain.Event) (bool, error) {
	if checker, ok := m.dst.(chain.SettlementChecker); ok {
		return checker.PacketSettled(ctx, e)
	}
	if e.Type != chain.SendPacket {
		return false, nil
	}
	return m.dst.HasPacketReceipt(ctx, e.Raw)
}

// describeEvents names the packets in a flush line, capped like the waiting log
// so a large backlog does not produce a log line of hundreds of entries.
func describeEvents(events []chain.Event) string {
	return joinCapped(len(events), func(i int) string {
		e := events[i]
		return fmt.Sprintf("%s seq=%d h=%d", e.Type, e.Sequence, e.Height)
	})
}

// nextPeriodicUpdateBackoff advances the exponential failure backoff: the first
// failure waits periodicUpdateBackoffMin, each subsequent failure doubles up to
// periodicUpdateBackoffMax. current == 0 means "no prior failure".
func nextPeriodicUpdateBackoff(current time.Duration) time.Duration {
	if current == 0 {
		return periodicUpdateBackoffMin
	}
	return min(current*2, periodicUpdateBackoffMax)
}

// forcedRotationPollInterval waits for a new source block without spending the
// rotation's safety margin on transaction-failure backoff. This path has not
// generated a proof or submitted a transaction. For short trusting periods the
// rotation interval is at most 3/4 of the period, so interval/12 uses at most
// 1/4 of its safety margin. The one-second ceiling keeps repeated caught-up
// results cheap to retry even when the snapshot is already near expiry.
func forcedRotationPollInterval(interval time.Duration) time.Duration {
	return min(time.Second, max(time.Nanosecond, interval/12))
}

// periodicUpdateLoop runs the fixed-cadence forced client update (e.g. the
// pinned-set rotation). It fires on periodicUpdateInterval on success and on an
// exponential backoff (periodicUpdateBackoffMin→Max) after a failure, so a
// transient failure of the infrequent update is retried promptly rather than
// waiting a full interval. A caught-up source is polled separately: no proof or
// transaction failed, and the pinned snapshot still needs its rotation.
//
// A run the client no longer needs is skipped: the expiry refresh rotates the
// same snapshot, and a rotation it finished counts as this update's own
// (#643, maintenance.go).
func (m *Module) periodicUpdateLoop(ctx context.Context) {
	// The first fire uses the on-chain-freshness-derived initial delay (0 = due
	// now); every fire after that uses the full interval (a success resets the
	// on-chain timestamp to now), the failure backoff, or -- after a skipped run
	// -- what is left of the interval since the expiry refresh's rotation.
	timer := time.NewTimer(m.periodicUpdateInitialDelay)
	defer timer.Stop()
	var backoff time.Duration // 0 = healthy; grows on consecutive failures
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			// select picks a ready case at random, so the timer branch can win even
			// when ctx is already done — re-check so shutdown never starts a rotation
			// tx (the wired RotatePinnedSet does not yet honor ctx itself).
			if ctx.Err() != nil {
				return
			}
			// A frozen client reverts the rotation too; wait it out at the
			// failure ceiling rather than paying for a revert each backoff step.
			if m.clientStillHeld(ctx) {
				next := min(periodicUpdateBackoffMax, m.periodicUpdateInterval)
				m.beats.record(workerPeriodicUpdate, "held: destination client not active; next in "+next.String())
				timer.Reset(next)
				continue
			}
			// The expiry refresh rotates the same snapshot, so this run waits for
			// one in flight and then asks whether it is still owed (maintenance.go).
			leave, ok := m.enterMaintenance(ctx, workerPeriodicUpdate, "periodic update", m.periodicPatience)
			if !ok {
				return
			}
			next := m.periodicUpdateInterval
			notDueFor, held, err := m.runPeriodicUpdate(ctx, leave)
			switch {
			case held:
				// The hold owns the cadence from here, exactly as on the held branch
				// above, instead of a backoff that keeps paying for reverts. Armed
				// by a refusal of this run, or by the refresh this run waited out.
				backoff = 0
				next = min(periodicUpdateBackoffMax, m.periodicUpdateInterval)
				m.beats.record(workerPeriodicUpdate, "held: destination client not active; next in "+next.String())
				timer.Reset(next)
				continue
			case notDueFor > 0:
				// Not a failure and not a run: whatever backoff was building belonged
				// to a rotation that has since landed by another route.
				backoff = 0
				next = notDueFor
				log.Printf("[%s UpdateClient] periodic update skipped: the expiry refresh rotated the client since this run was scheduled; next in %s",
					m.name, next.Round(time.Second))
				m.beats.record(workerPeriodicUpdate, "skipped: the expiry refresh rotated the client; next in "+next.Round(time.Second).String())
				timer.Reset(next)
				continue
			case err == nil:
				backoff = 0 // success resets the backoff
			case errors.Is(err, services.ErrForcedRotationNotReady):
				backoff = 0
				next = forcedRotationPollInterval(m.periodicUpdateInterval)
				log.Printf("[%s UpdateClient] waiting for a new source block to rotate the pinned set; retrying after %s", m.name, next)
			default:
				// Exponential backoff on repeated failure (1m→15m) so a persistently
				// failing client-update tx does not resubmit every interval and drain
				// the signer's gas (the legacy routineBackoff). Never slower than the
				// normal cadence (guards a configuration with a shorter interval).
				backoff = nextPeriodicUpdateBackoff(backoff)
				log.Printf("WARN [%s UpdateClient] periodic update: %v; retrying after %s", m.name, err, backoff)
				next = min(backoff, m.periodicUpdateInterval)
			}
			m.beats.record(workerPeriodicUpdate, "next in "+next.String())
			timer.Reset(next)
		}
	}
}

// settleDelivered closes out packets the destination accepted.
//
// It clears each one's wait entry — the packet landed, so any age recorded for
// it must not be reported again (nor inflate a later packet that reuses the same
// sequence after a client re-creation).
//
// It also removes each delivered SendPacket from the pending tracker: once
// received on the destination it can no longer time out, so leaving it in the
// tracker only bloats it and makes the timeout scanner keep querying a receipt
// it will always find. Only paths that supply an untracker
// (cosmos->eth) do this; eth->cosmos removes via its source's terminal
// EthAck/EthTimeout instead.
func (m *Module) settleDelivered(packets []chain.RelayPacket) {
	for _, p := range packets {
		m.waits.clearPacket(p)
		m.clearDrop(p.Type, p.Packet)
		// A delivered receive is the moment the acknowledgement becomes owed, and
		// a relayed acknowledgement is the moment the debt closes. Recording it
		// here rather than where the event was observed is deliberate: an ack is
		// owed because WE delivered the packet, not because we saw it sent.
		switch {
		case p.Type == chain.SendPacket:
			m.handOverDeliveredSend(p)
		case p.Type == chain.AckPacket && m.ackSettled != nil:
			m.ackSettled(p.Packet)
		}
	}
}

// handOverDeliveredSend moves one delivered receive from the timeout obligation
// to the acknowledgement obligation, in the order that leaves a durable record
// of it at every instant.
//
// The owed-ack record is written FIRST, and the pending record is removed only
// once that write is confirmed on disk. The other order -- which this took until
// a review caught it -- has a window where NEITHER durable record exists: the
// timeout obligation is already deleted, the owed-ack record was never written,
// and the receive is committed on the destination, so the packet can no longer
// time out and nothing durable remains from which the missing acknowledgement
// could be noticed. A crash between the two calls produces that state even when
// both writes would have succeeded, so handling the write failure alone is not
// enough -- the ORDER is the fix.
//
// When the write does fail the pending record is KEPT. It is then slightly wrong
// -- the packet cannot time out any more -- but wrong in the recoverable
// direction: the timeout scanner checks for a receipt before acting on it, finds
// one, and removes the record itself. A packet in neither ledger has no such
// path back.
//
// The ledger behind ackDue is SHARED between the two modules on purpose: the
// acknowledgement that settles this debt is relayed by the other one, and only a
// shared ledger lets that settlement cancel a record still queued here. See
// services/ackdue.go.
func (m *Module) handOverDeliveredSend(p chain.RelayPacket) {
	if m.ackDue == nil {
		// No acknowledgement ledger on this path -- a destination with no return
		// leg -- so there is no second obligation to hand this to, and nothing to
		// wait for before releasing the first.
		if m.untrack != nil {
			m.untrack(p.Packet)
		}
		return
	}
	if !m.ackDue(p.Packet) {
		log.Printf("ERROR [%s Relay] ATTENTION: could not durably record the owed acknowledgement for seq=%d; "+
			"keeping the pending record so the packet stays recoverable, and queued for retry",
			m.name, p.Sequence)
		return
	}
	if m.untrack != nil {
		m.untrack(p.Packet)
	}
}

// ackWatchLoop names acknowledgements still owed past the threshold. It reports
// rather than acts: an overdue ack is not automatically recoverable -- the
// packet has a receipt on the destination, so it can never be timed out either
// -- and the operator needs the sequence before anything else can be decided.
func (m *Module) ackWatchLoop(ctx context.Context) {
	ticker := time.NewTicker(m.ackWatchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if ctx.Err() != nil { // select may pick the tick even when ctx is done
				return
			}
			m.reportOverdueAcks(m.overdueAcks(m.ackOverdueAfter))
		}
	}
}

// overdueAckStages is the order the overdue report is written in and what it
// says of each stage. The acknowledgement nobody observed comes first: it is
// the one no other line in the log is about.
var overdueAckStages = []struct {
	stage services.AckStage
	owed  string // what the record is
	what  string // what this relayer knows of the acknowledgement
}{
	{services.AckNotObserved, "owed", ", not observed by this relayer since it started"},
	{services.AckRelayFailing, "owed", ", observed but failing to relay"},
	{services.AckHeld, "owed", ", observed and held back by this relayer (a hold on the path, or its packet filter)"},
	{services.AckAwaitingHeight, "owed", ", observed and waiting for a relayable source height"},
	{services.AckAwaitingClient, "owed", ", observed and waiting for the destination client to cover its height"},
	{services.AckSeen, "owed", ", observed and not relayed yet"},
	{services.AckSettledNotCleared, "recorded as owed", ", already settled on chain (the record is still open)"},
}

// reportOverdueAcks writes one line per stage that has an overdue
// acknowledgement in it.
//
// Every overdue acknowledgement is still reported, whatever its stage: the age
// is the alert. What changed is that the line no longer claims one cause for
// all of them. It said "never seen" of an acknowledgement that was sitting in
// this relayer's own waiting queue until its source height finalized -- which
// outlasts the threshold on an ordinary transfer from an Ethereum source -- and
// that sent an operator looking for a lost event that was not lost (#643).
//
// A stage with no row above is still reported, on a line that claims nothing
// about it: a stage added later must not drop debts out of the alert.
func (m *Module) reportOverdueAcks(overdue []services.OverdueAck) {
	described := make([]bool, len(overdue))
	for _, group := range overdueAckStages {
		var names []string
		for i, ack := range overdue {
			if ack.Stage == group.stage {
				names = append(names, ack.Name)
				described[i] = true
			}
		}
		m.logOverdueAcks(names, group.owed, group.what)
	}
	var rest []string
	for i, ack := range overdue {
		if !described[i] {
			rest = append(rest, ack.Name)
		}
	}
	m.logOverdueAcks(rest, "owed", "")
}

func (m *Module) logOverdueAcks(names []string, owed, what string) {
	if len(names) == 0 {
		return
	}
	log.Printf("WARN [%s Relay] %d acknowledgement(s) %s for more than %s%s: %s",
		m.name, len(names), owed, m.ackOverdueAfter, what,
		joinCapped(len(names), func(i int) string { return names[i] }))
}

// allIndices returns [0, n) — every position in a batch (whole-batch re-queue).
func allIndices(n int) []int {
	idx := make([]int, n)
	for i := range idx {
		idx[i] = i
	}
	return idx
}

// updateClientTo advances the destination client so it covers source height,
// honoring the append-only invariant. It is safe to call from multiple
// goroutines.
// MaxClientUpdateHops re-exports the ceiling so `update-client --max-hops` can
// default to it without cmd reaching into chain for a number. The definition is
// chain.MaxClientUpdateHops -- there is one, and services/client.go's periodic
// refresh climb uses the same one.
const MaxClientUpdateHops = chain.MaxClientUpdateHops

// updateClientTo advances the destination client to height, climbing through
// intermediate updates when one is not enough.
//
// Validator churn can outrun the trust-overlap requirement: when too much of the
// set has rotated since the trusted height, an update straight to the live head
// cannot be verified at all, and the only way across is a chain of updates that
// each overlap the last.
//
// Two climbers already existed: the manual `update-client` command, and the
// periodic pinned-set refresh (services.Worker.RefreshCosmosClient, reached from
// periodicUpdateLoop through Services.RotatePinnedSet). What had none were the
// engine's own paths -- refreshLoop and the packet-driven batch update -- so a
// client that drifted past the threshold stayed stuck there until the rotation
// cadence or a person happened to cross the gap for it, while refreshLoop
// retried and failed every cycle underneath.
//
// The climb is bounded and each step is logged with its number, because linear
// cost with no ceiling is how a fix becomes an outage.
func (m *Module) updateClientTo(ctx context.Context, height uint64) error {
	return m.updateClient(ctx, height, false)
}

// refreshClientTo is updateClientTo for the expiry-driven refresh: every step
// is built with BuildRotation when the builder has one, so the update moves the
// snapshot the destination measures expiry from rather than only its latest
// height (see chain.RotatingBuilder). Packet-driven updates stay on Build --
// forcing the heavy path there would pay for a rotation on every batch.
func (m *Module) refreshClientTo(ctx context.Context, height uint64) error {
	return m.updateClient(ctx, height, true)
}

func (m *Module) updateClient(ctx context.Context, height uint64, forceRotation bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	for hop := 0; ; hop++ {
		if hop >= MaxClientUpdateHops {
			return fmt.Errorf(
				"relay %s: client still short of height %d after %d hop(s); the trust overlap has not been re-established",
				m.name, height, hop)
		}
		again, err := m.updateClientStepLocked(ctx, height, forceRotation)
		if err != nil || !again {
			return err
		}
		log.Printf("[%s Relay] client update hop %d landed at %d, short of %d; climbing again",
			m.name, hop, m.lastHeight, height)
	}
}

// updateClientStepLocked performs one update and reports whether another is
// needed. The caller holds m.mu.
//
// again is true ONLY when the builder said it took a hop AND the client actually
// moved. Both halves matter: without the first, an adapter that simply cannot
// prove as far as asked would be climbed at forever; without the second, a hop
// that installs nothing would loop without progress.
//
// A forced step owes a rotation, not a height. "Already covered" is therefore
// never success for it: a packet update can have brought the client to the
// source head while leaving the pinned snapshot -- and so the expiry -- exactly
// where it was. It goes to BuildRotation anyway, and a result that installs
// nothing comes back as services.ErrForcedRotationNotReady, so the refresh
// retries instead of reporting a refresh that did not happen.
func (m *Module) updateClientStepLocked(ctx context.Context, height uint64, forceRotation bool) (again bool, err error) {
	_, rotating := m.builder.(chain.RotatingBuilder)
	owesRotation := forceRotation && rotating
	if height <= m.lastHeight && !owesRotation {
		return false, nil // already covered — nothing to prove
	}

	header, err := m.src.QueryHeader(ctx, height)
	if err != nil {
		return false, fmt.Errorf("query header at %d: %w", height, err)
	}
	update, err := m.buildUpdate(ctx, header, forceRotation)
	if err != nil {
		return false, fmt.Errorf("build client update: %w", err)
	}
	// An empty payload list means "client already current"; the builder still reports
	// its current height, so learn it (seeding lastHeight from on-chain reality)
	// without submitting a tx. This keeps the provability guard correct across a
	// restart, where the client may already cover incoming packets and every
	// Build would otherwise report a no-op the module could not learn from.
	if len(update.Payloads) == 0 {
		if update.Height > m.lastHeight {
			m.lastHeight = update.Height
		}
		m.recordClientUpdate(update)
		if owesRotation {
			return false, rotationNotLanded(update.Height)
		}
		return false, nil
	}
	// A stale update (at or below what we already trust) is skipped without a tx.
	// This is also the anti-spin guard for the climb: a hop that installs nothing
	// ends the loop instead of repeating.
	if update.Height <= m.lastHeight {
		if owesRotation {
			return false, rotationNotLanded(update.Height)
		}
		return false, nil
	}

	if err := m.dst.UpdateClient(ctx, m.clientID, update); err != nil {
		return false, fmt.Errorf("submit client update at %d: %w", update.Height, err)
	}
	m.lastHeight = update.Height
	m.recordClientUpdate(update)
	return update.IsHop, nil
}

// rotationNotLanded reports a forced step that submitted nothing: the rotation
// is still owed, and only a new source block can carry it.
func rotationNotLanded(height uint64) error {
	return fmt.Errorf("rotation build at %d installs nothing: %w", height, services.ErrForcedRotationNotReady)
}

// buildUpdate picks the build the caller needs. forceRotation falls back to
// Build for a builder with no snapshot to rotate, whose plain update already
// moves its expiry.
func (m *Module) buildUpdate(ctx context.Context, header []byte, forceRotation bool) (chain.ClientUpdate, error) {
	if forceRotation {
		if rb, ok := m.builder.(chain.RotatingBuilder); ok {
			return rb.BuildRotation(ctx, header)
		}
	}
	return m.builder.Build(ctx, header)
}

func (m *Module) recordClientUpdate(update chain.ClientUpdate) {
	if m.observeClientUpdate != nil && !update.TrustedAt.IsZero() {
		m.observeClientUpdate(update.TrustedAt)
	}
}
