package relay

import (
	"context"
	"errors"
	"fmt"
	"relayer/chain"
	"relayer/services"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// maintainedClient stands in for one SpectreClient: it holds the pinned
// snapshot's time, which is what the expiry refresh reads and what a rotation
// by either scheduler moves.
type maintainedClient struct {
	mu         sync.Mutex
	snapshotAt time.Time
	period     time.Duration
	rotatedBy  []string
	// chainAhead is how far the chain's clock runs ahead of this host's: a
	// snapshot is stamped with chain time.
	chainAhead time.Duration
	// updateErr fails every update the destination is sent; updates counts them.
	updateErr error
	updates   int
	// failReadEvery, when non-zero, fails every n-th expiry read; reads counts them.
	failReadEvery int
	reads         int
	// frozen is what the client's status reads.
	frozen bool
}

func (c *maintainedClient) rotate(by string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.snapshotAt = time.Now().Add(c.chainAhead)
	c.rotatedBy = append(c.rotatedBy, by)
}

func (c *maintainedClient) rotations() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.rotatedBy)
}

func (c *maintainedClient) updateCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.updates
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
	d.client.reads++
	if n := d.client.failReadEvery; n > 0 && d.client.reads%n == 0 {
		return time.Time{}, 0, errors.New("rpc blip")
	}
	return d.client.snapshotAt.Add(d.client.period), d.client.period, nil
}

// ClientActive makes a hold on this destination last: without a status to
// read, a hold lapses at its first probe.
func (d *maintainedDest) ClientActive(context.Context) (bool, string, error) {
	d.client.mu.Lock()
	defer d.client.mu.Unlock()
	if d.client.frozen {
		return false, "Frozen", nil
	}
	return true, "Active", nil
}

func (d *maintainedDest) UpdateClient(context.Context, string, chain.ClientUpdate) error {
	time.Sleep(d.txTime)
	d.client.mu.Lock()
	d.client.updates++
	err := d.client.updateErr
	d.client.mu.Unlock()
	if err != nil {
		return err
	}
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
		t.Run("periodic update "+name, func(t *testing.T) {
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

	t.Run("expiry refresh failed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newMaintenanceRig()
			r.client.updateErr = errors.New("rpc down")
			stop := r.run(20*time.Second, 0)
			defer stop()
			time.Sleep(r.interval + 10*time.Minute)
			stop()

			if got := r.client.rotations(); !slices.Equal(got, []string{"periodic"}) {
				t.Fatalf("rotations = %v, want the periodic update to do the rotation the refresh did not land, once", got)
			}
		})
	})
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

// The periodic update decides by its own timer and by the refreshes this
// module finished, never by the chain's clock against this host's (#643
// review): the timer's spacing never depended on the two clocks agreeing.
func TestPeriodicUpdateLoop_SkipsOnlyForTheExpiryRefresh(t *testing.T) {
	// A chain clock an hour ahead of the host makes every snapshot look an hour
	// younger than it is. A check that compared the two would push each rotation
	// an hour late, past the expiry of a four-hour client.
	t.Run("a chain clock ahead of the host does not move it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newMaintenanceRig()
			r.client.chainAhead = 65 * time.Minute
			r.client.snapshotAt = time.Now().Add(r.client.chainAhead)
			start := time.Now()
			stop := r.run(0, 20*time.Second)
			defer stop()
			time.Sleep(3*r.interval + 10*time.Minute)
			stop()

			r.mu.Lock()
			calls := slices.Clone(r.periodicCalls)
			r.mu.Unlock()
			period := rigProofTime + rigTxTime
			want := []time.Time{
				start.Add(r.interval),
				start.Add(2*r.interval + period),
				start.Add(3*r.interval + 2*period),
			}
			if !slices.EqualFunc(calls, want, time.Time.Equal) {
				t.Fatalf("periodic update ran at %v, want every interval after its own run: %v", calls, want)
			}
		})
	})

	// A climb whose first hop landed and whose second failed moved the snapshot
	// by itself. That is not a refresh: the retry comes on the failure backoff.
	t.Run("its own climb that failed half way is retried on the backoff", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newMaintenanceRig()
			var calls []time.Duration
			start := time.Now()
			r.module.periodicUpdate = func(context.Context) error {
				calls = append(calls, time.Since(start))
				time.Sleep(rigProofTime + rigTxTime)
				r.client.rotate("periodic")
				if len(calls) == 1 {
					return errors.New("hop 2: rpc down")
				}
				return nil
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { defer close(done); r.module.periodicUpdateLoop(ctx) }()
			time.Sleep(r.interval + 10*time.Minute)
			cancel()
			<-done

			failedAt := r.interval + rigProofTime + rigTxTime
			want := []time.Duration{r.interval, failedAt + periodicUpdateBackoffMin}
			if !slices.Equal(calls, want) {
				t.Fatalf("periodic update ran at %v, want %v: the retry after a failed climb must not be skipped", calls, want)
			}
		})
	})
}

