package relay

import (
	"context"
	"errors"
	"fmt"
	"relayer/chain"
	"relayer/services"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// maintainedClient stands in for one SpectreClient: it holds the pinned
// snapshot's time, which is what both schedulers read and what a rotation by
// either of them moves.
type maintainedClient struct {
	mu         sync.Mutex
	snapshotAt time.Time
	period     time.Duration
	rotatedBy  []string
}

func (c *maintainedClient) rotate(by string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.snapshotAt = time.Now()
	c.rotatedBy = append(c.rotatedBy, by)
}

func (c *maintainedClient) rotations() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.rotatedBy)
}

func (c *maintainedClient) refreshedAt(context.Context) (time.Time, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.snapshotAt, nil
}

// maintainedDest is the destination the expiry refresh works through: its
// expiry is the snapshot's, and an update it accepts is a rotation that took
// txTime to land.
type maintainedDest struct {
	mockDest
	client *maintainedClient
	txTime time.Duration
}

func (d *maintainedDest) ClientExpiresAt(context.Context, string) (time.Time, time.Duration, error) {
	d.client.mu.Lock()
	defer d.client.mu.Unlock()
	return d.client.snapshotAt.Add(d.client.period), d.client.period, nil
}

func (d *maintainedDest) UpdateClient(context.Context, string, chain.ClientUpdate) error {
	time.Sleep(d.txTime)
	d.client.rotate("refresh")
	return nil
}

// slowRotationBuilder builds a rotation that takes proofTime, one block further
// each time, and never a plain update. hops makes the next builds intermediate
// ones, the way a churn gap does.
type slowRotationBuilder struct {
	proofTime time.Duration
	height    uint64
	hops      int
	// stuck, when set, blocks every build until it is closed.
	stuck chan struct{}
}

func (b *slowRotationBuilder) Name() string { return "slow-rotation" }

func (b *slowRotationBuilder) Build(context.Context, []byte) (chain.ClientUpdate, error) {
	return chain.ClientUpdate{}, errors.New("a maintenance refresh must not take the plain build")
}

func (b *slowRotationBuilder) BuildRotation(_ context.Context, header []byte) (chain.ClientUpdate, error) {
	if b.stuck != nil {
		<-b.stuck
		return chain.ClientUpdate{}, errors.New("the build was abandoned")
	}
	time.Sleep(b.proofTime)
	b.height++
	update := chain.ClientUpdate{Height: b.height, Payloads: [][]byte{header}, IsHop: b.hops > 0}
	if b.hops > 0 {
		b.hops--
	}
	return update, nil
}

// maintenanceRig is one client with both schedulers wired to it, the way
// cmd wires cosmos->eth: the periodic update goes its own way (a callback that
// takes proofTime+txTime and rotates), the expiry refresh goes through the
// builder and the destination.
type maintenanceRig struct {
	client   *maintainedClient
	builder  *slowRotationBuilder
	module   *Module
	interval time.Duration

	mu            sync.Mutex
	periodicCalls []time.Time
	// periodicErrs is consumed one per periodic call; a non-nil entry fails that
	// call without rotating.
	periodicErrs []error
}

const (
	rigPeriod    = 4 * time.Hour
	rigProofTime = time.Minute
	rigTxTime    = 30 * time.Second
)

func newMaintenanceRig() *maintenanceRig {
	// The same derivation start uses: with the default refresh interval above the
	// safe one, the rotation cadence IS trusting period minus margin -- the instant
	// the expiry refresh becomes due too.
	interval := rigPeriod - services.RefreshSafetyMargin(rigPeriod)
	r := &maintenanceRig{
		client:   &maintainedClient{snapshotAt: time.Now(), period: rigPeriod},
		builder:  &slowRotationBuilder{proofTime: rigProofTime},
		interval: interval,
	}
	dst := &maintainedDest{client: r.client, txTime: rigTxTime}
	r.module = NewModule("cosmos->eth", "client-0", &mockSource{latest: 50}, dst, r.builder,
		WithPeriodicUpdate(interval, interval, r.periodicUpdate),
		WithPeriodicUpdateFreshness(r.client.refreshedAt),
	)
	return r
}

