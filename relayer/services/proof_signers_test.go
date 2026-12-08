package services

import (
	"bytes"
	"strings"
	"testing"

	"relayer/proverclient"
)

// #605 item 2: a proof id covers each slot's active flag and public key, not its
// commit index, and the prover returns the slots of whoever submitted the job
// first. A peer on the prover's port that submits the relayer's next job ahead of
// it, with other indices, made the relayer build a client update that reverts.

func proofSignerFixture() (submitted []proverclient.ValidatorSignature, pinned pinnedCosmosValidatorSet, keys [3][32]byte) {
	// Not 0x01: that encodes the identity point, a weak key (isWeakEd25519Key).
	keys = [3][32]byte{{0x05}, {0x06}, {0x07}}
	pinned = pinnedCosmosValidatorSet{
		indices:      []uint32{0, 1, 2},
		pubkeys:      [][32]byte{keys[0], keys[1], keys[2]},
		votingPowers: []uint64{40, 30, 30},
		totalPower:   100,
	}
	// The relayer's own commit indices for the three signers.
	submitted = []proverclient.ValidatorSignature{
		{Index: 10, PublicKey: keys[0][:], Active: true},
		{Index: 11, PublicKey: keys[1][:], Active: true},
		{Index: 12, PublicKey: keys[2][:], Active: true},
	}
	return submitted, pinned, keys
}

// testProofBytes is proverclient.ProofLen bytes that all differ from their neighbours.
// No verifier accepts it; the tests only check that it is carried over unchanged.
func testProofBytes() []byte {
	proof := make([]byte, proverclient.ProofLen)
	for i := range proof {
		proof[i] = byte(i + 1)
	}
	return proof
}

// resultWith is a bucket-4 proof result whose three active slots carry the given
// indices, followed by one padding slot.
func resultWith(keys [3][32]byte, indices [3]int, paddingIndex int) proverclient.ProofResult {
	return proverclient.ProofResult{
		Bucket: 4,
		PaddedSigs: []proverclient.ValidatorSignature{
			{Index: indices[0], PublicKey: keys[0][:], Active: true},
			{Index: indices[1], PublicKey: keys[1][:], Active: true},
			{Index: indices[2], PublicKey: keys[2][:], Active: true},
			{Index: paddingIndex, PublicKey: make([]byte, 32), Active: false},
		},
		Proof: testProofBytes(),
	}
}

