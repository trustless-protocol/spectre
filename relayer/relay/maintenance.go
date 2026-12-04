package relay

import (
	"context"
	"log"
	"sync"
	"time"

	"relayer/chain"
)

// maintenanceGate is held by whichever scheduler is refreshing the destination
// client: the expiry refresh (refreshLoop) or the periodic update
// (periodicUpdateLoop). One Module drives one client, so one gate per Module is
// one gate per client.
//
// The two schedulers reach the client by different paths. The expiry refresh
// goes through updateClient, under m.mu. The periodic update is a callback the
// composition root supplies, and it takes no lock of this package. They come
// due together whenever the rotation interval is derived rather than
// configured -- a trusting period short enough that the period less its margin
// is under the configured interval (deriveCosmosRefreshInterval) -- because
// that interval ends at exactly the instant the expiry refresh starts. Each
// then read the same stale snapshot, and each paid for a proof and a rotation of
// a client the other was already rotating (#643).
//
// Serializing the two sends would not be enough: the second scheduler would
// still rotate, only later. So the gate is held from BEFORE the freshness check
// to after the update, and each scheduler checks again once it holds the gate:
//
//   - the expiry refresh re-reads the client's expiry on chain, the read it
//     already decides by;
//   - the periodic update asks the gate when this module last finished a
//     refresh of the client (refreshedAt), on the host's monotonic clock.
//
// The periodic update does NOT compare the snapshot's chain timestamp with this
// host's clock. Its timer never depended on the two agreeing, and a check that
// did would let a clock running behind the chain push a rotation past the
// client's expiry. Nor does it compare two chain reads: the expiry refresh
// usually lands a little BEFORE the periodic timer fires, so both reads would
// see the same, already fresh, snapshot. The cost of the record is that it only
// knows this module's refreshes: another relayer's rotation still costs this
// one a rotation of its own, as it did before.
//
// The wait is bounded (enterMaintenance), so the gate is a one-slot channel and
// not a mutex: a waiter can leave on shutdown and when its patience runs out.
//
// It is NOT m.mu. That one also serializes the packet-driven update, and a
// batch does not wait behind the periodic update today. Lock order where they
// meet is gate first, then m.mu or batchMu (the expiry refresh, and the client
// hold it may arm); nothing takes the gate while holding either.
type maintenanceGate struct {
	slot chan struct{}

	mu sync.Mutex
	// hold numbers the acquisitions, so a waiter can name the hold it waited for.
	hold uint64
	// givenUp is the hold a waiter stopped waiting for; zero for none. While that
	// hold lasts, a scheduler that finds the gate taken goes ahead at once:
	// waiting out its patience again on every retry would spend, retry after
	// retry, the trust the wait was sized to leave.
	givenUp uint64
	// refreshedAt is when a scheduler last finished refreshing the client.
	refreshedAt time.Time
}

// maintenanceWaitMax bounds the wait at the gate whatever the client reports.
// The expiry refresh holds the gate only inside its margin, which is at most
// services.DEFAULT_REFRESH_SAFETY_MARGIN (an hour), so where the two schedulers
// meet half of the trust left is already under half an hour. The cap is for a
// destination that reports a far expiry or none.
const maintenanceWaitMax = 30 * time.Minute

func newMaintenanceGate() *maintenanceGate {
	return &maintenanceGate{slot: make(chan struct{}, 1)}
}

func (g *maintenanceGate) tryAcquire() bool {
	select {
	case g.slot <- struct{}{}:
		g.taken()
		return true
	default:
		return false
	}
}

// acquire waits for the gate, for at most patience. False means the gate is not
// held: ctx ended, or the wait ran out. The caller tells the two apart by ctx.
func (g *maintenanceGate) acquire(ctx context.Context, patience time.Duration) bool {
	timer := time.NewTimer(patience)
	defer timer.Stop()
	select {
	case g.slot <- struct{}{}:
		// Several cases can be ready at once, and select then picks any.
		if ctx.Err() != nil {
			<-g.slot
			return false
		}
		g.taken()
		return true
	case <-ctx.Done():
		return false
	case <-timer.C:
		return false
	}
}

func (g *maintenanceGate) release() { <-g.slot }

func (g *maintenanceGate) taken() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.hold++
}

// current names the hold in force, or the last one when the gate is free.
func (g *maintenanceGate) current() uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.hold
}

func (g *maintenanceGate) giveUpOn(hold uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.givenUp = hold
}

func (g *maintenanceGate) gaveUpOn(hold uint64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.givenUp != 0 && g.givenUp == hold
}

// refreshed records that a scheduler finished refreshing the client just now.
func (g *maintenanceGate) refreshed() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.refreshedAt = time.Now()
}