func (r *maintenanceRig) periodicUpdate(context.Context) error {
	r.mu.Lock()
	r.periodicCalls = append(r.periodicCalls, time.Now())
	var err error
	if len(r.periodicErrs) > 0 {
		err, r.periodicErrs = r.periodicErrs[0], r.periodicErrs[1:]
	}
	r.mu.Unlock()

	time.Sleep(rigProofTime + rigTxTime)
	if err != nil {
		return err
	}
	r.client.rotate("periodic")
	return nil
}

func (r *maintenanceRig) periodicCallCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.periodicCalls)
}

// run starts both schedulers and returns a stop that waits for both. Each is
// started its own offset from now, so a test decides which of the two reaches a
// client due at one instant first: the other one's timer lands that far into
// the update in flight.
func (r *maintenanceRig) run(periodicOffset, refreshOffset time.Duration) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() {
		time.Sleep(periodicOffset)
		r.module.periodicUpdateLoop(ctx)
	})
	wg.Go(func() {
		time.Sleep(refreshOffset)
		r.module.refreshLoop(ctx)
	})
	// Deferred by every caller: a bubble may not end with its goroutines still
	// running, and a failed assertion ends it early.
	return sync.OnceFunc(func() {
		cancel()
		wg.Wait()
	})
}

// #643: the two schedulers that keep one client fresh ran with nothing between
// them. With the default cadence both come due at the same instant, each read
// the same stale snapshot, and each paid for a proof and a rotation.
func TestMaintenance_OneRotationWhenBothSchedulersAreDue(t *testing.T) {
	// The periodic update fires first; the expiry refresh's tick lands 20s into
	// it, reads the same stale expiry, and must wait and then find nothing to do.
	t.Run("the expiry refresh waits out a periodic update in flight", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newMaintenanceRig()
			stop := r.run(0, 20*time.Second)
			defer stop()
			time.Sleep(r.interval + 10*time.Minute)
			stop()

			if got := r.client.rotations(); !slices.Equal(got, []string{"periodic"}) {
				t.Fatalf("rotations = %v, want the periodic one alone: the refresh read its expiry before that rotation landed", got)
			}
		})
	})

	// The mirror: the expiry refresh starts first and the periodic timer fires
	// 20s into it. The periodic update must wait, re-read the snapshot, skip, and
	// come back one interval after the rotation that did land -- not one interval
	// after its own timer.
	t.Run("the periodic update waits out an expiry refresh in flight", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newMaintenanceRig()
			start := time.Now()
			stop := r.run(20*time.Second, 0)
			defer stop()
			time.Sleep(r.interval + 10*time.Minute)

			if got := r.client.rotations(); !slices.Equal(got, []string{"refresh"}) {
				t.Fatalf("rotations = %v, want the refresh alone", got)
			}
			if n := r.periodicCallCount(); n != 0 {
				t.Fatalf("the periodic update ran %d time(s) against a snapshot the refresh had just rotated", n)
			}

			// One more interval: exactly one more rotation, and it is due from the
			// snapshot the refresh installed.
			time.Sleep(r.interval)
			stop()

			if got := r.client.rotations(); len(got) != 2 {
				t.Fatalf("rotations after a second interval = %v, want one per interval", got)
			}
			r.mu.Lock()
			calls := slices.Clone(r.periodicCalls)
			r.mu.Unlock()
			landed := start.Add(r.interval + rigProofTime + rigTxTime)
			if len(calls) != 1 || !calls[0].Equal(landed.Add(r.interval)) {
				t.Fatalf("periodic update ran at %v, want once, one interval after the refresh landed at %v", calls, landed)
			}
		})
	})

	// A multi-hop refresh holds the gate for the whole climb: the periodic update
	// must not start between two hops.
	t.Run("a multi-hop refresh is not interleaved", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newMaintenanceRig()
			r.builder.hops = 2
			stop := r.run(20*time.Second, 0)
			defer stop()
			time.Sleep(r.interval + 10*time.Minute)
			stop()

			if got := r.client.rotations(); !slices.Equal(got, []string{"refresh", "refresh", "refresh"}) {
				t.Fatalf("rotations = %v, want the three hops of one refresh and nothing else", got)
			}
			if n := r.periodicCallCount(); n != 0 {
				t.Fatalf("the periodic update ran %d time(s) during or after the climb", n)
			}
		})
	})
}

