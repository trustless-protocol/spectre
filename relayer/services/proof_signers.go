package services

import (
	"fmt"
	"log"

	"relayer/proverclient"
)

// proofSignerMetadata is the per-slot calldata that travels with a batch proof:
// which commit signature and which pinned validator each slot stands for.
type proofSignerMetadata struct {
	signerIndices          []uint32
	signerPubkeys          [][32]byte
	active                 []bool
	pinnedValidatorIndices []uint32
}

// buildProofSignerMetadata lays out a proof result's slots as calldata.
//
// The commit index of an active slot is the relayer's own: the Index of the
// signature it submitted with that slot's public key. The index the prover
// returns is not used. A proof id covers each slot's active flag and public key
// but not its index, and the prover returns the slots of whoever submitted the
// job first, so any peer that can reach the prover can submit the relayer's next
// job ahead of it with other indices. The relayer then read those back, and the
// client update it built reverted on-chain (#605 item 2).
//
// It fails closed when the result is not the layout of the job that was
// submitted: an active slot with a key that was not submitted, a submitted
// signature with no slot, or active slots out of commit order (the contract
// requires their commit indices to increase).
func buildProofSignerMetadata(
	submitted []proverclient.ValidatorSignature,
	result proverclient.ProofResult,
	pinned pinnedCosmosValidatorSet,
) (proofSignerMetadata, error) {
	if result.Bucket <= 0 {
		return proofSignerMetadata{}, fmt.Errorf("invalid bucket %d", result.Bucket)
	}
	if len(result.PaddedSigs) != result.Bucket {
		return proofSignerMetadata{}, fmt.Errorf(
			"padded signature count %d does not match bucket %d", len(result.PaddedSigs), result.Bucket)
	}

	submittedIndex := make(map[[32]byte]uint32, len(submitted))
	for i, sig := range submitted {
		if len(sig.PublicKey) != 32 {
			return proofSignerMetadata{}, fmt.Errorf("submitted signature %d has a %d-byte public key", i, len(sig.PublicKey))
		}
		if sig.Index < 0 {
			return proofSignerMetadata{}, fmt.Errorf("submitted signature %d has commit index %d", i, sig.Index)
		}
		pubkey := bytesToBytes32(sig.PublicKey)
		if _, twice := submittedIndex[pubkey]; twice {
			return proofSignerMetadata{}, fmt.Errorf("submitted signature %d repeats the public key of an earlier one", i)
		}
		submittedIndex[pubkey] = uint32(sig.Index)
	}

	meta := proofSignerMetadata{
		signerIndices:          make([]uint32, result.Bucket),
		signerPubkeys:          make([][32]byte, result.Bucket),
		active:                 make([]bool, result.Bucket),
		pinnedValidatorIndices: make([]uint32, result.Bucket),
	}
	pinnedIndexByPubkey := pinned.indexByPubkey()
	activeSlots, altered := 0, 0
	havePrev, prev := false, uint32(0)
	for i, slot := range result.PaddedSigs {
		pubkey := bytesToBytes32(slot.PublicKey)
		meta.signerPubkeys[i] = pubkey
		meta.active[i] = slot.Active
		if !slot.Active {
			// Padding. The contract skips an inactive slot, so its index is never
			// read; zero rather than whatever the result carries.
			continue
		}
		activeSlots++

		commitIdx, ok := submittedIndex[pubkey]
		if !ok {
			return proofSignerMetadata{}, fmt.Errorf(
				"proof result has an active signer at slot %d whose key was not submitted; it is not the result of this job", i)
		}
		delete(submittedIndex, pubkey)
		if havePrev && commitIdx <= prev {
			return proofSignerMetadata{}, fmt.Errorf(
				"proof result has active slot %d (commit index %d) after commit index %d; the contract requires increasing commit indices",
				i, commitIdx, prev)
		}
		havePrev, prev = true, commitIdx
		if slot.Index < 0 || uint32(slot.Index) != commitIdx {
			altered++
		}
		meta.signerIndices[i] = commitIdx

		pinnedIdx, ok := pinnedIndexByPubkey[pubkey]
		if !ok {
			return proofSignerMetadata{}, fmt.Errorf("active signer at slot %d is not in pinned validator set", i)
		}
		meta.pinnedValidatorIndices[i] = pinnedIdx
	}
	if len(submittedIndex) != 0 {
		return proofSignerMetadata{}, fmt.Errorf(
			"proof result has %d active slot(s) for %d submitted signature(s); it is not the result of this job",
			activeSlots, len(submitted))
	}
	if altered > 0 {
		log.Printf("WARN [prover] the prover returned %d of %d active slot(s) with a commit index other than the one "+
			"submitted; the submitted indices are used. Another client may be submitting this relayer's jobs to the prover",
			altered, activeSlots)
	}
	return meta, nil
}
