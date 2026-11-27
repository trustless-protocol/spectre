package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"relayer/proverclient"
)

type proofClientFake struct {
	submit func(int) (proverclient.ProofID, error)
	get    func(int, proverclient.ProofID) (proverclient.ProofJob, error)
	wait   func(context.Context, proverclient.ProofID) (proverclient.ProofResult, error)
	// bucket is what BucketFor answers; 0 means 4, and -1 means no bucket fits (0).
	bucket int

	submitCalls int
	getCalls    int
	waitCalls   int
	bucketAsked int // the signer count of the last BucketFor
}

func (f *proofClientFake) SubmitProof(context.Context, []proverclient.ValidatorSignature) (proverclient.ProofID, error) {
	f.submitCalls++
	return f.submit(f.submitCalls)
}

func (*proofClientFake) MaxBucket() int { return 4 }

func (f *proofClientFake) BucketFor(signers int) int {
	f.bucketAsked = signers
	switch {
	case f.bucket == 0:
		return 4
	case f.bucket < 0:
		return 0
	}
	return f.bucket
}

func (f *proofClientFake) GetProof(_ context.Context, id proverclient.ProofID) (proverclient.ProofJob, error) {
	f.getCalls++
	return f.get(f.getCalls, id)
}

func (f *proofClientFake) WaitProof(ctx context.Context, id proverclient.ProofID) (proverclient.ProofResult, error) {
	f.waitCalls++
	if f.wait == nil {
		return proverclient.ProofResult{}, errors.New("unexpected WaitProof call")
	}
	return f.wait(ctx, id)
}

func TestSubmitAndAwaitProof_RetryTable(t *testing.T) {
	id := proverclient.ProofID{1}
	done := proverclient.ProofResult{Bucket: 4}
	tests := []struct {
		name             string
		fake             *proofClientFake
		wantErr          error
		wantNotPermanent bool
		wantSubmits      int
	}{
		{
			name: "invalid input is permanent",
			fake: &proofClientFake{
				submit: func(int) (proverclient.ProofID, error) {
					return proverclient.ProofID{}, &proverclient.ErrInvalidInput{Reason: "bad", Slot: -1}
				},
				get: func(int, proverclient.ProofID) (proverclient.ProofJob, error) { return proverclient.ProofJob{}, nil },
			},
			wantErr:     ErrPermanentRelayFailure,
			wantSubmits: 1,
		},
		{
			name: "no bucket fits returns at once, not permanent",
			fake: &proofClientFake{
				submit: func(int) (proverclient.ProofID, error) {
					return proverclient.ProofID{}, fmt.Errorf("%w: 6 signatures", proverclient.ErrNoBucketFits)
				},
				get: func(int, proverclient.ProofID) (proverclient.ProofJob, error) { return proverclient.ProofJob{}, nil },
			},
			wantErr:          proverclient.ErrNoBucketFits,
			wantNotPermanent: true,
			wantSubmits:      1,
		},
		{
			name: "a key mismatch returns at once, not permanent",
			fake: &proofClientFake{
				submit: func(int) (proverclient.ProofID, error) {
					return proverclient.ProofID{}, fmt.Errorf("%w: bucket 4", proverclient.ErrVKMismatch)
				},
				get: func(int, proverclient.ProofID) (proverclient.ProofJob, error) { return proverclient.ProofJob{}, nil },
			},
			wantErr:          proverclient.ErrVKMismatch,
			wantNotPermanent: true,
			wantSubmits:      1,
		},
		{
			name: "queue full backs off and resubmits",
			fake: &proofClientFake{
				submit: func(call int) (proverclient.ProofID, error) {
					if call == 1 {
						return proverclient.ProofID{}, proverclient.ErrQueueFull
					}
					return id, nil
				},
				get: func(int, proverclient.ProofID) (proverclient.ProofJob, error) {
					return proverclient.ProofJob{ID: id, Status: proverclient.StatusDone, Result: &done}, nil
				},
			},
			wantSubmits: 2,
		},
		{
			name: "store unavailable backs off and resubmits",
			fake: &proofClientFake{
				submit: func(call int) (proverclient.ProofID, error) {
					if call == 1 {
						return proverclient.ProofID{}, proverclient.ErrStoreUnavailable
					}
					return id, nil
				},
				get: func(int, proverclient.ProofID) (proverclient.ProofJob, error) {
					return proverclient.ProofJob{ID: id, Status: proverclient.StatusDone, Result: &done}, nil
				},
			},
			wantSubmits: 2,
		},
		{
			name: "store unavailable while polling keeps polling without resubmitting",
			fake: &proofClientFake{
				submit: func(int) (proverclient.ProofID, error) { return id, nil },
				get: func(call int, _ proverclient.ProofID) (proverclient.ProofJob, error) {
					if call <= 2 {
						return proverclient.ProofJob{}, proverclient.ErrStoreUnavailable
					}
					return proverclient.ProofJob{ID: id, Status: proverclient.StatusDone, Result: &done}, nil
				},
			},
			wantSubmits: 1,
		},
		{
			name: "not found resubmits",
			fake: &proofClientFake{
				submit: func(int) (proverclient.ProofID, error) { return id, nil },
				get: func(call int, _ proverclient.ProofID) (proverclient.ProofJob, error) {
					if call == 1 {
						return proverclient.ProofJob{}, proverclient.ErrNotFound
					}
					return proverclient.ProofJob{ID: id, Status: proverclient.StatusDone, Result: &done}, nil
				},
			},
			wantSubmits: 2,
		},
		{
			name: "transient failure resubmits",
			fake: &proofClientFake{
				submit: func(int) (proverclient.ProofID, error) { return id, nil },
				get: func(call int, _ proverclient.ProofID) (proverclient.ProofJob, error) {
					if call == 1 {
						return proverclient.ProofJob{ID: id, Status: proverclient.StatusFailed, Class: proverclient.FailureTransient, Cause: "timeout"}, nil
					}
					return proverclient.ProofJob{ID: id, Status: proverclient.StatusDone, Result: &done}, nil
				},
			},
			wantSubmits: 2,
		},
		{
			name: "internal failure is permanent",
			fake: &proofClientFake{
				submit: func(int) (proverclient.ProofID, error) { return id, nil },
				get: func(int, proverclient.ProofID) (proverclient.ProofJob, error) {
					return proverclient.ProofJob{ID: id, Status: proverclient.StatusFailed, Class: proverclient.FailureInternal, Cause: "verify"}, nil
				},
			},
			wantErr:     ErrPermanentRelayFailure,
			wantSubmits: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			result, err := submitAndAwaitProofWithTiming(ctx, tt.fake, nil, time.Millisecond, time.Millisecond)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("error = %v, want %v", err, tt.wantErr)
				}
				if tt.wantNotPermanent && errors.Is(err, ErrPermanentRelayFailure) {
					t.Fatalf("error = %v is permanent", err)
				}
			} else if err != nil || result.Bucket != done.Bucket {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if tt.fake.submitCalls != tt.wantSubmits {
				t.Fatalf("SubmitProof calls = %d, want %d", tt.fake.submitCalls, tt.wantSubmits)
			}
		})
	}
}

