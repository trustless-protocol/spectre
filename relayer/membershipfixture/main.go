// Command membershipfixture captures ICS-23 proofs from a running Cosmos SDK chain
// into the fixture that test/light-clients/spectre/MembershipRealChainProofTest.t.sol
// checks Membership.sol against (#599 MB-01).
//
// Membership.sol decides every receive, acknowledgement and timeout proof that
// comes from Cosmos, and its tests built their proofs by hand. A proof that a real
// IAVL store and multistore produce is the input those tests could not vouch for.
// This tool fetches proofs the way the relayer does (client.ProvePath, then
// client.ParseCommitmentProof), checks them with ibc-go's own verifier against the
// app hash of the block that commits them, and writes them ABI-encoded, next to
// the protobuf proofs the chain returned.
//
// scripts/local/capture_membership_fixture.sh drives it against a throwaway gaia
// node. It has two modes:
//
//	membershipfixture client-json DIR
//	    writes client_state.json and consensus_state.json, the 07-tendermint
//	    client of a made-up counterparty that `gaiad tx ibc client create` takes
//	membershipfixture capture --rpc URL --client-id ID --sequence N --out FILE
//	    proves the IBC v2 packet commitment (ID, N) and the absence of its
//	    receipt at the node's latest height, and writes FILE
package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	contractMembership "relayer/bindings/Membership"
	spectreContract "relayer/bindings/SpectreClient"
	"relayer/client"
	"relayer/utils"

	rpchttp "github.com/cometbft/cometbft/rpc/client/http"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	clienttypes "github.com/cosmos/ibc-go/v10/modules/core/02-client/types"
	commitmenttypes "github.com/cosmos/ibc-go/v10/modules/core/23-commitment/types"
	commitmenttypesv2 "github.com/cosmos/ibc-go/v10/modules/core/23-commitment/types/v2"
	ibctm "github.com/cosmos/ibc-go/v10/modules/light-clients/07-tendermint"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

// IBC v2 host key bytes after the client id: ibc-go's host.PacketCommitmentKey
// and host.PacketReceiptKey, and what utils.IBCPath appends.
const (
	commitmentKeyByte = 1
	receiptKeyByte    = 2
)

// fixture is the file the Solidity test reads. Byte fields are 0x-hex.
type fixture struct {
	Description  string    `json:"description"`
	Source       string    `json:"source"`
	ChainID      string    `json:"chain_id"`
	CometBFT     string    `json:"cometbft"`
	App          string    `json:"app"`
	ClientID     string    `json:"client_id"`
	Sequence     uint64    `json:"sequence"`
	Height       int64     `json:"height"`
	ProofHeight  int64     `json:"proof_height"`
	AppHash      string    `json:"app_hash"`
	Membership   proofCase `json:"membership"`
	NonMember    proofCase `json:"non_membership"`
	CapturedWith string    `json:"captured_with"`
}

// proofCase is one key-value pair and its proof: an empty value is an absence.
// ProofProto is the ibc-go MerkleProof the chain returned, as protobuf; Proof is
// what the relayer makes of it, abi.encode(IMembershipMsgs.MerkleProof).
type proofCase struct {
	Path       []string `json:"path"`
	Value      string   `json:"value"`
	Proof      string   `json:"proof"`
	ProofProto string   `json:"proof_proto"`
	Depth      []int    `json:"inner_ops_per_proof"`
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "client-json":
		if len(os.Args) != 3 {
			usage()
		}
		err = writeClientJSON(os.Args[2])
	case "capture":
		err = capture(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "membershipfixture:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: membershipfixture client-json DIR\n"+
		"       membershipfixture capture --rpc URL --client-id ID --sequence N --out FILE [--source TEXT]")
	os.Exit(2)
}

