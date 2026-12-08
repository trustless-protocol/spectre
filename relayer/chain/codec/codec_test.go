package codec

import (
	"bytes"
	"math/big"
	"testing"

	spectreContract "relayer/bindings/SpectreClient"
	updateclientContract "relayer/bindings/UpdateClient"
)

// TestCosmosUpdate_GobRoundTrip guards the Cosmos->ETH codec: the ETH
// destination must recover the exact typed message the groth16 builder produced,
// including the proof bytes, across the opaque []byte boundary.
func TestCosmosUpdate_GobRoundTrip(t *testing.T) {
	const kindConsensusUpdate = 1 // services.ConsensusUpdate
	proof := make([]byte, 672)
	for i := range proof {
		proof[i] = byte(i + 1)
	}
	appMsg := updateclientContract.ISpectreClientMsgsMsgUpdateApplicationState{
		Time: big.NewInt(1_700_000_000),
		Proof: updateclientContract.ISpectreClientMsgsBatchProof{
			Proof:                  proof,
			Bucket:                 4,
			SignerIndices:          []uint32{0, 1, 2, 3},
			PinnedValidatorIndices: []uint32{0, 1, 2, 3},
			SignerPubkeys:          [][32]byte{{0x01}, {0x02}, {0x03}, {0x04}},
			Active:                 []bool{true, true, true, false},
		},
	}
	newValSet := spectreContract.ISpectreTendermintMsgsValidatorSet{TotalVotingPower: 42}

	payload, err := EncodeCosmosUpdate(kindConsensusUpdate, appMsg, newValSet)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	kind, got, gotVal, err := DecodeCosmosUpdate(payload)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if kind != kindConsensusUpdate {
		t.Fatalf("kind: want %d, got %d", kindConsensusUpdate, kind)
	}
	if got.Time.Cmp(appMsg.Time) != 0 {
		t.Fatalf("Time: want %s, got %s", appMsg.Time, got.Time)
	}
	if !bytes.Equal(got.Proof.Proof, proof) {
		t.Fatalf("Proof: want %x, got %x", proof, got.Proof.Proof)
	}
	if got.Proof.Bucket != 4 || len(got.Proof.Active) != 4 || got.Proof.Active[3] {
		t.Fatalf("proof metadata mangled: %+v", got.Proof)
	}
	if gotVal.TotalVotingPower != 42 {
		t.Fatalf("NewValSet.TotalVotingPower: want 42, got %d", gotVal.TotalVotingPower)
	}
}