func TestNewOneShotWorker_UsesWaitProof(t *testing.T) {
	id := proverclient.ProofID{1}
	fake := &proofClientFake{
		submit: func(int) (proverclient.ProofID, error) { return id, nil },
		get: func(int, proverclient.ProofID) (proverclient.ProofJob, error) {
			return proverclient.ProofJob{}, errors.New("unexpected GetProof call")
		},
		wait: func(context.Context, proverclient.ProofID) (proverclient.ProofResult, error) {
			return proverclient.ProofResult{Bucket: 4}, nil
		},
	}
	worker := NewOneShotWorker(nil, fake, ProofTimeouts{Other: time.Minute})
	result, err := worker.generateProof(context.Background(), nil)
	if err != nil || result.Bucket != 4 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if fake.waitCalls != 1 || fake.getCalls != 0 {
		t.Fatalf("WaitProof/GetProof calls = %d/%d, want 1/0", fake.waitCalls, fake.getCalls)
	}
}

func TestSubmitAndWaitProof_TransientFailureResubmits(t *testing.T) {
	id := proverclient.ProofID{1}
	fake := &proofClientFake{
		submit: func(int) (proverclient.ProofID, error) { return id, nil },
		get: func(int, proverclient.ProofID) (proverclient.ProofJob, error) {
			return proverclient.ProofJob{}, errors.New("unexpected GetProof call")
		},
	}
	var waits int
	fake.wait = func(context.Context, proverclient.ProofID) (proverclient.ProofResult, error) {
		waits++
		if waits == 1 {
			return proverclient.ProofResult{}, &proverclient.ErrProofFailed{ID: id, Class: proverclient.FailureTransient, Cause: "timeout"}
		}
		return proverclient.ProofResult{Bucket: 4}, nil
	}
	result, err := submitAndWaitProof(context.Background(), fake, nil)
	if err != nil || result.Bucket != 4 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if fake.submitCalls != 2 || fake.waitCalls != 2 {
		t.Fatalf("SubmitProof/WaitProof calls = %d/%d, want 2/2", fake.submitCalls, fake.waitCalls)
	}
}

// wedgedProver accepts a submit and never answers a poll until the caller's
// context ends, then fails the way the real client does when the transport gives
// up: as an unreachable prover.
type wedgedProver struct{ proofClientFake }

