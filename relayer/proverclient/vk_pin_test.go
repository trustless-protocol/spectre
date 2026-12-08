package proverclient

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"relayer/proverclient/proverpb"
)

func digestOf(b byte) [32]byte { return [32]byte(bytes.Repeat([]byte{b}, 32)) }

// infoWithDigests reports each bucket with the given verifying-key digest.
func infoWithDigests(digests map[uint32][32]byte) func(int) (*proverpb.InfoResponse, error) {
	return func(int) (*proverpb.InfoResponse, error) {
		resp := &proverpb.InfoResponse{Curve: Curve}
		for bucket, d := range digests {
			resp.Buckets = append(resp.Buckets, &proverpb.BucketInfo{Bucket: bucket, VkSha256: append([]byte(nil), d[:]...)})
		}
		return resp, nil
	}
}

func TestParseVKPins(t *testing.T) {
	hexA := strings.Repeat("ab", 32)
	cases := []struct {
		name    string
		entries []string
		want    VKPins
		wantErr string
	}{
		{name: "none", entries: nil, want: VKPins{}},
		{name: "blank entries are skipped", entries: []string{"", "  "}, want: VKPins{}},
		{name: "one", entries: []string{"4=" + hexA}, want: VKPins{4: digestOf(0xab)}},
		{name: "0x prefix, spaces and upper case", entries: []string{" 8 = 0x" + strings.ToUpper(hexA) + " "}, want: VKPins{8: digestOf(0xab)}},
		{name: "two buckets", entries: []string{"4=" + hexA, "8=" + strings.Repeat("cd", 32)}, want: VKPins{4: digestOf(0xab), 8: digestOf(0xcd)}},
		{name: "no =", entries: []string{hexA}, wantErr: "want N=<sha256 hex>"},
		{name: "bucket not a number", entries: []string{"n4=" + hexA}, wantErr: "not a positive integer"},
		{name: "bucket zero", entries: []string{"0=" + hexA}, wantErr: "not a positive integer"},
		{name: "short digest", entries: []string{"4=abcd"}, wantErr: "64 hex digits"},
		{name: "not hex", entries: []string{"4=" + strings.Repeat("zz", 32)}, wantErr: "64 hex digits"},
		{name: "same bucket twice", entries: []string{"4=" + hexA, "4=" + hexA}, wantErr: "pinned twice"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseVKPins(tc.entries)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for bucket, d := range tc.want {
				if got[bucket] != d {
					t.Fatalf("bucket %d: got %x, want %x", bucket, got[bucket], d)
				}
			}
		})
	}
}

func newPinnedClient(t *testing.T, served map[uint32][32]byte, pins VKPins) (*Client, error) {
	t.Helper()
	f := &fakeProver{info: infoWithDigests(served)}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := New(ctx, connect(t, f), WithVKPins(pins))
	if c != nil {
		t.Cleanup(func() { _ = c.Close() })
	}
	return c, err
}

// A prover with keys from another setup must be refused when it connects: otherwise every
// proof it makes reverts on-chain with a bare ProofVerificationFailed() (#594 item 1).
func TestNew_RefusesAProverWhoseKeyIsNotThePinnedOne(t *testing.T) {
	_, err := newPinnedClient(t, map[uint32][32]byte{4: digestOf(1)}, VKPins{4: digestOf(2)})
	if !errors.Is(err, ErrVKMismatch) {
		t.Fatalf("err = %v, want ErrVKMismatch", err)
	}
	for _, want := range []string{"prover.test", "bucket 4", strings.Repeat("01", 32), strings.Repeat("02", 32)} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to contain %q", err, want)
		}
	}
}

func TestNew_RefusesAServedBucketThatIsNotPinned(t *testing.T) {
	_, err := newPinnedClient(t, map[uint32][32]byte{4: digestOf(1), 8: digestOf(3)}, VKPins{4: digestOf(1)})
	if !errors.Is(err, ErrVKMismatch) || !strings.Contains(err.Error(), "bucket 8, which is not pinned") {
		t.Fatalf("err = %v, want ErrVKMismatch naming the unpinned bucket 8", err)
	}
}

