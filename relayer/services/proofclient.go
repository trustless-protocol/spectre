package services

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"relayer/proverclient"
)

// proofPollInterval paces GetProof polling while a prove (seconds to ~10s)
// runs; proofRetryBackoff spaces retries on ErrQueueFull/ErrStoreUnavailable.
const (
	proofPollInterval = 500 * time.Millisecond
	proofRetryBackoff = 2 * time.Second
)

// awaitProofFunc waits for one proof of sigs.
type awaitProofFunc func(context.Context, Prover, []proverclient.ValidatorSignature) (proverclient.ProofResult, error)

// submitAndAwaitProof drives the async prover API from a synchronous relay
// step: submit, then poll GetProof on the relayer's cadence until the job
// finishes or ctx expires. Retry policy lives here — the prover never
// retries — and follows this error table:
//
//	ErrInvalidInput      → permanent: same input fails the same way
//	ErrQueueFull         → backoff and resubmit
//	ErrStoreUnavailable  → backoff and resubmit
//	ErrNoBucketFits,     → return, not permanent: the next attempt selects
//	ErrVKMismatch,         again, or finds the prover fixed or replaced
//	ErrCurveMismatch
//	failed{transient}    → resubmit (deterministic id, no duplicate prove)
//	failed{internal}     → permanent: circuit/artifact bug, a human must look
//	not_found            → resubmit (TTL collected it, or the prover restarted)
//
// A GetProof that cannot reach the prover (ErrStoreUnavailable) is not in the table
// because it is not an outcome: it keeps polling until ctx expires. The prover is a
// separate process, so a restart or a dropped connection mid-poll is routine; the job
// id is deterministic and a restarted prover answers not_found, which resubmits.
func submitAndAwaitProof(ctx context.Context, p Prover, sigs []proverclient.ValidatorSignature) (proverclient.ProofResult, error) {
	return submitAndAwaitProofWithTiming(ctx, p, sigs, proofPollInterval, proofRetryBackoff)
}