// Coordination must not cost a rotation that is still owed: when the update in
// flight ends without moving the snapshot, the scheduler that waited does it.
func TestMaintenance_AFailedUpdateLeavesTheRotationToTheOtherScheduler(t *testing.T) {
	for name, failure := range map[string]error{
		"failed":                  errors.New("rpc down"),
		"source has no new block": fmt.Errorf("refresh: %w", services.ErrForcedRotationNotReady),
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newMaintenanceRig()
				r.periodicErrs = []error{failure}
				stop := r.run(0, 20*time.Second)
				defer stop()
				time.Sleep(r.interval + 10*time.Minute)
				stop()

				if got := r.client.rotations(); !slices.Equal(got, []string{"refresh"}) {
					t.Fatalf("rotations = %v, want the refresh to do the rotation the periodic update did not land, once", got)
				}
			})
		})
	}
}

// A scheduler waiting at the gate must leave on shutdown without waiting for
// the update in flight, which may be minutes into a proof.
func TestMaintenance_ShutdownDoesNotWaitAtTheGate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const period = 4 * time.Hour
		interval := period - services.RefreshSafetyMargin(period)
		client := &maintainedClient{snapshotAt: time.Now(), period: period}
		inFlight := make(chan struct{})
		release := make(chan struct{})
		m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 50},
			&maintainedDest{client: client}, &slowRotationBuilder{},
			WithPeriodicUpdate(interval, interval, func(context.Context) error {
				close(inFlight)
				<-release // an update that does not notice the shutdown
				return nil
			}),
			WithPeriodicUpdateFreshness(client.refreshedAt),
		)

		ctx, cancel := context.WithCancel(context.Background())
		periodicDone, refreshDone := make(chan struct{}), make(chan struct{})
		letGo := sync.OnceFunc(func() { close(release) })
		defer func() { // a bubble may not end with its goroutines still running
			cancel()
			letGo()
			<-periodicDone
			<-refreshDone
		}()
		go func() { defer close(periodicDone); m.periodicUpdateLoop(ctx) }()
		go func() {
			defer close(refreshDone)
			time.Sleep(20 * time.Second) // so the periodic timer is the one that reaches the due client first
			m.refreshLoop(ctx)
		}()

		<-inFlight
		time.Sleep(2 * time.Minute) // a refresh tick finds the client due and waits at the gate
		cancel()
		synctest.Wait()
		select {
		case <-refreshDone:
		default:
			t.Fatal("the expiry refresh is still waiting at the gate after shutdown")
		}
		if got := client.rotations(); len(got) != 0 {
			t.Fatalf("rotations = %v, want none: the refresh must not start once shutdown began", got)
		}
	})
}

// The freshness read is an optimisation and must never be the reason a
// rotation is missed.
func TestPeriodicUpdateLoop_FreshnessRead(t *testing.T) {
	const interval = 3 * time.Hour
	run := func(t *testing.T, freshness PeriodicFreshnessFunc, elapse time.Duration) []time.Duration {
		t.Helper()
		start := time.Now()
		var calls []time.Duration
		opts := []Option{WithPeriodicUpdate(interval, interval, func(context.Context) error {
			calls = append(calls, time.Since(start))
			return nil
		})}
		if freshness != nil {
			opts = append(opts, WithPeriodicUpdateFreshness(freshness))
		}
		m := NewModule("cosmos->eth", "client-0", &mockSource{}, &mockDest{}, &mockBuilder{}, opts...)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); m.periodicUpdateLoop(ctx) }()
		time.Sleep(elapse)
		cancel()
		<-done
		return calls
	}

	t.Run("a read that fails runs the update anyway", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			calls := run(t, func(context.Context) (time.Time, error) {
				return time.Time{}, errors.New("rpc down")
			}, interval+time.Minute)
			if !slices.Equal(calls, []time.Duration{interval}) {
				t.Fatalf("update ran at %v, want at the interval despite the failed read", calls)
			}
		})
	})

	// A client deployed before the snapshot getter existed reports no time at all.
	t.Run("an unknown time runs the update anyway", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			calls := run(t, func(context.Context) (time.Time, error) { return time.Time{}, nil }, interval+time.Minute)
			if !slices.Equal(calls, []time.Duration{interval}) {
				t.Fatalf("update ran at %v, want at the interval", calls)
			}
		})
	})

	// Another relayer on the same client rotated two hours in: this one is owed
	// one interval after that, not at its own timer and not a full interval after
	// its own timer either.
	t.Run("a rotation by someone else moves the next one", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			rotatedAt := start.Add(2 * time.Hour)
			calls := run(t, func(context.Context) (time.Time, error) {
				if time.Now().Before(rotatedAt) {
					return start, nil
				}
				return rotatedAt, nil
			}, 2*time.Hour+interval+time.Minute)
			if !slices.Equal(calls, []time.Duration{2*time.Hour + interval}) {
				t.Fatalf("update ran at %v, want once, one interval after the other relayer's rotation", calls)
			}
		})
	})

	// A snapshot timestamped ahead of this host's clock must not push the next
	// rotation further away than one interval.
	t.Run("a time in the future waits one interval at most", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			calls := run(t, func(context.Context) (time.Time, error) {
				if time.Since(start) < 2*interval {
					return time.Now().Add(24 * time.Hour), nil
				}
				return start, nil
			}, 2*interval+time.Minute)
			if !slices.Equal(calls, []time.Duration{2 * interval}) {
				t.Fatalf("update ran at %v, want it re-checked one interval later and run then", calls)
			}
		})
	})
}

