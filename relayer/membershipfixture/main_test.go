package main

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"testing"

	commitmenttypes "github.com/cosmos/ibc-go/v10/modules/core/23-commitment/types"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

const committedFixture = "../../test/fixtures/membership/gaia_ibc_v2_packet.json"

// The Solidity test reads only the ABI-encoded proofs. This checks they are
// still what the relayer would send for the protobuf proofs the chain returned:
// ibc-go accepts each protobuf proof under app_hash and refuses it under another
// root, and converting it with client.ParseCommitmentProof today gives the
// committed bytes. A change to that conversion, or to IMembershipMsgs, fails
// here; the fixture is then regenerated with
// scripts/local/capture_membership_fixture.sh.
func TestCommittedFixtureIsWhatTheRelayerSends(t *testing.T) {
	raw, err := os.ReadFile(committedFixture)
	if err != nil {
		t.Fatal(err)
	}
	var f fixture
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	appHash := decodeHex(t, f.AppHash)
	otherRoot := bytes.Clone(appHash)
	otherRoot[len(otherRoot)-1] ^= 0x01

	for name, c := range map[string]proofCase{"membership": f.Membership, "non_membership": f.NonMember} {
		var proof commitmenttypes.MerkleProof
		if err := proof.Unmarshal(decodeHex(t, c.ProofProto)); err != nil {
			t.Fatalf("%s: decode proof_proto: %v", name, err)
		}
		path := make([][]byte, len(c.Path))
		for i, segment := range c.Path {
			path[i] = decodeHex(t, segment)
		}
		value := decodeHex(t, c.Value)

		if err := verifyWithIBCGo(&proof, appHash, path, value); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := verifyWithIBCGo(&proof, otherRoot, path, value); err == nil {
			t.Fatalf("%s: ibc-go accepts the proof under another root", name)
		}

		encoded, depth, err := encodeForMembership(&proof)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !bytes.Equal(encoded, decodeHex(t, c.Proof)) {
			t.Fatalf("%s: the relayer's conversion of proof_proto is no longer the committed proof; "+
				"regenerate the fixture", name)
		}
		if !slices.Equal(depth, c.Depth) {
			t.Fatalf("%s: %v inner ops per level, the fixture says %v", name, depth, c.Depth)
		}
	}
}

func decodeHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hexutil.Decode(s)
	if err != nil {
		t.Fatalf("decode %q: %v", s, err)
	}
	return b
}