func (*wedgedProver) GetProof(ctx context.Context, _ proverclient.ProofID) (proverclient.ProofJob, error) {
	<-ctx.Done()
	return proverclient.ProofJob{}, proverclient.ErrStoreUnavailable
}

// Shutdown cancels the relay context; a poll stuck on the prover must end with it,
// and say so, rather than look like an outage to wait out (#594 item 4).
func TestSubmitAndAwaitProof_EndsWithTheRelayContext(t *testing.T) {
	p := &wedgedProver{proofClientFake{submit: func(int) (proverclient.ProofID, error) { return proverclient.ProofID{1}, nil }}}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	done := make(chan error, 1)
	go func() {
		_, err := submitAndAwaitProofWithTiming(ctx, p, nil, time.Millisecond, time.Millisecond)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the poll outlived the cancelled relay context")
	}
}

// A prover that never delivers must not hold a one-shot command (and its signer
// lock) forever: the proof budget ends the wait with ErrProofTimeout (#594 item 2).
func TestOneShotAwaitProof_GivesUpAfterTheBudget(t *testing.T) {
	p := &proofClientFake{
		submit: func(int) (proverclient.ProofID, error) { return proverclient.ProofID{1}, nil },
		wait: func(ctx context.Context, _ proverclient.ProofID) (proverclient.ProofResult, error) {
			<-ctx.Done()
			return proverclient.ProofResult{}, ctx.Err()
		},
	}
	start := time.Now()
	_, err := oneShotAwaitProof(ProofTimeouts{Other: 100 * time.Millisecond})(context.Background(), p, nil)
	if !errors.Is(err, ErrProofTimeout) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want ErrProofTimeout wrapping context.DeadlineExceeded", err)
	}
	if !strings.Contains(err.Error(), "100ms") {
		t.Errorf("err = %v, want the budget in the message", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("returned after %s", d)
	}
}

// Ctrl-C is the operator's choice, not a timeout: it must not read as one.
func TestOneShotAwaitProof_ACancelledCommandIsNotATimeout(t *testing.T) {
	p := &proofClientFake{
		submit: func(int) (proverclient.ProofID, error) { return proverclient.ProofID{1}, nil },
		wait: func(ctx context.Context, _ proverclient.ProofID) (proverclient.ProofResult, error) {
			<-ctx.Done()
			return proverclient.ProofResult{}, ctx.Err()
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	_, err := oneShotAwaitProof(ProofTimeouts{Other: time.Minute})(ctx, p, nil)
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrProofTimeout) {
		t.Fatalf("err = %v, want context.Canceled and not ErrProofTimeout", err)
	}
}

func TestOneShotAwaitProof_AProofWithinTheBudgetIsReturned(t *testing.T) {
	p := &proofClientFake{
		submit: func(int) (proverclient.ProofID, error) { return proverclient.ProofID{1}, nil },
		wait: func(context.Context, proverclient.ProofID) (proverclient.ProofResult, error) {
			return proverclient.ProofResult{Bucket: 4}, nil
		},
	}
	result, err := oneShotAwaitProof(ProofTimeouts{Other: time.Minute})(context.Background(), p, nil)
	if err != nil || result.Bucket != 4 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

// ---- relay-loop proof budget (#606 P1-3) --------------------------------------

// stuckJobProver accepts the job and then reports it in progress forever: a prover
// wedged on the job, or anything answering in its place on the plaintext gRPC
// connection.
func stuckJobProver(status proverclient.Status) *proofClientFake {
	return &proofClientFake{
		submit: func(int) (proverclient.ProofID, error) { return proverclient.ProofID{1}, nil },
		get: func(int, proverclient.ProofID) (proverclient.ProofJob, error) {
			return proverclient.ProofJob{Status: status}, nil
		},
	}
}

// proofBackstop is the parent context these tests give a proof wait. It only exists
// so that a wait with no bound of its own fails the test instead of hanging it: the
// budgets under test are all far below it.
const proofBackstop = 2 * time.Second

func generateProofWithBackstop(t *testing.T, w *Worker) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), proofBackstop)
	defer cancel()
	_, err := w.generateProof(ctx, nil)
	return err
}

// The relay loop waited on a proof until its context ended, and its context ends
// only at shutdown. A job stuck QUEUED or PROVING therefore held the batch, and the
// client-update lock the batch holds, for as long as the process ran.
func TestRelayAwaitProof_GivesUpOnAStuckJob(t *testing.T) {
	for _, status := range []proverclient.Status{proverclient.StatusQueued, proverclient.StatusProving} {
		t.Run(string(status), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), proofBackstop)
			defer cancel()
			_, err := relayAwaitProof(ProofTimeouts{Other: 50 * time.Millisecond})(ctx, stuckJobProver(status), nil)
			if !errors.Is(err, ErrProofTimeout) || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("err = %v, want ErrProofTimeout wrapping context.DeadlineExceeded", err)
			}
			if !strings.Contains(err.Error(), "50ms") {
				t.Errorf("err = %v, want the budget in the message", err)
			}
			// The next attempt may well succeed: the prover can be restarted or the
			// job can finish. Permanent would drop the packets riding on the update.
			if errors.Is(err, ErrPermanentRelayFailure) {
				t.Fatalf("err = %v is permanent; a timed-out proof must be retried", err)
			}
		})
	}
}