func submitAndAwaitProofWithTiming(
	ctx context.Context,
	p Prover,
	sigs []proverclient.ValidatorSignature,
	pollInterval time.Duration,
	retryBackoff time.Duration,
) (proverclient.ProofResult, error) {
	id, err := submitProofWithBackoffTiming(ctx, p, sigs, retryBackoff)
	if err != nil {
		return proverclient.ProofResult{}, err
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	unreachable := false
	for {
		job, err := p.GetProof(ctx, id)
		if err != nil && ctx.Err() != nil {
			// Cancelled (shutdown) or out of time, possibly mid-RPC: that is the
			// answer, not "prover unreachable".
			return proverclient.ProofResult{}, ctx.Err()
		}
		if unreachable && !errors.Is(err, proverclient.ErrStoreUnavailable) {
			unreachable = false
			log.Printf("[prover] proof_id=%s prover reachable again", id)
		}
		switch {
		case errors.Is(err, proverclient.ErrStoreUnavailable):
			// Said once per outage, not once per poll.
			if !unreachable {
				unreachable = true
				log.Printf("WARN [prover] proof_id=%s unreachable while polling, retrying: %v", id, err)
			}
		case errors.Is(err, proverclient.ErrNotFound):
			log.Printf("WARN [prover] proof_id=%s not found (TTL or prover restart), resubmitting", id)
			if id, err = submitProofWithBackoffTiming(ctx, p, sigs, retryBackoff); err != nil {
				return proverclient.ProofResult{}, err
			}
		case err != nil:
			return proverclient.ProofResult{}, fmt.Errorf("get proof %s: %w", id, err)
		case job.Status == proverclient.StatusDone:
			return *job.Result, nil
		case job.Status == proverclient.StatusFailed && job.Class == proverclient.FailureTransient:
			log.Printf("WARN [prover] proof_id=%s failed transiently (%s), resubmitting", id, job.Cause)
			if id, err = submitProofWithBackoffTiming(ctx, p, sigs, retryBackoff); err != nil {
				return proverclient.ProofResult{}, err
			}
		case job.Status == proverclient.StatusFailed:
			return proverclient.ProofResult{}, fmt.Errorf("proof %s failed (%s): %s: %w",
				id, job.Class, job.Cause, ErrPermanentRelayFailure)
		}
		select {
		case <-ctx.Done():
			return proverclient.ProofResult{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

// submitAndWaitProof is the one-shot CLI twin of submitAndAwaitProof. It uses
// Service.WaitProof instead of importing the relay loop's polling cadence, but
// applies the same retry table by inspecting ErrProofFailed.
func submitAndWaitProof(ctx context.Context, p Prover, sigs []proverclient.ValidatorSignature) (proverclient.ProofResult, error) {
	for {
		id, err := submitProofWithBackoff(ctx, p, sigs)
		if err != nil {
			return proverclient.ProofResult{}, err
		}
		result, err := p.WaitProof(ctx, id)
		if err == nil {
			return result, nil
		}
		var failed *proverclient.ErrProofFailed
		switch {
		case errors.Is(err, proverclient.ErrNotFound):
			log.Printf("WARN [prover] proof_id=%s not found (TTL or prover restart), resubmitting", id)
			continue
		case errors.As(err, &failed) && failed.Class == proverclient.FailureTransient:
			log.Printf("WARN [prover] proof_id=%s failed transiently (%s), resubmitting", id, failed.Cause)
			continue
		case errors.As(err, &failed):
			return proverclient.ProofResult{}, fmt.Errorf("%v: %w", failed, ErrPermanentRelayFailure)
		default:
			return proverclient.ProofResult{}, fmt.Errorf("wait proof %s: %w", id, err)
		}
	}
}

// ErrProofTimeout marks a proof wait that ran out of its budget. It is not
// permanent: the relay loop tries again on its own cadence, and a one-shot command
// reports it and exits.
var ErrProofTimeout = errors.New("no proof within the proof timeout")

// relayAwaitProof bounds submitAndAwaitProof by the budget of the proof's bucket, for
// the relay loop.
//
// The relay loop's context ends only at shutdown, so without a budget a job the
// prover never finished (stuck queued or proving, or a prover that went away and
// never came back) held the batch, and the client-update lock the batch holds, for
// as long as the process ran (#606 P1-3). A timed-out wait is transient: the batch
// re-queues its packets, and the expiry refresh and the periodic rotation back off
// and try again.
//
// Giving up does lose the job. Every relay update proves the latest source block, so
// a retry carries new signatures and gets a new job id, and the prover cannot be told
// to drop the old one: its worker may still spend a prove on it. A prover that needs
// longer than the budget therefore never lands a relay proof, where without a budget
// it landed late. Each budget must exceed the slowest expected proof of its bucket,
// queueing included.
func relayAwaitProof(budgets ProofTimeouts) awaitProofFunc {
	return boundProofWait(budgets, submitAndAwaitProof)
}

// oneShotAwaitProof bounds submitAndWaitProof by budget, for operator commands.
//
// Those commands run on a context with no deadline, and submitAndWaitProof waits
// out an unreachable prover, so a prover that died mid-proof and never came back
// left the command waiting forever while it held the signer lock.
func oneShotAwaitProof(budgets ProofTimeouts) awaitProofFunc {
	return boundProofWait(budgets, submitAndWaitProof)
}

// boundProofWait gives each call to await at most the budget of the bucket the prover
// will pad its signatures to (Prover.BucketFor). The zero ProofTimeouts is the default
// table: nothing waits on the prover without a bound.
//
// The budget covers the proof alone, not the transaction after it: a deadline
// around the whole step could end it after a transaction was broadcast, reporting a
// failure for a transaction that still lands.
func boundProofWait(budgets ProofTimeouts, await awaitProofFunc) awaitProofFunc {
	budgets = budgets.orDefaults()
	return func(ctx context.Context, p Prover, sigs []proverclient.ValidatorSignature) (proverclient.ProofResult, error) {
		bucket := p.BucketFor(len(sigs))
		budget := budgets.For(bucket)
		proofCtx, cancel := context.WithTimeout(ctx, budget)
		defer cancel()
		result, err := await(proofCtx, p, sigs)
		if err != nil && ctx.Err() == nil && errors.Is(proofCtx.Err(), context.DeadlineExceeded) {
			return proverclient.ProofResult{}, fmt.Errorf("%w (%s, %s): %w", ErrProofTimeout, budget, bucketLabel(bucket), err)
		}
		return result, err
	}
}

// bucketLabel names bucket in a timeout: "bucket 16", or "bucket unknown" when no
// served bucket fits the signatures (Prover.BucketFor answered 0).
func bucketLabel(bucket int) string {
	if bucket <= 0 {
		return "bucket unknown"
	}
	return fmt.Sprintf("bucket %d", bucket)
}

func submitProofWithBackoff(ctx context.Context, p Prover, sigs []proverclient.ValidatorSignature) (proverclient.ProofID, error) {
	return submitProofWithBackoffTiming(ctx, p, sigs, proofRetryBackoff)
}

func submitProofWithBackoffTiming(
	ctx context.Context,
	p Prover,
	sigs []proverclient.ValidatorSignature,
	retryBackoff time.Duration,
) (proverclient.ProofID, error) {
	for {
		id, err := p.SubmitProof(ctx, sigs)
		if err != nil && ctx.Err() != nil {
			return proverclient.ProofID{}, ctx.Err()
		}
		var invalid *proverclient.ErrInvalidInput
		switch {
		case err == nil:
			return id, nil
		case errors.As(err, &invalid):
			// Deterministic rejection — retrying the same input is useless.
			return proverclient.ProofID{}, fmt.Errorf("submit proof: %v: %w", err, ErrPermanentRelayFailure)
		case errors.Is(err, proverclient.ErrNoBucketFits), errors.Is(err, proverclient.ErrVKMismatch),
			errors.Is(err, proverclient.ErrCurveMismatch):
			// The prover changed under a running relayer (SubmitProof re-reads Info).
			// The same signatures fail the same way, so do not loop here; nor is
			// anything wrong with the packets. The caller's next attempt selects under
			// the new MaxBucket, or re-checks the keys and resumes once they match.
			return proverclient.ProofID{}, fmt.Errorf("submit proof: %w", err)
		case errors.Is(err, proverclient.ErrQueueFull), errors.Is(err, proverclient.ErrStoreUnavailable):
			log.Printf("WARN [prover] submit backing off: %v", err)
			select {
			case <-ctx.Done():
				return proverclient.ProofID{}, ctx.Err()
			case <-time.After(retryBackoff):
			}
		default:
			return proverclient.ProofID{}, fmt.Errorf("submit proof: %w", err)
		}
	}
}