// notDueFor is how long a scheduler that refreshes every interval is still not
// owed a run, given the last refresh this gate recorded. Zero when it is due.
func (g *maintenanceGate) notDueFor(interval time.Duration) time.Duration {
	g.mu.Lock()
	at := g.refreshedAt
	g.mu.Unlock()
	if at.IsZero() {
		return 0
	}
	return min(interval, max(0, time.Until(at.Add(interval))))
}

// maintenancePatience is how long a scheduler waits at the gate for a client
// that expires at expiresAt: half of the trust it has left, which leaves the
// other half to do the work in. A zero expiry is a client that never expires.
func maintenancePatience(expiresAt time.Time) time.Duration {
	if expiresAt.IsZero() {
		return maintenanceWaitMax
	}
	return min(maintenanceWaitMax, max(0, time.Until(expiresAt)/2))
}

// enterMaintenance takes the gate for one scheduler, waiting out an update the
// other one has in flight. what names the work that is due, for the log;
// patience sizes the wait, and is asked only when there is one.
//
// ok is false on shutdown, and the caller stops. Otherwise the caller runs its
// update and then calls leave, exactly once.
//
// THE WAIT IS BOUNDED, and a scheduler whose wait runs out goes ahead WITHOUT
// the gate. Before the gate the two schedulers shared nothing, so a periodic
// update that never returned could not stop the expiry refresh from saving the
// client, nor the other way round. An unbounded wait would have traded that
// for one saved rotation: the client would expire behind a single wedged call.
// After the wait the gate is back to what it replaced, two independent
// schedulers, at worst one redundant rotation; and it stays that way, without
// another wait, for as long as the hold it gave up on lasts. leave is then a
// no-op, because the gate still belongs to the update that is stuck.
//
// The wait is said out loud and beats first: an update in flight is a proof and
// a transaction, and a scheduler that goes silent for that long reads in
// `relayer status` as a wedged loop.
func (m *Module) enterMaintenance(
	ctx context.Context, worker, what string, patience func(context.Context) time.Duration,
) (leave func(), ok bool) {
	gate := m.maintenance
	if gate.tryAcquire() {
		return gate.release, true
	}
	hold := gate.current()
	if gate.gaveUpOn(hold) {
		if gate.tryAcquire() { // it ended a moment ago
			return gate.release, true
		}
		log.Printf("WARN [%s UpdateClient] %s: the client refresh this relayer stopped waiting for is still in flight; going ahead beside it",
			m.name, what)
		m.beats.record(worker, what+" due; going ahead beside a client refresh that has not finished")
		return func() {}, true
	}
	wait := patience(ctx)
	if ctx.Err() != nil {
		return nil, false
	}
	log.Printf("[%s UpdateClient] %s is due, but another refresh of this client is in flight; waiting up to %s for it before deciding",
		m.name, what, wait.Round(time.Second))
	m.beats.record(worker, what+" due; waiting for the client refresh in flight")
	if gate.acquire(ctx, wait) {
		return gate.release, true
	}
	if ctx.Err() != nil {
		return nil, false
	}
	gate.giveUpOn(hold)
	log.Printf("WARN [%s UpdateClient] %s: the client refresh in flight has not finished after %s; going ahead beside it",
		m.name, what, wait.Round(time.Second))
	return func() {}, true
}

// periodicPatience sizes the periodic update's wait at the gate. The expiry
// refresh is what holds it then, and holds it only because the client is close
// to expiring, so the expiry is worth a read. When the read fails there is
// nothing to take half of, and the update goes ahead at once: one rotation more
// than needed, against a wait sized by a guess.
func (m *Module) periodicPatience(ctx context.Context) time.Duration {
	expiresAt, _, err := m.dst.ClientExpiresAt(ctx, m.clientID)
	if err != nil {
		if ctx.Err() == nil { // a read cut short by shutdown is not worth a line
			log.Printf("WARN [%s UpdateClient] periodic update: could not read the client's expiry to size the wait: %v; not waiting",
				m.name, err)
		}
		return 0
	}
	return maintenancePatience(expiresAt)
}

// runPeriodicUpdate runs one periodic update and then leaves the maintenance
// gate the caller has just entered.
//
// notDueFor > 0 means nothing ran: this module refreshed the client since the
// update was scheduled, and the next one is owed that long from now.
func (m *Module) runPeriodicUpdate(ctx context.Context, leave func()) (notDueFor time.Duration, err error) {
	defer leave()
	if notDueFor = m.maintenance.notDueFor(m.periodicUpdateInterval); notDueFor > 0 {
		return notDueFor, nil
	}
	if err = m.periodicUpdate(ctx); err == nil {
		m.maintenance.refreshed()
	}
	return 0, err
}

// expiryRefreshLanded records a completed expiry refresh for the periodic
// update. Only a rotation counts: that is what the periodic update does, and a
// builder that cannot rotate refreshed something else.
func (m *Module) expiryRefreshLanded() {
	if _, rotating := m.builder.(chain.RotatingBuilder); rotating {
		m.maintenance.refreshed()
	}
}
