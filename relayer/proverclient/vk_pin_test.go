package proverclient

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"relayer/proverclient/proverpb"
)

func digestOf(b byte) [32]byte { return [32]byte(bytes.Repeat([]byte{b}, 32)) }

// infoWithDigests reports each bucket with the given verifying-key digest.
func infoWithDigests(digests map[uint32][32]byte) func(int) (*proverpb.InfoResponse, error) {
	return func(int) (*proverpb.InfoResponse, error) {
		resp := &proverpb.InfoResponse{}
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