// A scheduler that already gave up on a stuck update does not wait for it
// again: each wait is half of what trust is left, and a retry after every
// failure would spend it all on waiting (#643 review).
func TestMaintenance_AStuckUpdateIsWaitedForOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newMaintenanceRig()
		stuck := make(chan struct{})
		r.module.periodicUpdate = func(context.Context) error {
			<-stuck
			return nil
		}
		r.client.updateErr = errors.New("rpc down") // every refresh fails too
		stop := r.run(0, 20*time.Second)
		defer stop()
		defer close(stuck)

		// Found due at interval+20s with 59m40s left: it waits 29m50s, then tries
		// (a minute's proof, half a minute's transaction), fails, and backs off a
		// minute. The next try must not wait again.
		firstTry := r.interval + 20*time.Second + 29*time.Minute + 50*time.Second
		time.Sleep(firstTry + rigProofTime + rigTxTime + time.Second)
		if n := r.client.updateCount(); n != 1 {
			t.Fatalf("%d refresh attempt(s) by the first try, want 1", n)
		}
		time.Sleep(2*time.Minute + rigProofTime + rigTxTime + time.Minute)
		if n := r.client.updateCount(); n < 2 {
			t.Fatalf("%d refresh attempt(s) a backoff after the first, want a second: it waited for the stuck update again", n)
		}
	})
}

// The update a scheduler waited out may have been refused by an inactive
// client. It arms the hold before it leaves the gate, and the scheduler that
// waited checks the hold again instead of paying for a proof and a revert
// (#643, second review).
func TestMaintenance_AHoldArmedDuringTheWaitIsSeen(t *testing.T) {
	t.Run("the periodic update after a refused expiry refresh", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newMaintenanceRig()
			r.client.updateErr, r.client.frozen = errFrozenRevert, true
			stop := r.run(20*time.Second, 0)
			defer stop()
			time.Sleep(r.interval + 10*time.Minute)
			stop()

			if n := r.client.updateCount(); n != 1 {
				t.Fatalf("%d refresh attempt(s), want the one that armed the hold", n)
			}
			if n := r.periodicCallCount(); n != 0 {
				t.Fatalf("the periodic update ran %d time(s) against a client the refresh found frozen", n)
			}
			// The hold sets the next try, not the interval: a full interval is a
			// day with the default cadence.
			if note, _ := beatNote(r.module, workerPeriodicUpdate); note != "held: destination client not active; next in 15m0s" {
				t.Fatalf("periodic update beat %q, want it held on the hold's cadence", note)
			}
		})
	})

	t.Run("the expiry refresh after a refused periodic update", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newMaintenanceRig()
			r.periodicErrs, r.client.frozen = []error{errFrozenRevert}, true
			stop := r.run(0, 20*time.Second)
			defer stop()
			time.Sleep(r.interval + 10*time.Minute)
			stop()

			if n := r.periodicCallCount(); n != 1 {
				t.Fatalf("%d periodic call(s), want the one that armed the hold", n)
			}
			if n := r.client.updateCount(); n != 0 {
				t.Fatalf("the expiry refresh sent %d update(s) to a client the periodic update found frozen", n)
			}
		})
	})
}