func TestNew_AcceptsMatchingPins(t *testing.T) {
	c, err := newPinnedClient(t, map[uint32][32]byte{4: digestOf(1), 8: digestOf(3)}, VKPins{4: digestOf(1), 8: digestOf(3)})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if c.MaxBucket() != 8 {
		t.Fatalf("MaxBucket = %d, want 8", c.MaxBucket())
	}
}

// The relayer cannot select a bucket the prover does not serve, so a pin for one is not a
// reason to refuse; a prover restarted with fewer buckets keeps working for the rest.
func TestNew_APinnedBucketTheProverDoesNotServeIsAccepted(t *testing.T) {
	c, err := newPinnedClient(t, map[uint32][32]byte{4: digestOf(1)}, VKPins{4: digestOf(1), 8: digestOf(3)})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if c.MaxBucket() != 4 {
		t.Fatalf("MaxBucket = %d, want 4", c.MaxBucket())
	}
}

func TestNew_NoPinsChecksNothing(t *testing.T) {
	if _, err := newPinnedClient(t, map[uint32][32]byte{4: digestOf(1)}, nil); err != nil {
		t.Fatalf("New: %v", err)
	}
}

// ---- Info re-read before every submit (#594 item 5) -------------------------------

// restartingProver serves before for the first Info (New) and after for every later one:
// a proverd restarted under a running relayer.
func restartingProver(before, after map[uint32][32]byte) *fakeProver {
	return &fakeProver{
		info: func(n int) (*proverpb.InfoResponse, error) {
			if n == 1 {
				return infoWithDigests(before)(n)
			}
			return infoWithDigests(after)(n)
		},
		submit: func(*proverpb.SubmitProofRequest) (*proverpb.SubmitProofResponse, error) {
			return &proverpb.SubmitProofResponse{ProofId: make([]byte, 32)}, nil
		},
	}
}