// writeClientJSON writes a 07-tendermint client of a counterparty that does not
// exist. Nothing ever updates it: it is there so that the chain accepts a
// counterparty registration and IBC v2 sends through it.
func writeClientJSON(dir string) error {
	root := sha256.Sum256([]byte("spectre membership fixture: counterparty app hash"))
	vals := sha256.Sum256([]byte("spectre membership fixture: counterparty validators"))
	clientState := ibctm.NewClientState("counterparty-1", ibctm.DefaultTrustLevel,
		14*24*time.Hour, 21*24*time.Hour, 10*time.Second, clienttypes.NewHeight(1, 10),
		commitmenttypes.GetSDKSpecs(), []string{"upgrade", "upgradedIBCState"})
	consensusState := ibctm.NewConsensusState(time.Now().UTC(), commitmenttypes.NewMerkleRoot(root[:]), vals[:])

	registry := codectypes.NewInterfaceRegistry()
	ibctm.RegisterInterfaces(registry)
	cdc := codec.NewProtoCodec(registry)
	if err := clientState.Validate(); err != nil {
		return fmt.Errorf("client state: %w", err)
	}
	if err := consensusState.ValidateBasic(); err != nil {
		return fmt.Errorf("consensus state: %w", err)
	}
	csJSON, err := cdc.MarshalInterfaceJSON(clientState)
	if err != nil {
		return fmt.Errorf("encode client state: %w", err)
	}
	consJSON, err := cdc.MarshalInterfaceJSON(consensusState)
	if err != nil {
		return fmt.Errorf("encode consensus state: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "client_state.json"), csJSON, 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "consensus_state.json"), consJSON, 0o644)
}

func capture(args []string) error {
	flags := flag.NewFlagSet("capture", flag.ExitOnError)
	rpcURL := flags.String("rpc", "", "CometBFT RPC of the chain, e.g. http://127.0.0.1:36657")
	clientID := flags.String("client-id", "", "IBC v2 client the packet was sent through")
	sequence := flags.Uint64("sequence", 0, "sequence of a packet sent through it and not received")
	out := flags.String("out", "", "fixture file to write")
	source := flags.String("source", "", "how the chain was run, recorded in the fixture")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *rpcURL == "" || *clientID == "" || *sequence == 0 || *out == "" {
		return errors.New("--rpc, --client-id, --sequence and --out are required")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	rpc, err := rpchttp.New(*rpcURL, "/websocket")
	if err != nil {
		return fmt.Errorf("dial %s: %w", *rpcURL, err)
	}
	status, err := rpc.Status(ctx)
	if err != nil {
		return fmt.Errorf("status: %w", err)
	}
	abciInfo, err := rpc.ABCIInfo(ctx)
	if err != nil {
		return fmt.Errorf("abci_info: %w", err)
	}

	// client.ProvePath proves at height-1, against the app hash in the header of
	// height: the state after block height-1 is committed in block height.
	height := status.SyncInfo.LatestBlockHeight
	block, err := rpc.Block(ctx, &height)
	if err != nil {
		return fmt.Errorf("block %d: %w", height, err)
	}
	appHash := []byte(block.Block.Header.AppHash)
	if len(appHash) != 32 {
		return fmt.Errorf("app hash of block %d is %d bytes, want 32", height, len(appHash))
	}

	commitmentPath := utils.IBCPath(*clientID, *sequence, []byte{commitmentKeyByte})
	membership, err := proveCase(ctx, rpc, height, appHash, commitmentPath, true)
	if err != nil {
		return fmt.Errorf("packet commitment %s/%d: %w", *clientID, *sequence, err)
	}
	receiptPath := utils.IBCPath(*clientID, *sequence, []byte{receiptKeyByte})
	nonMembership, err := proveCase(ctx, rpc, height, appHash, receiptPath, false)
	if err != nil {
		return fmt.Errorf("packet receipt %s/%d: %w", *clientID, *sequence, err)
	}

	f := fixture{
		Description: "ICS-23 proofs from a running Cosmos SDK chain for Membership.sol (#599 MB-01): " +
			"the IBC v2 packet commitment (membership) and the absence of the packet receipt (non_membership), " +
			"both under app_hash, the app hash of block height. proof_proto is the protobuf proof the chain returned, " +
			"proof its abi.encode(IMembershipMsgs.MerkleProof). Written by relayer/membershipfixture.",
		Source:       *source,
		ChainID:      status.NodeInfo.Network,
		CometBFT:     status.NodeInfo.Version,
		App:          strings.TrimSpace(abciInfo.Response.Data + " " + abciInfo.Response.Version),
		ClientID:     *clientID,
		Sequence:     *sequence,
		Height:       height,
		ProofHeight:  height - 1,
		AppHash:      hexutil.Encode(appHash),
		Membership:   membership,
		NonMember:    nonMembership,
		CapturedWith: "client.ProvePath + client.ParseCommitmentProof, verified by ibc-go MerkleProof before writing",
	}
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(*out, append(data, '\n'), 0o644)
}

// proveCase fetches the proof of path at height the way the relayer does,
// requires it to say what is expected (a 32-byte commitment, or nothing), checks
// it with ibc-go's verifier against appHash, and encodes it for Membership.sol.
func proveCase(
	ctx context.Context,
	rpc *rpchttp.HTTP,
	height int64,
	appHash []byte,
	path [][]byte,
	present bool,
) (proofCase, error) {
	value, proof, err := client.ProvePath(ctx, rpc, height, path)
	if err != nil {
		return proofCase{}, err
	}
	if present && len(value) != 32 {
		return proofCase{}, fmt.Errorf("value is %d bytes, want a 32-byte commitment", len(value))
	}
	if !present && len(value) != 0 {
		return proofCase{}, fmt.Errorf("value is %d bytes, want none", len(value))
	}
	if err := verifyWithIBCGo(proof, appHash, path, value); err != nil {
		return proofCase{}, err
	}
	encoded, depth, err := encodeForMembership(proof)
	if err != nil {
		return proofCase{}, err
	}
	raw, err := proof.Marshal()
	if err != nil {
		return proofCase{}, fmt.Errorf("encode the proof as protobuf: %w", err)
	}
	hexPath := make([]string, len(path))
	for i, segment := range path {
		hexPath[i] = hexutil.Encode(segment)
	}
	return proofCase{
		Path:       hexPath,
		Value:      hexutil.Encode(value),
		Proof:      hexutil.Encode(encoded),
		ProofProto: hexutil.Encode(raw),
		Depth:      depth,
	}, nil
}

// verifyWithIBCGo checks proof with ibc-go's own verifier against appHash: a
// 32-byte value is proven present, an empty one absent.
func verifyWithIBCGo(proof *commitmenttypes.MerkleProof, appHash []byte, path [][]byte, value []byte) error {
	merklePath := commitmenttypesv2.NewMerklePath(path...)
	root := commitmenttypes.NewMerkleRoot(appHash)
	switch len(value) {
	case 0:
		if err := proof.VerifyNonMembership(commitmenttypes.GetSDKSpecs(), root, merklePath); err != nil {
			return fmt.Errorf("ibc-go rejects the non-membership proof: %w", err)
		}
	case 32:
		if err := proof.VerifyMembership(commitmenttypes.GetSDKSpecs(), root, merklePath, value); err != nil {
			return fmt.Errorf("ibc-go rejects the membership proof: %w", err)
		}
	default:
		return fmt.Errorf("value is %d bytes, want a 32-byte commitment or none", len(value))
	}
	return nil
}

// encodeForMembership converts proof the way the relayer does, one
// client.ParseCommitmentProof per level, and ABI-encodes it for Membership.sol.
// depth is the number of inner ops at each level; for an absence, its deeper
// neighbour's.
func encodeForMembership(proof *commitmenttypes.MerkleProof) ([]byte, []int, error) {
	merkleProof := spectreContract.IMembershipMsgsMerkleProof{}
	var depth []int
	for _, p := range proof.Proofs {
		parsed, err := client.ParseCommitmentProof(p)
		if err != nil {
			return nil, nil, err
		}
		merkleProof.Proofs = append(merkleProof.Proofs, *parsed)
		if exist := p.GetExist(); exist != nil {
			depth = append(depth, len(exist.Path))
		} else if nonExist := p.GetNonexist(); nonExist != nil {
			// The deeper neighbour bounds how much of the tree the proof walks
			n := 0
			if nonExist.Left != nil {
				n = len(nonExist.Left.Path)
			}
			if nonExist.Right != nil && len(nonExist.Right.Path) > n {
				n = len(nonExist.Right.Path)
			}
			depth = append(depth, n)
		}
	}
	encoded, err := encodeMerkleProof(merkleProof)
	if err != nil {
		return nil, nil, err
	}
	return encoded, depth, nil
}

// encodeMerkleProof is abi.encode(IMembershipMsgs.MerkleProof), with the tuple
// type taken from Membership.sol's own ABI.
func encodeMerkleProof(proof spectreContract.IMembershipMsgsMerkleProof) ([]byte, error) {
	membershipABI, err := contractMembership.ContractMembershipMetaData.GetAbi()
	if err != nil {
		return nil, err
	}
	method, ok := membershipABI.Methods["verifyMembership"]
	if !ok || len(method.Inputs) != 3 || method.Inputs[2].Type.Elem == nil {
		return nil, errors.New("Membership ABI has no verifyMembership(bytes32, KVPair[], MerkleProof[])")
	}
	return abi.Arguments{{Type: *method.Inputs[2].Type.Elem}}.Pack(proof)
}