// The order the test above cannot force: a refusal arms the hold BEFORE the
// periodic update leaves the gate, so the scheduler that takes the gate next
// cannot run between the two.
func TestRunPeriodicUpdate_ArmsTheHoldBeforeLeavingTheGate(t *testing.T) {
	client := &maintainedClient{snapshotAt: time.Now(), period: rigPeriod, frozen: true}
	m := NewModule("cosmos->eth", "client-0", &mockSource{latest: 50}, &maintainedDest{client: client}, &slowRotationBuilder{},
		WithPeriodicUpdate(time.Hour, time.Hour, func(context.Context) error { return errFrozenRevert }))

	var heldAtLeave bool
	var held bool
	captureLog(func() {
		_, held, _ = m.runPeriodicUpdate(context.Background(), func() { heldAtLeave = m.clientHold.Load() != nil })
	})
	if !held {
		t.Fatal("the refusal did not arm the hold; the fixture is wrong")
	}
	if !heldAtLeave {
		t.Fatal("the gate was left before the hold was armed: the scheduler waiting at it would run against a frozen client")
	}
}

// A due refresh decides on the expiry it read and the gate's record. A second
// read could only fail, and a failure backed the anti-expiry loop off where
// main went on (#643, second review).
func TestRefreshLoop_ReadsTheExpiryOncePerDueTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newMaintenanceRig()
		r.client.failReadEvery = 2 // a second read, were there one, fails
		start := time.Now()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); r.module.refreshLoop(ctx) }()
		time.Sleep(r.interval + 3*time.Minute)
		cancel()
		<-done

		// Ticks fail every other read, so the first due tick to read cleanly is at
		// interval or one minute after it; the rotation lands a proof and a
		// transaction later.
		if got := r.client.rotations(); len(got) != 1 {
			t.Fatalf("rotations = %v by %s, want the refresh's", got, time.Since(start))
		}
		if landed := r.client.snapshotAt.Sub(start); landed > r.interval+time.Minute+rigProofTime+rigTxTime {
			t.Fatalf("the refresh landed %s in, want by the first clean due tick plus a rotation", landed)
		}
	})
}

// The record skips a refresh only for a rotation that landed after the
// refresh read the expiry. One that landed earlier says nothing about now: the
// periodic update rotated once and then fails, and the expiry refresh must keep
// the client alive (#643, third review).
func TestRefreshLoop_AnOlderPeriodicRotationDoesNotSkipIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newMaintenanceRig()
		calls := 0
		r.module.periodicUpdate = func(context.Context) error {
			calls++
			time.Sleep(rigProofTime + rigTxTime)
			if calls > 1 {
				return errors.New("prover unavailable")
			}
			r.client.rotate("periodic")
			return nil
		}
		stop := r.run(0, 20*time.Second)
		defer stop()
		time.Sleep(2*r.interval + 10*time.Minute)
		stop()

		if got := r.client.rotations(); !slices.Equal(got, []string{"periodic", "refresh"}) {
			t.Fatalf("rotations = %v, want the periodic one and then the refresh's when the client came due again", got)
		}
	})
}

// A holder that ends while the waiter decides is taken, not run beside: a
// give-up that finds the gate free takes it instead. The wait here is unsized,
// so it is deterministic.
func TestMaintenance_AHolderThatEndsAsTheWaitDoesIsTaken(t *testing.T) {
	m := NewModule("cosmos->eth", "client-0", &mockSource{}, &mockDest{}, &mockBuilder{})
	if !m.maintenance.tryAcquire() {
		t.Fatal("the gate is taken; the fixture is wrong")
	}
	var leave func()
	var ok bool
	captureLog(func() {
		leave, ok = m.enterMaintenance(context.Background(), workerPeriodicUpdate, "periodic update",
			func(context.Context) time.Duration {
				m.maintenance.release() // the update in flight ends now
				return 0
			})
	})
	if !ok {
		t.Fatal("enterMaintenance stopped")
	}
	if m.maintenance.tryAcquire() {
		t.Fatal("the gate is free: the scheduler went ahead beside an update that had ended, without the gate")
	}
	leave()
	if !m.maintenance.tryAcquire() {
		t.Fatal("leave did not free the gate")
	}
}