// The two schedulers used to be independent, and that independence was worth
// something: a periodic update that never returned could not stop the expiry
// refresh from saving the client. The gate must not take that away, so a
// scheduler waits at it for half of the trust the client has left and then
// goes ahead beside whatever is still in flight.
func TestMaintenance_AStuckUpdateDoesNotStarveTheOtherScheduler(t *testing.T) {
	// The client is found due with an hour of trust left, so the wait is half
	// an hour; the rotation then takes proofTime+txTime.
	const patience = 30 * time.Minute

	t.Run("the expiry refresh goes ahead beside a stuck periodic update", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newMaintenanceRig()
			stuck := make(chan struct{})
			r.module.periodicUpdate = func(context.Context) error {
				<-stuck // never returns on its own
				return nil
			}
			stop := r.run(0, 20*time.Second)
			defer stop()
			defer close(stuck)

			time.Sleep(r.interval + patience - time.Minute)
			if got := r.client.rotations(); len(got) != 0 {
				t.Fatalf("rotations = %v before the wait was up, want none: a slow update is not a stuck one", got)
			}
			time.Sleep(time.Minute + rigProofTime + rigTxTime + time.Minute)
			if got := r.client.rotations(); !slices.Equal(got, []string{"refresh"}) {
				t.Fatalf("rotations = %v, want the refresh to have rotated the client beside the stuck update", got)
			}
			if expiry := r.client.snapshotAt.Add(rigPeriod); !time.Now().Before(expiry) {
				t.Fatal("the fixture is wrong: the client expired")
			}
		})
	})

	t.Run("the periodic update goes ahead beside a stuck expiry refresh", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newMaintenanceRig()
			stuck := make(chan struct{})
			r.builder.stuck = stuck
			stop := r.run(20*time.Second, 0)
			defer stop()
			defer close(stuck)

			time.Sleep(r.interval + patience - time.Minute)
			if got := r.client.rotations(); len(got) != 0 {
				t.Fatalf("rotations = %v before the wait was up, want none", got)
			}
			time.Sleep(time.Minute + rigProofTime + rigTxTime + time.Minute)
			if got := r.client.rotations(); !slices.Equal(got, []string{"periodic"}) {
				t.Fatalf("rotations = %v, want the periodic update to have rotated the client beside the stuck refresh", got)
			}
		})
	})
}

// How long a scheduler waits at the gate is half of the trust the client has
// left, and a fixed bound when there is no expiry to take half of.
func TestMaintenancePatience(t *testing.T) {
	for _, tc := range []struct {
		name      string
		expiresIn time.Duration // 0 = the destination reports no expiry
		readErr   error
		want      time.Duration
	}{
		{name: "half of the trust left", expiresIn: time.Hour, want: 30 * time.Minute},
		{name: "an expired client is not waited for", expiresIn: -time.Minute, want: 0},
		{name: "no expiry reported", want: maintenanceWaitFallback},
		{name: "the expiry read fails", expiresIn: time.Hour, readErr: errors.New("rpc down"), want: maintenanceWaitFallback},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dst := &mockDest{expiresErr: tc.readErr}
				if tc.expiresIn != 0 {
					dst.expiresAt = time.Now().Add(tc.expiresIn)
				}
				m := NewModule("cosmos->eth", "client-0", &mockSource{}, dst, &mockBuilder{})
				if got := m.maintenancePatience(t.Context()); got != tc.want {
					t.Fatalf("patience = %s, want %s", got, tc.want)
				}
			})
		})
	}
}
