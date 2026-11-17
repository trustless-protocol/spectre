package proverclient

// Pinning the prover's verifying keys.
//
// A proof is only as good as the verifier that checks it on-chain. The Groth16Verifier_N{N}
// registered in SignatureVerifier bakes in the verifying key of one trusted setup, and a
// prover loaded with keys from another setup produces proofs that verify locally (proverd
// checks every proof against its own vk) and revert on-chain with a bare
// ProofVerificationFailed(). Nothing else notices: the client stops advancing, and expires
// if that lasts past the trusting period.
//
// The prover reports the sha256 of each bucket's verifying key in Info. With pins set, the
// client compares them when it connects and refuses a prover that differs. The expected
// value comes from the build that produced the deployed verifier:
// scripts/solidity/build-prover-artifacts.sh records sha256(vk.bin) in provenance.json
// (n{N}_verifying_key), and proverd's digest is the sha256 of the same serialization
// (spectre-prover gnark/setup.go writes vk.bin with vk.WriteTo; gnark/engine.go hashes
// vk.WriteTo of the key it read back). That is the only check that reaches a prover on
// another host: scripts/local/check_prover_pairing.sh reads key files on its own disk.

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"relayer/proverclient/proverpb"
)

// ErrVKMismatch marks a prover whose verifying keys do not match the pins. Its proofs
// would revert on-chain, so the client refuses it.
var ErrVKMismatch = errors.New("prover verifying key does not match the pin")

// VKPins maps a bucket to the sha256 its verifying key must have.
type VKPins map[int][32]byte

// WithVKPins makes the client refuse a prover whose verifying keys differ from pins, or
// that serves a bucket pins does not name. Empty pins check nothing.
func WithVKPins(pins VKPins) Option {
	return func(c *Client) { c.vkPins = pins }
}

// ParseVKPins reads entries of the form N=<sha256 hex> (a 0x prefix is accepted). Blank
// entries are skipped, so a trailing comma is harmless. No entries yields empty pins.
func ParseVKPins(entries []string) (VKPins, error) {
	pins := VKPins{}
	for _, raw := range entries {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}
		bucketText, digestText, ok := strings.Cut(entry, "=")
		if !ok {
			return nil, fmt.Errorf("%q: want N=<sha256 hex>, for example 4=26f946ba...", entry)
		}
		bucket, err := strconv.Atoi(strings.TrimSpace(bucketText))
		if err != nil || bucket <= 0 {
			return nil, fmt.Errorf("%q: bucket %q is not a positive integer", entry, strings.TrimSpace(bucketText))
		}
		digestText = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(digestText)), "0x")
		decoded, err := hex.DecodeString(digestText)
		if err != nil || len(decoded) != 32 {
			return nil, fmt.Errorf("%q: the digest must be 64 hex digits (a sha256)", entry)
		}
		if _, dup := pins[bucket]; dup {
			return nil, fmt.Errorf("bucket %d is pinned twice", bucket)
		}
		var digest [32]byte
		copy(digest[:], decoded)
		pins[bucket] = digest
	}
	return pins, nil
}

// check compares what the prover serves with the pins. Every bucket the prover serves
// must be pinned and match: an unpinned bucket would be used as soon as a quorum needs
// it, with nothing to say its key pairs with the deployed verifier. A pinned bucket the
// prover does not serve is not an error; the relayer cannot select it (MaxBucket), and
// a prover restarted with fewer buckets must keep working for the ones it has.
func (pins VKPins) check(target string, buckets []*proverpb.BucketInfo) error {
	if len(pins) == 0 {
		return nil
	}
	sorted := append([]*proverpb.BucketInfo(nil), buckets...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].GetBucket() < sorted[j].GetBucket() })
	var problems []error
	for _, b := range sorted {
		bucket := int(b.GetBucket())
		want, ok := pins[bucket]
		if !ok {
			problems = append(problems, fmt.Errorf("%w: the prover at %s serves bucket %d, which is not pinned: "+
				"pin it, or stop serving that bucket", ErrVKMismatch, target, bucket))
			continue
		}
		if got := b.GetVkSha256(); !bytes.Equal(got, want[:]) {
			problems = append(problems, fmt.Errorf("%w: the prover at %s serves bucket %d with verifying key sha256 %x, "+
				"pinned %x; its proofs would revert on-chain with ProofVerificationFailed()",
				ErrVKMismatch, target, bucket, got, want))
		}
	}
	return errors.Join(problems...)
}

// unserved lists the pinned buckets the prover does not serve, ascending.
func (pins VKPins) unserved(buckets []*proverpb.BucketInfo) []int {
	served := make(map[int]bool, len(buckets))
	for _, b := range buckets {
		served[int(b.GetBucket())] = true
	}
	var out []int
	for bucket := range pins {
		if !served[bucket] {
			out = append(out, bucket)
		}
	}
	sort.Ints(out)
	return out
}
