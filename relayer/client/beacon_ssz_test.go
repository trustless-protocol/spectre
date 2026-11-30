package client

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"

	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	ibcwasmtypes "github.com/cosmos/ibc-go/modules/light-clients/08-wasm/v10/types"
	clienttypes "github.com/cosmos/ibc-go/v10/modules/core/02-client/types"
)

// recordedDevnetFixture is a run of the Ethereum light client recorded on an
// Electra devnet (minimal preset: 8 slots per epoch, a committee of 32), which
// the Rust light client's tests replay. It is read in place, outside this module,
// so the Go and the Rust checks are tested against the same recorded run.
const recordedDevnetFixture = "../../packages/ethereum/light-client/src/test_utils/fixtures/Test_TimeoutPacketFromCosmos.json"

// recordedDevnetUpdate returns the fixture's client state and the first header
// it relays whose update carries a next sync committee: an update attested at
// slot 80 and signed at slot 81 by every member of the committee of period 1.
func recordedDevnetUpdate(t *testing.T) (*EthereumClientState, EthereumHeader) {
	t.Helper()
	raw, err := os.ReadFile(recordedDevnetFixture)
	if err != nil {
		t.Fatalf("read the recorded devnet fixture: %v", err)
	}
	var fixture struct {
		Steps []struct {
			Data struct {
				ClientState   *EthereumClientState `json:"client_state"`
				RelayerTxBody string               `json:"relayer_tx_body"`
			} `json:"data"`
		} `json:"steps"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatalf("decode the fixture: %v", err)
	}
	var cs *EthereumClientState
	for _, step := range fixture.Steps {
		if step.Data.ClientState != nil {
			cs = step.Data.ClientState
		}
		if step.Data.RelayerTxBody == "" {
			continue
		}
		bodyBytes, err := hex.DecodeString(step.Data.RelayerTxBody)
		if err != nil {
			t.Fatalf("decode the relayer tx body: %v", err)
		}
		var body txtypes.TxBody
		if err := body.Unmarshal(bodyBytes); err != nil {
			t.Fatalf("decode the relayer tx body: %v", err)
		}
		for _, msg := range body.Messages {
			if msg.TypeUrl != "/ibc.core.client.v1.MsgUpdateClient" {
				continue
			}
			var update clienttypes.MsgUpdateClient
			if err := update.Unmarshal(msg.Value); err != nil {
				t.Fatalf("decode MsgUpdateClient: %v", err)
			}
			var clientMessage ibcwasmtypes.ClientMessage
			if err := clientMessage.Unmarshal(update.ClientMessage.Value); err != nil {
				t.Fatalf("decode the wasm client message: %v", err)
			}
			var header EthereumHeader
			if err := json.Unmarshal(clientMessage.Data, &header); err != nil {
				t.Fatalf("decode the Ethereum header: %v", err)
			}
			if header.ConsensusUpdate.NextSyncCommittee != nil && cs != nil {
				// A client state written before Fulu omits it and Gloas; the client
				// reads such a fork as never scheduled.
				for _, fork := range []*Fork{&cs.ForkParameters.Fulu, &cs.ForkParameters.Gloas} {
					if fork.Version == "" {
						*fork = Fork{Epoch: ^uint64(0), Version: "0x00000000"}
					}
				}
				return cs, header
			}
		}
	}
	t.Fatalf("the fixture relays no update with a next sync committee")
	return nil, EthereumHeader{}
}

// TestBeaconSSZ_MatchesARecordedDevnetUpdate checks the SSZ roots and the Merkle
// branch check against data a real beacon chain produced: every root that the
// recorded update's branches prove is computed here, so a wrong field order,
// width or generalized index fails.
func TestBeaconSSZ_MatchesARecordedDevnetUpdate(t *testing.T) {
	cs, header := recordedDevnetUpdate(t)
	update := header.ConsensusUpdate
	attestedStateRoot, err := parseRoot("attested state root", update.AttestedHeader.Beacon.StateRoot)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("the execution payload header of each header is proven against its body root", func(t *testing.T) {
		for _, h := range []LightClientHeader{update.AttestedHeader, update.FinalizedHeader} {
			if err := cs.verifyLightClientHeader(h); err != nil {
				t.Fatalf("header at slot %s: %v", h.Beacon.Slot, err)
			}
		}
	})

	t.Run("the finalized header root is proven against the attested state root", func(t *testing.T) {
		finalizedRoot, err := update.FinalizedHeader.Beacon.HashTreeRoot()
		if err != nil {
			t.Fatal(err)
		}
		// FINALIZED_ROOT_GINDEX_ELECTRA.
		if err := isValidNormalizedMerkleBranch(finalizedRoot, update.FinalityBranch, 169, attestedStateRoot); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("the next sync committee is proven against the attested state root", func(t *testing.T) {
		leaf, err := update.NextSyncCommittee.HashTreeRoot()
		if err != nil {
			t.Fatal(err)
		}
		if err := isValidNormalizedMerkleBranch(leaf, update.NextSyncCommitteeBranch, nextSyncCommitteeGindexElectra, attestedStateRoot); err != nil {
			t.Fatal(err)
		}
		// The current committee's index is the next one's left sibling: it does not
		// prove this leaf.
		if err := isValidNormalizedMerkleBranch(leaf, update.NextSyncCommitteeBranch, currentSyncCommitteeGindexElectra, attestedStateRoot); err == nil {
			t.Fatal("the next sync committee verified at the current committee's generalized index")
		}
	})

	t.Run("a changed execution state root is not proven", func(t *testing.T) {
		attested := update.AttestedHeader
		execution := *attested.Execution
		execution.StateRoot = "0x" + strings.Repeat("66", 32)
		attested.Execution = &execution
		if err := cs.verifyLightClientHeader(attested); err == nil || !strings.Contains(err.Error(), "not proven against the body root") {
			t.Fatalf("err = %v; want the forged execution state root refused", err)
		}
	})
}

func TestIsValidNormalizedMerkleBranch(t *testing.T) {
	leaf := [32]byte{1}
	sibling := [32]byte{2}
	// gindex 3: the leaf is the right child of the root.
	root := hashPair(sibling, leaf)
	node := "0x" + hex.EncodeToString(sibling[:])
	zero := "0x" + strings.Repeat("00", 32)

	if err := isValidNormalizedMerkleBranch(leaf, []string{node}, 3, root); err != nil {
		t.Fatalf("a valid branch: %v", err)
	}
	if err := isValidNormalizedMerkleBranch(leaf, []string{zero, zero, node}, 3, root); err != nil {
		t.Fatalf("a valid branch normalized with leading zero nodes: %v", err)
	}
	for name, tc := range map[string]struct {
		branch []string
		gindex uint64
		want   string
	}{
		"the left child's index":      {[]string{node}, 2, "the branch leads to root"},
		"a non-zero extra node":       {[]string{node, node}, 3, "branch node 0 is not zero"},
		"too short":                   {nil, 3, "fewer than the 1 of generalized index 3"},
		"a node that is not 32 bytes": {[]string{"0x02"}, 3, "is 1 bytes, not 32"},
	} {
		t.Run(name, func(t *testing.T) {
			err := isValidNormalizedMerkleBranch(leaf, tc.branch, tc.gindex, root)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v; want %q", err, tc.want)
			}
		})
	}
}

func TestUint256Chunk(t *testing.T) {
	for _, value := range []string{"28346", "0x6eba"} {
		chunk, err := uint256Chunk("fee", value)
		if err != nil || chunk[0] != 0xba || chunk[1] != 0x6e || chunk[2] != 0 {
			t.Fatalf("uint256Chunk(%q) = %x, %v; want 0xba6e little-endian", value, chunk, err)
		}
	}
	for _, value := range []string{"-1", "0x" + strings.Repeat("ff", 33), "seven", ""} {
		if _, err := uint256Chunk("fee", value); err == nil {
			t.Fatalf("uint256Chunk(%q) accepted", value)
		}
	}
}
