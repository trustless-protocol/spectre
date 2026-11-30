package main

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"

	contractMembership "relayer/bindings/Membership"
	spectreContract "relayer/bindings/SpectreClient"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

const committedFixture = "../../test/fixtures/membership/gaia_ibc_v2_packet.json"

// The Solidity test reads a proof with abi.decode(..., (IMembershipMsgs.MerkleProof)).
// Decoding the committed proofs with Membership.sol's ABI type and encoding them
// again with encodeMerkleProof gives back the same bytes, so the two agree on the
// layout, and no field is dropped on the way.
func TestEncodeMerkleProofRoundTripsTheCommittedFixture(t *testing.T) {
	raw, err := os.ReadFile(committedFixture)
	if err != nil {
		t.Fatal(err)
	}
	var f fixture
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	membershipABI, err := contractMembership.ContractMembershipMetaData.GetAbi()
	if err != nil {
		t.Fatal(err)
	}
	proofType := abi.Arguments{{Type: *membershipABI.Methods["verifyMembership"].Inputs[2].Type.Elem}}

	for name, c := range map[string]proofCase{"membership": f.Membership, "non_membership": f.NonMember} {
		encoded, err := hexutil.Decode(c.Proof)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		values, err := proofType.Unpack(encoded)
		if err != nil {
			t.Fatalf("%s: decode: %v", name, err)
		}
		proof, ok := abi.ConvertType(values[0], new(spectreContract.IMembershipMsgsMerkleProof)).(*spectreContract.IMembershipMsgsMerkleProof)
		if !ok {
			t.Fatalf("%s: decoded %T, want a MerkleProof", name, values[0])
		}
		if len(proof.Proofs) != 2 {
			t.Fatalf("%s: %d proof levels, want IAVL and multistore", name, len(proof.Proofs))
		}
		again, err := encodeMerkleProof(*proof)
		if err != nil {
			t.Fatalf("%s: encode: %v", name, err)
		}
		if !bytes.Equal(again, encoded) {
			t.Fatalf("%s: re-encoding changed the proof (%d bytes -> %d)", name, len(encoded), len(again))
		}
	}
}
