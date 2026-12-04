package relay

import (
	"context"
	"log"
	"time"
)

// maintenanceGate is held by whichever scheduler is refreshing the destination
// client: the expiry refresh (refreshLoop) or the periodic update
// (periodicUpdateLoop). One Module drives one client, so one gate per Module is
// one gate per client.
//
// The two schedulers reach the client by different paths. The expiry refresh
// goes through updateClient, under m.mu. The periodic update is a callback the
// composition root supplies, and it takes no lock of this package. With the
// default cadence both come due at the same instant -- the rotation interval is
// the trusting period minus the margin, which is exactly when the expiry refresh
// starts -- so each read the same stale snapshot, and each paid for a proof and
// a rotation of a client the other was already rotating (#643).
//
// Serializing the two sends would not be enough: the second scheduler would
// still rotate, only later. So the gate is held from BEFORE the freshness read
// to after the update, and each scheduler reads freshness again once it holds
// the gate. A scheduler that had to wait reads the client the other one left
// behind, and stops there if nothing is owed any more.
//
// It is a one-slot channel and not a mutex so that a scheduler waiting for it
// can leave: on shutdown, and when its patience runs out (enterMaintenance).
//
// It is NOT m.mu. That one also serializes the packet-driven update, and a
// batch does not wait behind the periodic update today. Lock order where both
// are held is gate, then m.mu (the expiry refresh); nothing takes the gate
// while holding m.mu or batchMu.
type maintenanceGate chan struct{}

// maintenanceWaitFallback bounds the wait at the gate when the client's expiry
// cannot be read, so there is no trust left to take half of. It is a guess at
// "longer than an ordinary update", not a measured figure.
const maintenanceWaitFallback = 15 * time.Minute

func newMaintenanceGate() maintenanceGate { return make(maintenanceGate, 1) }

func (g maintenanceGate) tryAcquire() bool {
	select {
	case g <- struct{}{}:
		return true
	default:
		return false
	}
}

// acquire waits for the gate, for at most patience. False means the gate is not
// held: ctx ended, or the wait ran out. The caller tells the two apart by ctx.
func (g maintenanceGate) acquire(ctx context.Context, patience time.Duration) bool {
	timer := time.NewTimer(patience)
	defer timer.Stop()
	select {
	case g <- struct{}{}:
		// Several cases can be ready at once, and select then picks any.
		if ctx.Err() != nil {
			<-g
			return false
		}
		return true
	case <-ctx.Done():
		return false
	case <-timer.C:
		return false
	}
}

func (g maintenanceGate) release() { <-g }

// enterMaintenance takes the gate for one scheduler, waiting out an update the
// other one has in flight. what names the work that is due, for the log.
//
// ok is false on shutdown, and the caller stops. Otherwise the caller runs its
// update and then calls leave, exactly once.
//
// THE WAIT IS BOUNDED, and a scheduler whose wait runs out goes ahead WITHOUT
// the gate. Before the gate the two schedulers shared nothing, so a periodic
// update that never returned could not stop the expiry refresh from saving the
// client, nor the other way round. An unbounded wait would have traded that
// for one saved rotation: the client would expire behind a single wedged call.
// So a scheduler waits for half of the trust the client has left -- which
// leaves the other half to do the work in -- and after that the gate is back to
// what it replaced: two independent schedulers, at worst one redundant
// rotation. leave is then a no-op, because the gate still belongs to the update
// that is stuck.
//
// The wait is said out loud and beats first: an update in flight is a proof and
// a transaction, and a scheduler that goes silent for that long reads in
// `relayer status` as a wedged loop.
func (m *Module) enterMaintenance(ctx context.Context, worker, what string) (leave func(), ok bool) {
	if m.maintenance.tryAcquire() {
		return m.maintenance.release, true
	}
	patience := m.maintenancePatience(ctx)
	log.Printf("[%s UpdateClient] %s is due, but another refresh of this client is in flight; waiting up to %s for it before deciding",
		m.name, what, patience.Round(time.Second))
	m.beats.record(worker, what+" due; waiting for the client refresh in flight")
	switch {
	case m.maintenance.acquire(ctx, patience):
		return m.maintenance.release, true
	case ctx.Err() != nil:
		return nil, false
	}
	log.Printf("WARN [%s UpdateClient] %s: the client refresh in flight has not finished after %s; going ahead beside it",
		m.name, what, patience.Round(time.Second))
	return func() {}, true
}

// maintenancePatience is how long a scheduler waits at the gate: half of the
// trust the client has left. It is read only when the gate is contended.
func (m *Module) maintenancePatience(ctx context.Context) time.Duration {
	expiresAt, _, err := m.dst.ClientExpiresAt(ctx, m.clientID)
	if err != nil || expiresAt.IsZero() {
		return maintenanceWaitFallback
	}
	return max(0, time.Until(expiresAt)/2)
}

// runPeriodicUpdate runs one periodic update and then leaves the maintenance
// gate the caller has just entered.
//
// notDueFor > 0 means nothing ran: the client was refreshed since this update
// was scheduled, and the next one is owed that long from now.
func (m *Module) runPeriodicUpdate(ctx context.Context, leave func()) (notDueFor time.Duration, err error) {
	defer leave()
	if notDueFor = m.periodicUpdateNotDueFor(ctx); notDueFor > 0 {
		return notDueFor, nil
	}
	return 0, m.periodicUpdate(ctx)
}

// periodicUpdateNotDueFor re-reads when the client was last refreshed and
// returns how long the periodic update is still not owed, zero when it is due.
//
// Every doubt is resolved as "due". The read failing, the destination having no
// time to report, no read wired at all: each runs the update, exactly as before
// the read existed. A skipped run that was in fact owed is a pinned set left to
// decay; a run that was not is one proof and one transaction.
//
// The answer is capped at one interval. A snapshot timestamped ahead of this
// host's clock would otherwise push the next look arbitrarily far out.
func (m *Module) periodicUpdateNotDueFor(ctx context.Context) time.Duration {
	if m.periodicFreshness == nil {
		return 0
	}
	refreshedAt, err := m.periodicFreshness(ctx)
	if err != nil {
		if ctx.Err() == nil { // a read cut short by shutdown is not worth a line
			log.Printf("WARN [%s UpdateClient] periodic update: could not re-read when the client was last refreshed: %v; running the update anyway",
				m.name, err)
		}
		return 0
	}
	if refreshedAt.IsZero() {
		return 0
	}
	return max(0, min(time.Until(refreshedAt.Add(m.periodicUpdateInterval)), m.periodicUpdateInterval))
}