func TestBuildProofSignerMetadata(t *testing.T) {
	// The measurement in the issue: another client submitted the same signatures
	// first with index 9999, and that is what the result carries.
	t.Run("indices altered by another submitter are replaced by the relayer's own", func(t *testing.T) {
		submitted, pinned, keys := proofSignerFixture()
		var meta proofSignerMetadata
		var err error
		logs := captureLog(t, func() {
			meta, err = buildProofSignerMetadata(submitted, resultWith(keys, [3]int{9999, 9999, 9999}, 9999), pinned)
		})
		if err != nil {
			t.Fatalf("buildProofSignerMetadata: %v", err)
		}
		if got := meta.signerIndices; len(got) != 4 || got[0] != 10 || got[1] != 11 || got[2] != 12 || got[3] != 0 {
			t.Fatalf("signer indices = %v, want the submitted [10 11 12] and 0 for the padding slot", got)
		}
		if got := meta.pinnedValidatorIndices; got[0] != 0 || got[1] != 1 || got[2] != 2 {
			t.Fatalf("pinned indices = %v, want [0 1 2 _]", got)
		}
		if got := meta.active; !got[0] || !got[1] || !got[2] || got[3] {
			t.Fatalf("active = %v, want the result's flags", got)
		}
		if !strings.Contains(logs, "3 of 3 active slot(s)") {
			t.Fatalf("the altered indices were not reported; log: %q", logs)
		}
	})

	t.Run("an honest result is laid out unchanged and reports nothing", func(t *testing.T) {
		submitted, pinned, keys := proofSignerFixture()
		var meta proofSignerMetadata
		var err error
		logs := captureLog(t, func() {
			meta, err = buildProofSignerMetadata(submitted, resultWith(keys, [3]int{10, 11, 12}, 0), pinned)
		})
		if err != nil {
			t.Fatalf("buildProofSignerMetadata: %v", err)
		}
		if got := meta.signerIndices; got[0] != 10 || got[1] != 11 || got[2] != 12 || got[3] != 0 {
			t.Fatalf("signer indices = %v, want [10 11 12 0]", got)
		}
		if got := meta.signerPubkeys; got[0] != keys[0] || got[1] != keys[1] || got[2] != keys[2] || got[3] != ([32]byte{}) {
			t.Fatalf("signer pubkeys = %x", got)
		}
		if logs != "" {
			t.Fatalf("an honest result was reported: %q", logs)
		}
	})

	t.Run("a negative index in the result is replaced like any other", func(t *testing.T) {
		submitted, pinned, keys := proofSignerFixture()
		meta, err := buildProofSignerMetadata(submitted, resultWith(keys, [3]int{-1, 11, 12}, -1), pinned)
		if err != nil || meta.signerIndices[0] != 10 || meta.signerIndices[3] != 0 {
			t.Fatalf("indices = %v, err = %v; want [10 11 12 0]", meta.signerIndices, err)
		}
	})

	fails := func(t *testing.T, name, want string, mutate func(submitted *[]proverclient.ValidatorSignature, result *proverclient.ProofResult)) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			submitted, pinned, keys := proofSignerFixture()
			result := resultWith(keys, [3]int{10, 11, 12}, 0)
			mutate(&submitted, &result)
			_, err := buildProofSignerMetadata(submitted, result, pinned)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("err = %v, want one naming %q", err, want)
			}
		})
	}
	fails(t, "an active slot with a key that was not submitted fails closed", "was not submitted",
		func(_ *[]proverclient.ValidatorSignature, result *proverclient.ProofResult) {
			result.PaddedSigs[1].PublicKey = bytes.Repeat([]byte{0x09}, 32)
		})
	fails(t, "a submitted signature with no slot fails closed", "2 active slot(s) for 3 submitted",
		func(_ *[]proverclient.ValidatorSignature, result *proverclient.ProofResult) {
			result.PaddedSigs[2].Active = false
		})
	fails(t, "the same key in two active slots fails closed", "was not submitted",
		func(_ *[]proverclient.ValidatorSignature, result *proverclient.ProofResult) {
			result.PaddedSigs[2].PublicKey = result.PaddedSigs[1].PublicKey
		})
	fails(t, "active slots out of commit order fail before a transaction is built", "increasing commit indices",
		func(_ *[]proverclient.ValidatorSignature, result *proverclient.ProofResult) {
			result.PaddedSigs[0], result.PaddedSigs[1] = result.PaddedSigs[1], result.PaddedSigs[0]
		})
	fails(t, "a result shorter than its bucket is refused", "does not match bucket",
		func(_ *[]proverclient.ValidatorSignature, result *proverclient.ProofResult) {
			result.PaddedSigs = result.PaddedSigs[:3]
		})
	fails(t, "a result longer than its bucket is refused", "does not match bucket",
		func(_ *[]proverclient.ValidatorSignature, result *proverclient.ProofResult) {
			result.Bucket = 2
		})
	fails(t, "a submitted signature without a commit index is refused", "commit index -1",
		func(submitted *[]proverclient.ValidatorSignature, _ *proverclient.ProofResult) {
			(*submitted)[0].Index = -1
		})
	fails(t, "two submitted signatures with one key are refused", "repeats the public key",
		func(submitted *[]proverclient.ValidatorSignature, _ *proverclient.ProofResult) {
			(*submitted)[1].PublicKey = (*submitted)[0].PublicKey
		})
	fails(t, "an active signer outside the pinned set is refused", "not in pinned validator set",
		func(submitted *[]proverclient.ValidatorSignature, result *proverclient.ProofResult) {
			outsider := bytes.Repeat([]byte{0x0a}, 32)
			(*submitted)[2].PublicKey = outsider
			result.PaddedSigs[2].PublicKey = outsider
		})
}

// The misbehaviour path shares the pattern, and so the fix.
func TestMisbehaviourBatchProof_UsesTheSubmittedIndices(t *testing.T) {
	submitted, pinned, keys := proofSignerFixture()

	got, err := misbehaviourBatchProof(submitted, resultWith(keys, [3]int{9999, 9999, 9999}, 9999), pinned)
	if err != nil {
		t.Fatalf("misbehaviourBatchProof: %v", err)
	}
	if idx := got.SignerIndices; len(idx) != 4 || idx[0] != 10 || idx[1] != 11 || idx[2] != 12 || idx[3] != 0 {
		t.Fatalf("signer indices = %v, want the submitted [10 11 12] and 0 for the padding slot", idx)
	}
	if got.Bucket != 4 || !bytes.Equal(got.Proof, testProofBytes()) {
		t.Fatalf("the proof itself was not carried over: bucket=%d proof=%x", got.Bucket, got.Proof)
	}
}
