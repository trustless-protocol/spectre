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

	submitCalls int
	getCalls    int
	waitCalls   int
}

func (f *proofClientFake) SubmitProof(context.Context, []proverclient.ValidatorSignature) (proverclient.ProofID, error) {
	f.submitCalls++
	return f.submit(f.submitCalls)
}

func (*proofClientFake) MaxBucket() int { return 4 }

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
	worker := NewOneShotWorker(nil, fake, time.Minute)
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
	_, err := oneShotAwaitProof(100*time.Millisecond)(context.Background(), p, nil)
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
	_, err := oneShotAwaitProof(time.Minute)(ctx, p, nil)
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
	result, err := oneShotAwaitProof(time.Minute)(context.Background(), p, nil)
	if err != nil || result.Bucket != 4 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}
