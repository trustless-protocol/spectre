package proverclient

// This file copies how spectre-prover derives its padding keys (witness/dummy.go:
// dummySeedFmt, dummyKey and SupportedBuckets) so the relayer can warn about a
// validator that registered one, before anything is sent. The prover proves such a
// batch (#579 item 4), so this only decides whom to warn about. Change the two
// together: TestDummyKeySlotKnownAnswers pins the same keys in both repositories, and
// scripts/check-prover-copies-sync.sh fails when the seed, buckets or keys differ.

import (
	"crypto/ed25519"
	"crypto/sha256"
	"fmt"
	"sync"
)

// paddingSeedFmt is spectre-prover's witness.dummySeedFmt.
const paddingSeedFmt = "spectre-dummy-seed|bucket=%d|slot=%d"

// paddingBuckets is spectre-prover's witness.SupportedBuckets: the protocol's bucket
// family, one Groth16Verifier_N{N} per member.
var paddingBuckets = []int{4, 8, 16, 32, 64, 128}

// paddingKey derives the padding public key of slot i in bucket n.
func paddingKey(n, i int) ed25519.PublicKey {
	seed := sha256.Sum256(fmt.Appendf(nil, paddingSeedFmt, n, i))
	return ed25519.NewKeyFromSeed(seed[:]).Public().(ed25519.PublicKey)
}

// paddingKeyIndex maps the padding public key of every slot of every bucket to that
// (bucket, slot). It is built once, on first use, and only read after that.
var (
	paddingKeyIndexOnce sync.Once
	paddingKeyIndex     map[string][2]int
)

// DummyKeySlot reports whether publicKey is a padding key the prover signs with, for a
// slot of a supported bucket, and which one. The padding keys come from public seeds,
// so their private keys are public: anyone can sign as a validator that uses one, and
// no honest key generation produces one.
func DummyKeySlot(publicKey []byte) (bucket, slot int, ok bool) {
	paddingKeyIndexOnce.Do(func() {
		paddingKeyIndex = make(map[string][2]int)
		for _, n := range paddingBuckets {
			for i := 0; i < n; i++ {
				paddingKeyIndex[string(paddingKey(n, i))] = [2]int{n, i}
			}
		}
	})
	at, ok := paddingKeyIndex[string(publicKey)]
	return at[0], at[1], ok
}