// A give-up names the hold in force, and no other: not the next one, which has
// its number the moment it is taken, and nothing when the gate is free.
func TestMaintenanceGate_AGiveUpNamesTheHoldInForce(t *testing.T) {
	g := newMaintenanceGate()
	if !g.tryAcquire() {
		t.Fatal("a new gate is taken")
	}
	if !g.giveUp() || !g.givenUpOn() {
		t.Fatal("the hold in force was not given up on")
	}
	g.release()
	g.slot <- struct{}{} // the next hold, taken and nothing else: its number must already be its own
	if g.givenUpOn() {
		t.Fatal("the give-up on the hold that ended matches the next one")
	}
	g.release()

	if g.giveUp() {
		t.Fatal("a give-up with the gate free reports a hold given up on")
	}
	g.slot <- struct{}{}
	if g.givenUpOn() {
		t.Fatal("a give-up made while the gate was free landed on the next hold")
	}
	g.release()
}

// Releasing a gate that is not held would block holding the gate's lock, and
// with it both schedulers. It panics instead.
func TestMaintenanceGate_ReleasingAFreeGatePanics(t *testing.T) {
	g := newMaintenanceGate()
	defer func() {
		if recover() == nil {
			t.Fatal("releasing a free gate did not panic")
		}
	}()
	g.release()
}

// A wait that cannot be sized is no wait, and the log says so once.
func TestMaintenance_AWaitThatCannotBeSized(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewModule("cosmos->eth", "client-0", &mockSource{}, &mockDest{}, &mockBuilder{})
		if !m.maintenance.tryAcquire() {
			t.Fatal("the gate is taken; the fixture is wrong")
		}
		defer m.maintenance.release()

		var ok bool
		out := captureLog(func() {
			_, ok = m.enterMaintenance(t.Context(), workerPeriodicUpdate, "periodic update",
				func(context.Context) time.Duration { return 0 })
		})
		if !ok {
			t.Fatal("enterMaintenance stopped; it must go ahead beside the update in flight")
		}
		if strings.Contains(out, "waiting up to") || strings.Contains(out, "has not finished after") {
			t.Fatalf("a wait that was never sized is reported as one:\n%s", out)
		}
		if !strings.Contains(out, "going ahead beside it without waiting") {
			t.Fatalf("going ahead must be said:\n%s", out)
		}
		if m.maintenance.tryAcquire() {
			t.Fatal("the gate came free: going ahead beside a holder must not release its hold")
		}
	})
}

// A scheduler that is asked to stop while it reads how long to wait leaves
// without waiting and without saying it waits.
func TestMaintenance_ShutdownWhileSizingTheWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		m := NewModule("cosmos->eth", "client-0", &mockSource{}, &mockDest{}, &mockBuilder{})
		if !m.maintenance.tryAcquire() {
			t.Fatal("the gate is taken; the fixture is wrong")
		}
		defer m.maintenance.release()

		var ok bool
		out := captureLog(func() {
			_, ok = m.enterMaintenance(ctx, workerPeriodicUpdate, "periodic update", func(context.Context) time.Duration {
				cancel()
				return time.Hour
			})
		})
		if ok {
			t.Fatal("enterMaintenance went on after shutdown")
		}
		if strings.Contains(out, "waiting up to") {
			t.Fatalf("a scheduler that is shutting down said it waits:\n%s", out)
		}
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
// left, capped. The periodic update reads the expiry to know it, and does not
// wait when it cannot.
func TestMaintenancePatience(t *testing.T) {
	for _, tc := range []struct {
		name      string
		expiresIn time.Duration // 0 = the destination reports no expiry
		readErr   error
		want      time.Duration
	}{
		{name: "half of the trust left", expiresIn: 40 * time.Minute, want: 20 * time.Minute},
		{name: "never more than the cap", expiresIn: 10 * time.Hour, want: maintenanceWaitMax},
		{name: "an expired client is not waited for", expiresIn: -time.Minute, want: 0},
		{name: "a client that never expires waits the cap", want: maintenanceWaitMax},
		{name: "an expiry that cannot be read is not waited for", expiresIn: time.Hour, readErr: errors.New("rpc down"), want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dst := &mockDest{expiresErr: tc.readErr}
				if tc.expiresIn != 0 {
					dst.expiresAt = time.Now().Add(tc.expiresIn)
				}
				m := NewModule("cosmos->eth", "client-0", &mockSource{}, dst, &mockBuilder{})
				var got time.Duration
				captureLog(func() { got = m.periodicPatience(t.Context()) })
				if got != tc.want {
					t.Fatalf("patience = %s, want %s", got, tc.want)
				}
			})
		})
	}
}
