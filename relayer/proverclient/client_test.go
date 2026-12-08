package proverclient

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"relayer/proverclient/proverpb"
)

// fakeProver is a scriptable ProverService.
type fakeProver struct {
	proverpb.UnimplementedProverServiceServer

	mu     sync.Mutex
	info   func(n int) (*proverpb.InfoResponse, error) // n is the 1-based call number
	submit func(*proverpb.SubmitProofRequest) (*proverpb.SubmitProofResponse, error)
	get    func(n int, req *proverpb.GetProofRequest) (*proverpb.GetProofResponse, error)

	infoCalls, getCalls int
	lastSubmit          *proverpb.SubmitProofRequest
}

func (f *fakeProver) Info(context.Context, *proverpb.InfoRequest) (*proverpb.InfoResponse, error) {
	f.mu.Lock()
	f.infoCalls++
	n := f.infoCalls
	f.mu.Unlock()
	return f.info(n)
}

func (f *fakeProver) SubmitProof(_ context.Context, req *proverpb.SubmitProofRequest) (*proverpb.SubmitProofResponse, error) {
	f.mu.Lock()
	f.lastSubmit = req
	f.mu.Unlock()
	return f.submit(req)
}

func (f *fakeProver) GetProof(_ context.Context, req *proverpb.GetProofRequest) (*proverpb.GetProofResponse, error) {
	f.mu.Lock()
	f.getCalls++
	n := f.getCalls
	f.mu.Unlock()
	return f.get(n, req)
}

func infoWith(buckets ...uint32) func(int) (*proverpb.InfoResponse, error) {
	return func(int) (*proverpb.InfoResponse, error) {
		resp := &proverpb.InfoResponse{Curve: Curve}
		for _, b := range buckets {
			resp.Buckets = append(resp.Buckets, &proverpb.BucketInfo{Bucket: b, VkSha256: make([]byte, 32)})
		}
		return resp, nil
	}
}

