// Package proverclient is the relayer's side of the proof service. The prover itself
// (circuits, engine, queue, store) lives in its own repository and process,
// spectre-prover (github.com/decentrio/spectre-prover, cmd/proverd), and nothing in
// this module imports gnark or ecip-gnark. This package holds:
//
//   - the vocabulary the relayer submits work and reads outcomes in (ValidatorSignature,
//     ProofID, ProofJob, ProofResult, the failure classes and the sentinel errors), so
//     the retry table in services/proofclient.go does not depend on the transport;
//   - Client, which speaks the prover's gRPC API (proverpb) and translates it into
//     that vocabulary;
//   - copies of the two prover-side checks the relayer's signature selection needs
//     before it sends anything: CheckCircuitEncoding and DummyKeySlot.
package proverclient

import (
	"encoding/hex"
	"errors"
	"fmt"
)

// Curve is the pairing curve of every proof this relayer sends on-chain, as the prover
// names it in Info. SignatureVerifier and its Groth16Verifier_N{N} check BLS12-381 proofs
// and nothing else, so a prover on another curve is refused (ErrCurveMismatch).
const Curve = "bls12-381"

// ProofLen is the length of a proof: Ar (96) ‖ Bs (192) ‖ Krs (96) ‖ C0 (96) ‖ C1 (96) ‖
// PoK (96), uncompressed BLS12-381 points. It is SignatureVerifier.PROOF_BYTES_LEN.
const ProofLen = 672

// ValidatorSignature is one slot of a proof batch: the Ed25519 signature a validator
// produced over its canonical vote bytes, plus the metadata the on-chain quorum check
// needs. It is the unit of data crossing the boundary between the relayer (which selects
// signatures) and the prover.
type ValidatorSignature struct {
	Signature   []byte // 64 bytes: R || S
	PublicKey   []byte // 32 bytes: compressed Ed25519 A
	SignedBytes []byte // Commit.VoteSignBytes(chainID, idx) — what was actually signed
	Index       int    // position in the validator set
	Power       int64  // voting power: used by the relayer's selection, never sent to the prover
	// Active distinguishes real signers (true) from deterministic dummy padding
	// (false). The relayer submits only real signers; padding slots appear only in a
	// proof result.
	Active bool
}

// ProofID identifies one proof job. The prover derives it, deterministically, from the
// circuit version and the signatures: submitting the same signatures again returns the
// same id and never proves twice, and a re-submit after a prover restart reproduces it.
type ProofID [32]byte

func (id ProofID) String() string { return hex.EncodeToString(id[:]) }

// Status is the lifecycle of a proof job:
//
//	queued → claimed → proving → done | failed
type Status string

const (
	StatusQueued  Status = "queued"
	StatusClaimed Status = "claimed"
	StatusProving Status = "proving"
	StatusDone    Status = "done"
	StatusFailed  Status = "failed"
)

// FailureClass tells the relayer what a failed job means for its retry policy — the
// prover itself never retries.
type FailureClass string

const (
	// FailureTransient covers timeouts and flaky backends: submitting the same
	// request again is reasonable.
	FailureTransient FailureClass = "transient"
	// FailureInternal covers circuit/artifact/assignment bugs: retrying is useless, a
	// human needs to look.
	FailureInternal FailureClass = "internal"
)

// ProofJob is what GetProof returns: the job's current status plus its result or
// failure, whichever applies.
type ProofJob struct {
	ID     ProofID
	Status Status
	Result *ProofResult // set when Status == done
	Class  FailureClass // set when Status == failed
	Cause  string       // set when Status == failed
}

// ProofResult is a finished Groth16 batch proof, shaped for the on-chain verifier
// dispatch: the bucket selects Groth16Verifier_N{bucket}, PaddedSigs carries the
// bucket-sized signer metadata that travels with the proof.
//
// Of each PaddedSigs slot only Index, PublicKey and Active are filled: they are what the
// on-chain call carries. The signature, the signed bytes and the voting power stay with
// the prover.
type ProofResult struct {
	Bucket     int
	PaddedSigs []ValidatorSignature
	// Proof is the `proof` argument of Groth16Verifier_N{Bucket}.verifyProof, ProofLen
	// bytes. The relayer passes it on unchanged (BatchProof.proof).
	Proof []byte
}

// ErrProofFailed is returned by WaitProof when the prover stored a terminal failure. The
// class remains machine-readable so one-shot callers can apply the same retry table as
// callers that poll GetProof directly.
type ErrProofFailed struct {
	ID    ProofID
	Class FailureClass
	Cause string
}

func (e *ErrProofFailed) Error() string {
	return fmt.Sprintf("proof %s failed (%s): %s", e.ID, e.Class, e.Cause)
}

// ErrInvalidInput reports a request the prover rejected at submit time. The input is
// wrong, not the system: submitting the same input again fails the same way.
type ErrInvalidInput struct {
	Reason string
	Slot   int // offending slot, -1 when the problem is not slot-specific
}

func (e *ErrInvalidInput) Error() string {
	if e.Slot >= 0 {
		return fmt.Sprintf("invalid input at slot %d: %s", e.Slot, e.Reason)
	}
	return "invalid input: " + e.Reason
}

// Port errors. The client returns these sentinel values (wrapped is fine) so the relay
// engine can classify an outcome without knowing the transport.
var (
	// ErrQueueFull: the prover's bounded queue rejected the job. The caller backs off;
	// nothing was silently dropped.
	ErrQueueFull = errors.New("proof queue full")
	// ErrNotFound: the prover has no entry for this id — never submitted,
	// TTL-collected, or lost to a restart. Re-submitting reproduces the id.
	ErrNotFound = errors.New("proof not found")
	// ErrStoreUnavailable: the prover cannot be reached, or its store cannot, right
	// now. The caller backs off and tries again.
	ErrStoreUnavailable = errors.New("proof store unavailable")
	// ErrNoBucketFits: the prover no longer serves a bucket as large as the signatures
	// selected under an older MaxBucket. Not permanent: MaxBucket already reflects the
	// prover's current set, so the next attempt selects within it.
	ErrNoBucketFits = errors.New("no bucket the prover serves fits the signatures")
	// ErrCurveMismatch: the prover proves on another curve than Curve, or does not say
	// (a proverd from before it reported one). No verifier this relayer submits to can
	// check its proofs, so the client refuses it until the prover is replaced.
	ErrCurveMismatch = errors.New("prover proves on another curve")
)