func newClientWith(t *testing.T, f *fakeProver, opts ...Option) *Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := New(ctx, connect(t, f), opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func sigsOf(n int) []ValidatorSignature { return make([]ValidatorSignature, n) }

// proverd restarted with N4 only after serving N8: a quorum selected for N8 is refused
// before it is sent, and MaxBucket drops so the next selection fits.
func TestSubmitProof_FollowsAProverRestartedWithFewerBuckets(t *testing.T) {
	f := restartingProver(map[uint32][32]byte{4: digestOf(1), 8: digestOf(2)}, map[uint32][32]byte{4: digestOf(1)})
	c := newClientWith(t, f)
	if c.MaxBucket() != 8 {
		t.Fatalf("MaxBucket = %d before the restart, want 8", c.MaxBucket())
	}
	_, err := c.SubmitProof(context.Background(), sigsOf(6))
	if !errors.Is(err, ErrNoBucketFits) || !strings.Contains(err.Error(), "up to 4") {
		t.Fatalf("err = %v, want ErrNoBucketFits naming bucket 4", err)
	}
	if f.lastSubmit != nil {
		t.Error("signatures that fit no bucket were sent anyway")
	}
	if c.MaxBucket() != 4 {
		t.Fatalf("MaxBucket = %d after the restart, want 4", c.MaxBucket())
	}
	if got := c.BucketFor(6); got != 0 {
		t.Fatalf("BucketFor(6) = %d after the restart, want 0 (bucket 8 is gone)", got)
	}
	if _, err := c.SubmitProof(context.Background(), sigsOf(3)); err != nil {
		t.Fatalf("a quorum that fits the new set: %v", err)
	}
}

func TestSubmitProof_FollowsAProverRestartedWithMoreBuckets(t *testing.T) {
	c := newClientWith(t, restartingProver(map[uint32][32]byte{4: digestOf(1)}, map[uint32][32]byte{4: digestOf(1), 8: digestOf(2)}))
	if _, err := c.SubmitProof(context.Background(), sigsOf(3)); err != nil {
		t.Fatalf("SubmitProof: %v", err)
	}
	if c.MaxBucket() != 8 {
		t.Fatalf("MaxBucket = %d, want 8", c.MaxBucket())
	}
}

// Pins are checked against the prover that is about to prove, not only the one that
// answered at startup: proverd restarted with another key set is refused before it proves.
func TestSubmitProof_RefusesAProverRestartedWithAnotherKey(t *testing.T) {
	f := restartingProver(map[uint32][32]byte{4: digestOf(1)}, map[uint32][32]byte{4: digestOf(9)})
	c := newClientWith(t, f, WithVKPins(VKPins{4: digestOf(1)}))
	_, err := c.SubmitProof(context.Background(), sigsOf(3))
	if !errors.Is(err, ErrVKMismatch) {
		t.Fatalf("err = %v, want ErrVKMismatch", err)
	}
	if f.lastSubmit != nil {
		t.Error("the signatures were sent to a prover with the wrong key")
	}
	if c.MaxBucket() != 4 {
		t.Errorf("MaxBucket = %d after a refused Info, want it unchanged (4)", c.MaxBucket())
	}
}

// Once the operator puts the right keys back, relaying resumes without a relayer restart.
func TestSubmitProof_ResumesWhenTheRightKeyIsBack(t *testing.T) {
	f := &fakeProver{
		info: func(n int) (*proverpb.InfoResponse, error) {
			if n == 2 {
				return infoWithDigests(map[uint32][32]byte{4: digestOf(9)})(n)
			}
			return infoWithDigests(map[uint32][32]byte{4: digestOf(1)})(n)
		},
		submit: func(*proverpb.SubmitProofRequest) (*proverpb.SubmitProofResponse, error) {
			return &proverpb.SubmitProofResponse{ProofId: make([]byte, 32)}, nil
		},
	}
	c := newClientWith(t, f, WithVKPins(VKPins{4: digestOf(1)}))
	if _, err := c.SubmitProof(context.Background(), sigsOf(3)); !errors.Is(err, ErrVKMismatch) {
		t.Fatalf("first submit: err = %v, want ErrVKMismatch", err)
	}
	if _, err := c.SubmitProof(context.Background(), sigsOf(3)); err != nil {
		t.Fatalf("second submit, keys restored: %v", err)
	}
}

func TestSubmitProof_AnUnreachableInfoBacksOffLikeAnyCall(t *testing.T) {
	f := &fakeProver{info: func(n int) (*proverpb.InfoResponse, error) {
		if n == 1 {
			return infoWith(4)(n)
		}
		return nil, status.Error(codes.Unavailable, "restarting")
	}}
	_, err := newClientWith(t, f).SubmitProof(context.Background(), sigsOf(3))
	if !errors.Is(err, ErrStoreUnavailable) {
		t.Fatalf("err = %v, want ErrStoreUnavailable", err)
	}
}

// Without pins nothing is refused, but a key change is still worth one warning, not one
// per submit.
func TestSubmitProof_AKeyChangeWithoutPinsIsLoggedOnce(t *testing.T) {
	var sink syncBuffer
	log.SetOutput(&sink)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	c := newClientWith(t, restartingProver(map[uint32][32]byte{4: digestOf(1)}, map[uint32][32]byte{4: digestOf(9)}))
	for i := 0; i < 3; i++ {
		if _, err := c.SubmitProof(context.Background(), sigsOf(3)); err != nil {
			t.Fatalf("SubmitProof: %v", err)
		}
	}
	out := sink.String()
	if got := strings.Count(out, "now serves other buckets or keys"); got != 1 {
		t.Errorf("change warning written %d times over 3 submits, want 1\n%s", got, out)
	}
	if !strings.Contains(out, strings.Repeat("09", 32)) {
		t.Errorf("the new digest was not logged:\n%s", out)
	}
}