// Shutdown is not a timeout, and must not be reported as one.
func TestRelayAwaitProof_ShutdownIsNotATimeout(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	_, err := relayAwaitProof(ProofTimeouts{Other: time.Minute})(ctx, stuckJobProver(proverclient.StatusProving), nil)
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrProofTimeout) {
		t.Fatalf("err = %v, want context.Canceled and not ErrProofTimeout", err)
	}
}

func TestRelayAwaitProof_AProofWithinTheBudgetIsReturned(t *testing.T) {
	p := &proofClientFake{
		submit: func(int) (proverclient.ProofID, error) { return proverclient.ProofID{1}, nil },
		get: func(int, proverclient.ProofID) (proverclient.ProofJob, error) {
			return proverclient.ProofJob{Status: proverclient.StatusDone, Result: &proverclient.ProofResult{Bucket: 4}}, nil
		},
	}
	result, err := relayAwaitProof(ProofTimeouts{Other: time.Minute})(context.Background(), p, nil)
	if err != nil || result.Bucket != 4 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

// Every way of getting a relay-loop worker waits on the prover with a bound, so a
// constructor added later, or a caller that forgets the setter, cannot bring the
// unbounded wait back.
func TestEveryRelayWorkerBoundsTheProofWait(t *testing.T) {
	saved := defaultProofTimeouts
	defaultProofTimeouts = ProofTimeouts{Other: 50 * time.Millisecond}
	t.Cleanup(func() { defaultProofTimeouts = saved })

	p := stuckJobProver(proverclient.StatusProving)
	pending, err := NewWithPendingState(nil, p, DefaultConfig(), t.TempDir())
	if err != nil {
		t.Fatalf("NewWithPendingState: %v", err)
	}
	unset := New(nil, p, DefaultConfig())
	unset.SetRelayProofTimeouts(ProofTimeouts{})
	set := New(nil, p, DefaultConfig())
	set.SetRelayProofTimeouts(ProofTimeouts{Other: 30 * time.Millisecond})

	for _, tc := range []struct {
		name   string
		worker *Worker
		budget string
	}{
		{"NewWorker", NewWorker(nil, p), "50ms"},
		{"zero Worker", &Worker{Prover: p}, "50ms"},
		{"New", New(nil, p, DefaultConfig()).worker, "50ms"},
		{"NewWithPendingState", pending.worker, "50ms"},
		{"SetRelayProofTimeouts(zero) keeps the default", unset.worker, "50ms"},
		{"SetRelayProofTimeouts", set.worker, "30ms"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := generateProofWithBackstop(t, tc.worker)
			if !errors.Is(err, ErrProofTimeout) || !strings.Contains(err.Error(), tc.budget) {
				t.Fatalf("err = %v, want ErrProofTimeout after %s", err, tc.budget)
			}
		})
	}
}

// The wait takes the budget of the bucket the prover will pad these signatures to,
// asked for with the real signer count, so a small bucket is not held to a large
// bucket's budget or the other way round.
func TestRelayAwaitProof_TakesTheBudgetOfTheProofsBucket(t *testing.T) {
	budgets := ProofTimeouts{ByBucket: map[int]time.Duration{4: 20 * time.Millisecond, 16: 60 * time.Millisecond}, Other: 40 * time.Millisecond}
	for _, tc := range []struct {
		bucket int
		want   string
	}{
		{4, "20ms, bucket 4"},
		{16, "60ms, bucket 16"},
		// No served bucket fits: Other, and the timeout says so instead of "bucket 0".
		{-1, "40ms, bucket unknown"},
	} {
		t.Run(fmt.Sprint(tc.bucket), func(t *testing.T) {
			p := stuckJobProver(proverclient.StatusProving)
			p.bucket = tc.bucket
			ctx, cancel := context.WithTimeout(context.Background(), proofBackstop)
			defer cancel()
			_, err := relayAwaitProof(budgets)(ctx, p, make([]proverclient.ValidatorSignature, 3))
			if !errors.Is(err, ErrProofTimeout) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want ErrProofTimeout after %s", err, tc.want)
			}
			if p.bucketAsked != 3 {
				t.Errorf("BucketFor asked for %d signers, want 3", p.bucketAsked)
			}
		})
	}
}