// connect serves f in memory and returns a connected, un-wrapped client connection.
func connect(t *testing.T, f *fakeProver) *grpc.ClientConn {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	proverpb.RegisterProverServiceServer(gs, f)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient("passthrough:///prover.test",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	return conn
}

// newClient builds a Client against f with a fast poll interval.
func newClient(t *testing.T, f *fakeProver) *Client {
	t.Helper()
	if f.info == nil {
		f.info = infoWith(4)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := New(ctx, connect(t, f), WithPollInterval(2*time.Millisecond))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// ---- New / Info ------------------------------------------------------------

func TestNew_MaxBucketIsTheLargestReportedBucket(t *testing.T) {
	f := &fakeProver{info: infoWith(4, 16, 8)}
	if got := newClient(t, f).MaxBucket(); got != 16 {
		t.Fatalf("MaxBucket = %d, want 16", got)
	}
}

// BucketFor applies the prover's padding rule to the buckets it serves, whatever order
// Info lists them in, so the relay picks the budget of the bucket that will be proved.
// A gap in the served set (no 8 here) sends 5..16 signers to 16.
func TestBucketFor_IsTheSmallestServedBucketThatFits(t *testing.T) {
	c := newClient(t, &fakeProver{info: infoWith(16, 4, 32)})
	for signers, want := range map[int]int{0: 4, 1: 4, 4: 4, 5: 16, 16: 16, 17: 32, 32: 32, 33: 0} {
		if got := c.BucketFor(signers); got != want {
			t.Errorf("BucketFor(%d) = %d, want %d", signers, got, want)
		}
	}
}

func TestNew_WaitsForAProverThatIsNotUpYet(t *testing.T) {
	f := &fakeProver{info: func(n int) (*proverpb.InfoResponse, error) {
		if n < 3 {
			return nil, status.Error(codes.Unavailable, "starting")
		}
		return infoWith(4)(n)
	}}
	c := newClient(t, f)
	if c.MaxBucket() != 4 {
		t.Fatalf("MaxBucket = %d, want 4", c.MaxBucket())
	}
	if f.infoCalls != 3 {
		t.Errorf("Info called %d times, want 3 (two refusals then success)", f.infoCalls)
	}
}

func TestNew_GivesUpWhenTheContextEndsAndNamesTheAddress(t *testing.T) {
	f := &fakeProver{info: func(int) (*proverpb.InfoResponse, error) { return nil, status.Error(codes.Unavailable, "down") }}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err := New(ctx, connect(t, f))
	if err == nil {
		t.Fatal("New succeeded against a prover that never answers")
	}
	if !strings.Contains(err.Error(), "prover.test") || !strings.Contains(err.Error(), "did not answer") {
		t.Fatalf("error %q should name the address and say the prover did not answer", err)
	}
}

func TestNew_AWrongPeerFailsAtOnceInsteadOfWaiting(t *testing.T) {
	f := &fakeProver{info: func(int) (*proverpb.InfoResponse, error) {
		return nil, status.Error(codes.Unimplemented, "not a prover")
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	if _, err := New(ctx, connect(t, f)); err == nil {
		t.Fatal("New succeeded against a peer without ProverService")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("took %s: a non-retryable code must not be waited out", time.Since(start))
	}
	if f.infoCalls != 1 {
		t.Errorf("Info called %d times, want 1", f.infoCalls)
	}
}

func TestNew_NoBucketsIsAnError(t *testing.T) {
	f := &fakeProver{info: infoWith()}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := New(ctx, connect(t, f)); err == nil || !strings.Contains(err.Error(), "no buckets") {
		t.Fatalf("err = %v, want a no-buckets error", err)
	}
}

// infoOnCurve reports bucket 4 and the given curve, as a proverd built for it would.
func infoOnCurve(curve string) func(int) (*proverpb.InfoResponse, error) {
	return func(int) (*proverpb.InfoResponse, error) {
		return &proverpb.InfoResponse{
			Curve:   curve,
			Buckets: []*proverpb.BucketInfo{{Bucket: 4, VkSha256: make([]byte, 32)}},
		}, nil
	}
}

// The verifiers this relayer submits to check BLS12-381 proofs only. A prover on another
// curve is refused when the relayer connects, and at once: waiting does not change it.
func TestNew_RefusesAProverOnAnotherCurve(t *testing.T) {
	f := &fakeProver{info: infoOnCurve("bn254")}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	_, err := New(ctx, connect(t, f))
	if !errors.Is(err, ErrCurveMismatch) {
		t.Fatalf("err = %v, want ErrCurveMismatch", err)
	}
	for _, want := range []string{"prover.test", "bn254", Curve} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to contain %q", err, want)
		}
	}
	if time.Since(start) > 2*time.Second || f.infoCalls != 1 {
		t.Fatalf("took %s and %d Info calls: a prover on another curve must not be waited out", time.Since(start), f.infoCalls)
	}
}

// A proverd from before the move to BLS12-381 does not know the curve field, so its
// Info leaves it empty. It proves on BN254.
func TestNew_RefusesAProverThatDoesNotReportItsCurve(t *testing.T) {
	f := &fakeProver{info: infoOnCurve("")}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := New(ctx, connect(t, f))
	if !errors.Is(err, ErrCurveMismatch) {
		t.Fatalf("err = %v, want ErrCurveMismatch", err)
	}
	if !strings.Contains(err.Error(), "does not report its curve") || !strings.Contains(err.Error(), "upgrade") {
		t.Fatalf("err = %v, want it to say the prover is too old", err)
	}
}

// The curve is checked against the prover that is about to prove, like the key pins:
// a proverd replaced under a running relayer is refused before it is sent anything.
func TestSubmitProof_RefusesAProverReplacedByOneOnAnotherCurve(t *testing.T) {
	f := &fakeProver{
		info: func(n int) (*proverpb.InfoResponse, error) {
			if n == 1 {
				return infoOnCurve(Curve)(n)
			}
			return infoOnCurve("bn254")(n)
		},
		submit: func(*proverpb.SubmitProofRequest) (*proverpb.SubmitProofResponse, error) {
			return &proverpb.SubmitProofResponse{ProofId: make([]byte, 32)}, nil
		},
	}
	c := newClient(t, f)
	_, err := c.SubmitProof(context.Background(), []ValidatorSignature{{Index: 1, Active: true}})
	if !errors.Is(err, ErrCurveMismatch) {
		t.Fatalf("err = %v, want ErrCurveMismatch", err)
	}
	if f.lastSubmit != nil {
		t.Error("the signatures were sent to a prover on another curve")
	}
	if c.MaxBucket() != 4 {
		t.Errorf("MaxBucket = %d after a refused Info, want it unchanged (4)", c.MaxBucket())
	}
}

// ---- SubmitProof -----------------------------------------------------------

func TestSubmitProof_SendsRealSignaturesAndReturnsTheID(t *testing.T) {
	want := ProofID{9, 8, 7}
	f := &fakeProver{submit: func(*proverpb.SubmitProofRequest) (*proverpb.SubmitProofResponse, error) {
		return &proverpb.SubmitProofResponse{ProofId: want[:]}, nil
	}}
	c := newClient(t, f)

	id, err := c.SubmitProof(context.Background(), []ValidatorSignature{
		{Signature: []byte{1}, PublicKey: []byte{2}, SignedBytes: []byte{3}, Index: 6, Power: 1000, Active: true},
		{Signature: []byte{4}, PublicKey: []byte{5}, SignedBytes: []byte{6}, Index: 11, Active: false},
	})
	if err != nil {
		t.Fatalf("SubmitProof: %v", err)
	}
	if id != want {
		t.Fatalf("id = %x, want %x", id, want)
	}
	got := f.lastSubmit.GetSignatures()
	if len(got) != 2 || got[0].Index != 6 || !got[0].Active || got[1].Index != 11 || got[1].Active ||
		got[0].Signature[0] != 1 || got[0].PublicKey[0] != 2 || got[0].SignedBytes[0] != 3 {
		t.Fatalf("server received %v", got)
	}
}

func TestSubmitProof_ErrorsAreTheRelayersOwnSentinels(t *testing.T) {
	cases := []struct {
		name  string
		code  codes.Code
		check func(error) bool
	}{
		{"invalid argument", codes.InvalidArgument, func(e error) bool {
			var inv *ErrInvalidInput
			return errors.As(e, &inv)
		}},
		{"resource exhausted", codes.ResourceExhausted, func(e error) bool { return errors.Is(e, ErrQueueFull) }},
		{"unavailable", codes.Unavailable, func(e error) bool { return errors.Is(e, ErrStoreUnavailable) }},
		{"deadline exceeded", codes.DeadlineExceeded, func(e error) bool { return errors.Is(e, ErrStoreUnavailable) }},
		{"anything else stays unclassified", codes.Internal, func(e error) bool {
			var inv *ErrInvalidInput
			return !errors.As(e, &inv) && !errors.Is(e, ErrQueueFull) &&
				!errors.Is(e, ErrStoreUnavailable) && !errors.Is(e, ErrNotFound)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeProver{submit: func(*proverpb.SubmitProofRequest) (*proverpb.SubmitProofResponse, error) {
				return nil, status.Error(tc.code, "boom")
			}}
			_, err := newClient(t, f).SubmitProof(context.Background(), nil)
			if err == nil || !tc.check(err) {
				t.Fatalf("err = %v does not have the expected classification", err)
			}
		})
	}
}

func TestSubmitProof_InvalidInputRecoversTheSlotAndReason(t *testing.T) {
	f := &fakeProver{submit: func(*proverpb.SubmitProofRequest) (*proverpb.SubmitProofResponse, error) {
		return nil, status.Error(codes.InvalidArgument, "invalid input at slot 3: signature does not verify")
	}}
	_, err := newClient(t, f).SubmitProof(context.Background(), nil)
	var inv *ErrInvalidInput
	if !errors.As(err, &inv) || inv.Slot != 3 || inv.Reason != "signature does not verify" {
		t.Fatalf("err = %v, want ErrInvalidInput{Slot: 3, Reason: signature does not verify}", err)
	}

	f.submit = func(*proverpb.SubmitProofRequest) (*proverpb.SubmitProofResponse, error) {
		return nil, status.Error(codes.InvalidArgument, "invalid input: no signatures provided")
	}
	_, err = newClient(t, f).SubmitProof(context.Background(), nil)
	if !errors.As(err, &inv) || inv.Slot != -1 || !strings.Contains(inv.Reason, "no signatures provided") {
		t.Fatalf("err = %v, want a slot-less ErrInvalidInput", err)
	}
}

func TestSubmitProof_ANegativeIndexIsRefusedBeforeItCanWrapAround(t *testing.T) {
	f := &fakeProver{submit: func(*proverpb.SubmitProofRequest) (*proverpb.SubmitProofResponse, error) {
		t.Fatal("the request must not reach the prover")
		return nil, nil
	}}
	_, err := newClient(t, f).SubmitProof(context.Background(), []ValidatorSignature{{Index: 1}, {Index: -1}})
	var inv *ErrInvalidInput
	if !errors.As(err, &inv) || inv.Slot != 1 {
		t.Fatalf("err = %v, want ErrInvalidInput at slot 1", err)
	}
}

func TestSubmitProof_ABadProofIDLengthIsAnError(t *testing.T) {
	f := &fakeProver{submit: func(*proverpb.SubmitProofRequest) (*proverpb.SubmitProofResponse, error) {
		return &proverpb.SubmitProofResponse{ProofId: []byte{1, 2, 3}}, nil
	}}
	if _, err := newClient(t, f).SubmitProof(context.Background(), nil); err == nil {
		t.Fatal("a 3-byte proof id was accepted")
	}
}

// ---- GetProof --------------------------------------------------------------

// proofBytes is ProofLen bytes that all differ from their neighbours. No verifier
// accepts it; the client only has to carry every byte over.
func proofBytes() []byte {
	b := make([]byte, ProofLen)
	for i := range b {
		b[i] = byte(i + 1)
	}
	return b
}

func goodResult(bucket int) *proverpb.ProofResult {
	r := &proverpb.ProofResult{Bucket: uint32(bucket), Proof: proofBytes()}
	for i := 0; i < bucket; i++ {
		pk := make([]byte, 32)
		pk[0] = byte(i + 1)
		r.PaddedSigners = append(r.PaddedSigners, &proverpb.PaddedSigner{Index: uint32(i), PublicKey: pk, Active: i < bucket-1})
	}
	return r
}

func getReturning(resp *proverpb.GetProofResponse) func(int, *proverpb.GetProofRequest) (*proverpb.GetProofResponse, error) {
	return func(_ int, req *proverpb.GetProofRequest) (*proverpb.GetProofResponse, error) {
		out := proto.Clone(resp).(*proverpb.GetProofResponse)
		out.ProofId = req.ProofId
		return out, nil
	}
}

func TestGetProof_StatusesMapAndInFlightCarriesNoResult(t *testing.T) {
	for wire, want := range map[proverpb.JobStatus]Status{
		proverpb.JobStatus_JOB_STATUS_QUEUED:  StatusQueued,
		proverpb.JobStatus_JOB_STATUS_CLAIMED: StatusClaimed,
		proverpb.JobStatus_JOB_STATUS_PROVING: StatusProving,
	} {
		f := &fakeProver{get: getReturning(&proverpb.GetProofResponse{Status: wire})}
		job, err := newClient(t, f).GetProof(context.Background(), ProofID{1})
		if err != nil || job.Status != want || job.Result != nil {
			t.Errorf("%v: job=%+v err=%v, want status %s and no result", wire, job, err, want)
		}
	}
}

func TestGetProof_DoneDecodesTheFullProof(t *testing.T) {
	f := &fakeProver{get: getReturning(&proverpb.GetProofResponse{Status: proverpb.JobStatus_JOB_STATUS_DONE, Result: goodResult(4)})}
	job, err := newClient(t, f).GetProof(context.Background(), ProofID{1})
	if err != nil {
		t.Fatalf("GetProof: %v", err)
	}
	r := job.Result
	if job.Status != StatusDone || r == nil || r.Bucket != 4 || len(r.PaddedSigs) != 4 {
		t.Fatalf("job = %+v", job)
	}
	if !bytes.Equal(r.Proof, proofBytes()) {
		t.Errorf("proof = %x, want the %d bytes the prover sent", r.Proof, ProofLen)
	}
	if s := r.PaddedSigs[2]; s.Index != 2 || s.PublicKey[0] != 3 || !s.Active {
		t.Errorf("padded signer 2 = %+v", s)
	}
	if r.PaddedSigs[3].Active {
		t.Error("the last padded signer was marked inactive on the wire")
	}
}

func TestGetProof_NeverReturnsAMalformedProof(t *testing.T) {
	mutate := func(f func(r *proverpb.ProofResult)) *proverpb.GetProofResponse {
		r := goodResult(4)
		f(r)
		return &proverpb.GetProofResponse{Status: proverpb.JobStatus_JOB_STATUS_DONE, Result: r}
	}
	cases := map[string]*proverpb.GetProofResponse{
		"done without a result":  {Status: proverpb.JobStatus_JOB_STATUS_DONE},
		"zero bucket":            mutate(func(r *proverpb.ProofResult) { r.Bucket = 0 }),
		"too few padded signers": mutate(func(r *proverpb.ProofResult) { r.PaddedSigners = r.PaddedSigners[:3] }),
		"short public key":       mutate(func(r *proverpb.ProofResult) { r.PaddedSigners[1].PublicKey = []byte{1} }),
		"no proof":               mutate(func(r *proverpb.ProofResult) { r.Proof = nil }),
		"one byte short":         mutate(func(r *proverpb.ProofResult) { r.Proof = r.Proof[:ProofLen-1] }),
		"one byte long":          mutate(func(r *proverpb.ProofResult) { r.Proof = append(r.Proof, 0) }),
		// The BN254 layout the verifiers took before the move to BLS12-381.
		"448-byte proof":         mutate(func(r *proverpb.ProofResult) { r.Proof = make([]byte, 448) }),
		"unspecified job status": {Status: proverpb.JobStatus_JOB_STATUS_UNSPECIFIED},
	}
	for name, resp := range cases {
		t.Run(name, func(t *testing.T) {
			f := &fakeProver{get: getReturning(resp)}
			job, err := newClient(t, f).GetProof(context.Background(), ProofID{1})
			if err == nil {
				t.Fatalf("accepted: %+v", job)
			}
			if errors.Is(err, ErrNotFound) || errors.Is(err, ErrStoreUnavailable) {
				t.Fatalf("a protocol violation must not read as a retryable condition: %v", err)
			}
		})
	}
}

// A proverd from before the move to BLS12-381 sent the proof in fields 3 to 5, as
// 32-byte words. Those numbers are retired, so this client reads such a result as
// having no proof and refuses it instead of sending a misread one on-chain. (The curve
// check refuses that prover first; this is what holds if it is ever reached.)
func TestResultFromWire_AResultInTheBN254FieldsHasNoProof(t *testing.T) {
	var wire []byte
	wire = protowire.AppendTag(wire, 1, protowire.VarintType) // bucket
	wire = protowire.AppendVarint(wire, 4)
	for i := 0; i < 4; i++ { // padded_signers
		signer, err := proto.Marshal(&proverpb.PaddedSigner{Index: uint32(i), PublicKey: make([]byte, 32), Active: true})
		if err != nil {
			t.Fatal(err)
		}
		wire = protowire.AppendTag(wire, 2, protowire.BytesType)
		wire = protowire.AppendBytes(wire, signer)
	}
	word := bytes.Repeat([]byte{0x11}, 32)
	for field, words := range map[protowire.Number]int{3: 8, 4: 4, 5: 2} { // proof, commitments, commitment_pok
		for i := 0; i < words; i++ {
			wire = protowire.AppendTag(wire, field, protowire.BytesType)
			wire = protowire.AppendBytes(wire, word)
		}
	}

	var result proverpb.ProofResult
	if err := proto.Unmarshal(wire, &result); err != nil {
		t.Fatalf("unmarshal the old layout: %v", err)
	}
	if result.GetBucket() != 4 || len(result.GetPaddedSigners()) != 4 {
		t.Fatalf("the fields both layouts share were not read: %+v", &result)
	}
	if len(result.GetProof()) != 0 {
		t.Fatalf("read %d proof bytes out of the retired fields", len(result.GetProof()))
	}
	if _, err := resultFromWire(&result); err == nil || !strings.Contains(err.Error(), "proof is 0 bytes") {
		t.Fatalf("err = %v, want the proof refused as 0 bytes", err)
	}
}

func TestGetProof_AnAnswerForAnotherProofIsRefused(t *testing.T) {
	f := &fakeProver{get: func(int, *proverpb.GetProofRequest) (*proverpb.GetProofResponse, error) {
		return &proverpb.GetProofResponse{ProofId: make([]byte, 32), Status: proverpb.JobStatus_JOB_STATUS_QUEUED}, nil
	}}
	if _, err := newClient(t, f).GetProof(context.Background(), ProofID{1}); err == nil {
		t.Fatal("accepted a response for a different proof id")
	}
}

func TestGetProof_FailedIsAJobNotAnError(t *testing.T) {
	for _, tc := range []struct {
		wire proverpb.FailureClass
		want FailureClass
	}{
		{proverpb.FailureClass_FAILURE_CLASS_TRANSIENT, FailureTransient},
		{proverpb.FailureClass_FAILURE_CLASS_INTERNAL, FailureInternal},
		// Unknown must read as the non-retryable class.
		{proverpb.FailureClass_FAILURE_CLASS_UNSPECIFIED, FailureInternal},
		{proverpb.FailureClass(99), FailureInternal},
	} {
		f := &fakeProver{get: getReturning(&proverpb.GetProofResponse{
			Status: proverpb.JobStatus_JOB_STATUS_FAILED, FailureClass: tc.wire, FailureCause: "deadline",
		})}
		job, err := newClient(t, f).GetProof(context.Background(), ProofID{1})
		if err != nil || job.Status != StatusFailed || job.Class != tc.want || job.Cause != "deadline" {
			t.Errorf("wire class %v: job=%+v err=%v, want failed/%s", tc.wire, job, err, tc.want)
		}
	}
}

func TestGetProof_StoreErrorsAreTheRelayersOwnSentinels(t *testing.T) {
	for _, tc := range []struct {
		code codes.Code
		is   error
	}{
		{codes.NotFound, ErrNotFound},
		{codes.Unavailable, ErrStoreUnavailable},
		{codes.DeadlineExceeded, ErrStoreUnavailable},
	} {
		f := &fakeProver{get: func(int, *proverpb.GetProofRequest) (*proverpb.GetProofResponse, error) {
			return nil, status.Error(tc.code, "x")
		}}
		if _, err := newClient(t, f).GetProof(context.Background(), ProofID{1}); !errors.Is(err, tc.is) {
			t.Errorf("%v: err = %v, want errors.Is %v", tc.code, err, tc.is)
		}
	}
}

// ---- WaitProof -------------------------------------------------------------

func TestWaitProof_PollsThroughToDone(t *testing.T) {
	f := &fakeProver{get: func(n int, req *proverpb.GetProofRequest) (*proverpb.GetProofResponse, error) {
		resp := &proverpb.GetProofResponse{ProofId: req.ProofId, Status: proverpb.JobStatus_JOB_STATUS_QUEUED}
		switch {
		case n == 2:
			resp.Status = proverpb.JobStatus_JOB_STATUS_PROVING
		case n >= 3:
			resp.Status, resp.Result = proverpb.JobStatus_JOB_STATUS_DONE, goodResult(4)
		}
		return resp, nil
	}}
	res, err := newClient(t, f).WaitProof(context.Background(), ProofID{1})
	if err != nil || res.Bucket != 4 {
		t.Fatalf("WaitProof = %+v, %v", res, err)
	}
	if f.getCalls != 3 {
		t.Errorf("GetProof called %d times, want 3", f.getCalls)
	}
}

func TestWaitProof_FailedCarriesItsClass(t *testing.T) {
	f := &fakeProver{get: getReturning(&proverpb.GetProofResponse{
		Status: proverpb.JobStatus_JOB_STATUS_FAILED, FailureClass: proverpb.FailureClass_FAILURE_CLASS_TRANSIENT, FailureCause: "timeout",
	})}
	_, err := newClient(t, f).WaitProof(context.Background(), ProofID{1})
	var failed *ErrProofFailed
	if !errors.As(err, &failed) || failed.Class != FailureTransient || failed.Cause != "timeout" {
		t.Fatalf("err = %v, want ErrProofFailed{transient, timeout}", err)
	}
}

func TestWaitProof_NotFoundSurfacesSoTheCallerCanResubmit(t *testing.T) {
	f := &fakeProver{get: func(int, *proverpb.GetProofRequest) (*proverpb.GetProofResponse, error) {
		return nil, status.Error(codes.NotFound, "gone")
	}}
	if _, err := newClient(t, f).WaitProof(context.Background(), ProofID{1}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestWaitProof_WaitsOutAProverThatIsBrieflyUnreachable(t *testing.T) {
	f := &fakeProver{get: func(n int, req *proverpb.GetProofRequest) (*proverpb.GetProofResponse, error) {
		if n <= 2 {
			return nil, status.Error(codes.Unavailable, "restarting")
		}
		return &proverpb.GetProofResponse{ProofId: req.ProofId, Status: proverpb.JobStatus_JOB_STATUS_DONE, Result: goodResult(4)}, nil
	}}
	if _, err := newClient(t, f).WaitProof(context.Background(), ProofID{1}); err != nil {
		t.Fatalf("WaitProof: %v", err)
	}
}

func TestWaitProof_ContextEndsThePoll(t *testing.T) {
	f := &fakeProver{get: getReturning(&proverpb.GetProofResponse{Status: proverpb.JobStatus_JOB_STATUS_PROVING})}
	c := newClient(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := c.WaitProof(ctx, ProofID{1}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
}

func TestWaitProof_AnUnreachableProverDoesNotOutliveTheContext(t *testing.T) {
	f := &fakeProver{get: func(int, *proverpb.GetProofRequest) (*proverpb.GetProofResponse, error) {
		return nil, status.Error(codes.Unavailable, "down")
	}}
	c := newClient(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := c.WaitProof(ctx, ProofID{1})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the caller's context.DeadlineExceeded", err)
	}
}

// syncBuffer is a log sink the test can read while the client writes to it.
type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestWaitProof_AnOutageIsLoggedOncePerOutageNotOncePerPoll(t *testing.T) {
	var sink syncBuffer
	log.SetOutput(&sink)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	f := &fakeProver{get: func(n int, req *proverpb.GetProofRequest) (*proverpb.GetProofResponse, error) {
		if n <= 20 {
			return nil, status.Error(codes.Unavailable, "restarting")
		}
		return &proverpb.GetProofResponse{ProofId: req.ProofId, Status: proverpb.JobStatus_JOB_STATUS_DONE, Result: goodResult(4)}, nil
	}}
	if _, err := newClient(t, f).WaitProof(context.Background(), ProofID{1}); err != nil {
		t.Fatalf("WaitProof: %v", err)
	}
	out := sink.String()
	if got := strings.Count(out, "unreachable while waiting"); got != 1 {
		t.Errorf("outage warning written %d times over 20 failed polls, want 1\n%s", got, out)
	}
	if !strings.Contains(out, "reachable again") {
		t.Errorf("recovery was not logged:\n%s", out)
	}
}

// ---- Close -----------------------------------------------------------------

func TestClose_StopsLaterCallsInsteadOfPanicking(t *testing.T) {
	var calls atomic.Int64
	f := &fakeProver{submit: func(*proverpb.SubmitProofRequest) (*proverpb.SubmitProofResponse, error) {
		calls.Add(1)
		return &proverpb.SubmitProofResponse{ProofId: make([]byte, 32)}, nil
	}}
	c := newClient(t, f)
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := c.SubmitProof(context.Background(), nil); err == nil {
		t.Fatal("SubmitProof succeeded on a closed client")
	}
	if calls.Load() != 0 {
		t.Errorf("the closed client still reached the prover (%d calls)", calls.Load())
	}
}

// ---- caller context ----------------------------------------------------------

// hangingProver accepts SubmitProof and GetProof and never answers them: the prover a
// relayer meets when the connection is up but proverd is wedged.
type hangingProver struct {
	proverpb.UnimplementedProverServiceServer
}

func (hangingProver) Info(context.Context, *proverpb.InfoRequest) (*proverpb.InfoResponse, error) {
	return infoWith(4)(1)
}

func (hangingProver) SubmitProof(ctx context.Context, _ *proverpb.SubmitProofRequest) (*proverpb.SubmitProofResponse, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (hangingProver) GetProof(ctx context.Context, _ *proverpb.GetProofRequest) (*proverpb.GetProofResponse, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func newHangingClient(t *testing.T) *Client {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	proverpb.RegisterProverServiceServer(gs, hangingProver{})
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient("passthrough:///prover.test",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// A call timeout far longer than the test: only the caller's context or Close can
	// end a call.
	c, err := New(ctx, conn, WithCallTimeout(time.Hour))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// On SIGTERM the relay loop cancels its context and gives its workers a drain budget
// shorter than the call timeout. A call stuck on a wedged prover has to end with that
// context, or shutdown reports a worker it could not stop (#594 item 4).
func TestCalls_EndWithTheCallersContext(t *testing.T) {
	c := newHangingClient(t)
	calls := map[string]func(context.Context) error{
		"SubmitProof": func(ctx context.Context) error { _, err := c.SubmitProof(ctx, nil); return err },
		"GetProof":    func(ctx context.Context) error { _, err := c.GetProof(ctx, ProofID{1}); return err },
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(50*time.Millisecond, cancel)
			done := make(chan error, 1)
			go func() { done <- call(ctx) }()
			var err error
			select {
			case err = <-done:
			case <-time.After(2 * time.Second):
				// Close (cleanup) ends the stuck call.
				t.Fatal("the call outlived the caller's cancelled context")
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want the caller's context.Canceled", err)
			}
			if errors.Is(err, ErrStoreUnavailable) {
				t.Fatalf("err = %v: a cancelled caller must not read as an unreachable prover", err)
			}
		})
	}
}

// Close still ends a call made with a context that never ends on its own.
func TestClose_EndsACallInFlight(t *testing.T) {
	c := newHangingClient(t)
	done := make(chan error, 1)
	go func() {
		_, err := c.GetProof(context.Background(), ProofID{1})
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("GetProof succeeded against a prover that never answers")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("GetProof still running after Close")
	}
}
