package relay

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"relayer/chain"
	"relayer/services"
)

// maintenanceGate is held by whichever scheduler is refreshing the destination
// client: the expiry refresh (refreshLoop) or the periodic update
// (periodicUpdateLoop). One Module drives one client, so one gate per Module is
// one gate per client.
//
// The two schedulers reach the client by different paths. The expiry refresh
// goes through updateClient, under m.mu. The periodic update is a callback the
// composition root supplies, and it takes no lock of this package. They come
// due together whenever no refresh interval is configured and the trusting
// period less its margin is under the 24h default, because
// deriveCosmosRefreshInterval then rotates on exactly that: an interval that
// ends at the instant the expiry refresh starts. Each then read the same stale
// snapshot, and each paid for a proof and a rotation of a client the other was
// already rotating (#643).
//
// Serializing the two sends would not be enough: the second scheduler would
// still rotate, only later. So the gate is held from BEFORE the freshness check
// to after the update, and once a scheduler holds it, it asks the gate when
// this module last finished a refresh of the client (refreshedAt):
//
//   - the expiry refresh stops if one finished since it read the expiry;
//   - the periodic update is skipped if one finished less than an interval ago,
//     and its timer re-armed for one interval after it.
//
// The record is the finished rotation itself, timed on the host's monotonic
// clock. It does not depend on the snapshot's chain timestamp agreeing with
// this host's clock -- a check that did would let a clock running behind the
// chain push a periodic rotation past the client's expiry, where the periodic
// timer never could -- nor on a second read reaching a node that has seen the
// rotation, nor on that read succeeding. Comparing two chain reads would also
// miss the usual case: the expiry refresh lands a little before the periodic
// timer fires, so both reads see the same, already fresh, snapshot. The cost is
// that it only knows these two schedulers: a rotation by another relayer, or by
// this module's packet-driven update, still costs one of their own, as it did
// before.
//
// The wait is bounded (enterMaintenance), so the gate is a one-slot channel and
// not a mutex: a waiter can leave on shutdown and when its patience runs out.
//
// A scheduler that waited checks the client hold again before it runs: the
// update it waited out may have been refused by an inactive client, and arms
// the hold before it leaves the gate.
//
// It is NOT m.mu. That one also serializes the packet-driven update, and a
// batch does not wait behind the periodic update today. Lock order where they
// meet is gate first, then m.mu or batchMu (the update, and the client hold);
// nothing takes the gate while holding either.
type maintenanceGate struct {
	slot chan struct{}

	mu sync.Mutex
	// hold numbers the holds: the one in force, or the next one while the gate
	// is free. It moves on when a hold ends, in the same step that frees the
	// gate, so a hold has its number from the moment it is taken and a waiter
	// can name the hold it waited for.
	hold uint64
	// givenUp is the hold a waiter stopped waiting for; zero for none (holds are
	// numbered from 1). While that hold lasts, a scheduler that finds the gate
	// taken goes ahead at once: waiting out its patience again on every retry
	// would spend, retry after retry, the trust the wait was sized to leave.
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
	return &maintenanceGate{slot: make(chan struct{}, 1), hold: 1}
}

func (g *maintenanceGate) tryAcquire() bool {
	select {
	case g.slot <- struct{}{}:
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
			g.release()
			return false
		}
		return true
	case <-ctx.Done():
		return false
	case <-timer.C:
		return false
	}
}

// release ends the hold in force: it numbers the next one and frees the gate,
// in one step under mu, so no give-up can land between the two. Releasing a
// gate that is not held is a bug in the caller, and is made loud: a receive
// that blocked here would hold mu, and with it every gate method of both
// schedulers.
func (g *maintenanceGate) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	select {
	case <-g.slot:
		g.hold++
	default:
		panic("relay: maintenance gate released when it was not held")
	}
}

// giveUp marks the hold in force as one a waiter stopped waiting for, and
// reports whether there was one. With the gate free there is none: the hold
// the waiter gave up on ended a moment ago.
func (g *maintenanceGate) giveUp() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.slot) == 0 {
		return false
	}
	g.givenUp = g.hold
	return true
}

// givenUpOn reports whether the hold in force is one a waiter gave up on.
func (g *maintenanceGate) givenUpOn() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.slot) == 1 && g.givenUp == g.hold
}

// refreshed records that a scheduler finished refreshing the client just now.
func (g *maintenanceGate) refreshed() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.refreshedAt = time.Now()
}

// refreshedSince reports whether a scheduler finished refreshing the client
// after t.
func (g *maintenanceGate) refreshedSince(t time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.refreshedAt.After(t)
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
	if gate.givenUpOn() {
		log.Printf("WARN [%s UpdateClient] %s: the client refresh this relayer stopped waiting for is still in flight; going ahead beside it",
			m.name, what)
		m.beats.record(worker, what+" due; going ahead beside a client refresh that has not finished")
		return func() {}, true
	}
	wait := patience(ctx)
	if ctx.Err() != nil {
		return nil, false
	}
	if wait > 0 {
		log.Printf("[%s UpdateClient] %s is due, but another refresh of this client is in flight; waiting up to %s for it before deciding",
			m.name, what, wait.Round(time.Second))
		m.beats.record(worker, what+" due; waiting for the client refresh in flight")
		if gate.acquire(ctx, wait) {
			return gate.release, true
		}
		if ctx.Err() != nil {
			return nil, false
		}
	}
	for !gate.giveUp() { // the hold ended as the wait did: take the gate
		if gate.tryAcquire() {
			return gate.release, true
		}
	}
	if wait > 0 {
		log.Printf("WARN [%s UpdateClient] %s: the client refresh in flight has not finished after %s; going ahead beside it",
			m.name, what, wait.Round(time.Second))
	} else {
		// The expiry could not be read (said above), or there is no trust left to
		// wait in.
		log.Printf("WARN [%s UpdateClient] %s: another refresh of this client is in flight; going ahead beside it without waiting",
			m.name, what)
	}
	m.beats.record(worker, what+" due; going ahead beside a client refresh that has not finished")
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
// held means the destination client is held: by a hold the expiry refresh
// armed while this run waited at the gate, or by one this run's refusal armed.
// It is armed before the gate is left, so a scheduler waiting at it sees it.
// notDueFor > 0 means nothing ran: this module refreshed the client since the
// update was scheduled, and the next one is owed that long from now.
func (m *Module) runPeriodicUpdate(ctx context.Context, leave func()) (notDueFor time.Duration, held bool, err error) {
	defer leave()
	if m.clientStillHeld(ctx) {
		return 0, true, nil
	}
	if notDueFor = m.maintenance.notDueFor(m.periodicUpdateInterval); notDueFor > 0 {
		return notDueFor, false, nil
	}
	switch err = m.periodicUpdate(ctx); {
	case err == nil:
		m.maintenance.refreshed()
	case errors.Is(err, services.ErrForcedRotationNotReady):
		// Nothing was refused: the source has no block to rotate to yet.
	default:
		held = m.armClientHoldFrom(ctx, err)
	}
	return 0, held, err
}

// expiryRefreshLanded records a completed expiry refresh for the periodic
// update. Only a rotation counts: that is what the periodic update does, and a
// builder that cannot rotate refreshed something else.
func (m *Module) expiryRefreshLanded() {
	if _, rotating := m.builder.(chain.RotatingBuilder); rotating {
		m.maintenance.refreshed()
	}
}
