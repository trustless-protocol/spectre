// Package clienttest holds fixtures for the tests of relayer/client and of the
// commands built on it. Only _test.go files import it, so it is never linked into
// the relayer binary despite importing testing. Like rpcmock, it imports nothing
// from the relayer, so relayer/client's own tests can use it.
package clienttest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"testing"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	cmted25519 "github.com/cometbft/cometbft/crypto/ed25519"
	"github.com/cometbft/cometbft/crypto/tmhash"
	"github.com/cometbft/cometbft/p2p"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	cmtversion "github.com/cometbft/cometbft/proto/tendermint/version"
	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	commettypes "github.com/cometbft/cometbft/types"
	"github.com/cometbft/cometbft/version"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/cosmos/gogoproto/proto"

	"relayer/rpcmock"
)

// SignedChain is one signed block of a stand-in Cosmos chain: its header, the
// commit for it signed by every member of a four-validator set, and that set.
type SignedChain struct {
	Header *commettypes.Header
	Commit *commettypes.Commit
	Vals   *commettypes.ValidatorSet
}

// NewSignedChain signs a block of chainID at height. appHash tells two chains
// apart: another value gives another header hash, signed just as validly, which
// is what a fake chain looks like to a client that has not pinned its root.
func NewSignedChain(t testing.TB, chainID string, height int64, appHash string) SignedChain {
	t.Helper()
	privVals := make([]commettypes.PrivValidator, 4)
	validators := make([]*commettypes.Validator, len(privVals))
	for i := range privVals {
		privVal := commettypes.NewMockPVWithParams(
			cmted25519.GenPrivKeyFromSecret(fmt.Appendf(nil, "trust-root-%d", i)), false, false)
		pubKey, err := privVal.GetPubKey()
		if err != nil {
			t.Fatalf("validator %d public key: %v", i, err)
		}
		privVals[i] = privVal
		validators[i] = commettypes.NewValidator(pubKey, 10)
	}
	vals := commettypes.NewValidatorSet(validators)

	// MakeExtCommit gives validator index i to its i-th signer, so the signers go in
	// the order of the set, which NewValidatorSet sorted.
	signers := make([]commettypes.PrivValidator, len(privVals))
	for i, validator := range vals.Validators {
		for _, privVal := range privVals {
			pubKey, _ := privVal.GetPubKey()
			if bytes.Equal(pubKey.Address(), validator.Address) {
				signers[i] = privVal
			}
		}
	}

	header := &commettypes.Header{
		Version:            cmtversion.Consensus{Block: version.BlockProtocol},
		ChainID:            chainID,
		Height:             height,
		Time:               time.Unix(1_700_000_000, 0).UTC(),
		ValidatorsHash:     vals.Hash(),
		NextValidatorsHash: vals.Hash(),
		ConsensusHash:      tmhash.Sum([]byte("consensus params")),
		AppHash:            tmhash.Sum([]byte(appHash)),
		ProposerAddress:    vals.Validators[0].Address,
	}
	blockID := commettypes.BlockID{
		Hash:          header.Hash(),
		PartSetHeader: commettypes.PartSetHeader{Total: 1, Hash: tmhash.Sum([]byte("parts"))},
	}
	voteSet := commettypes.NewVoteSet(chainID, height, 0, cmtproto.PrecommitType, vals)
	extCommit, err := commettypes.MakeExtCommit(blockID, height, 0, voteSet, signers, header.Time, false)
	if err != nil {
		t.Fatalf("sign the block: %v", err)
	}
	return SignedChain{Header: header, Commit: extCommit.ToCommit(), Vals: vals}
}

// ServeSignedChain makes node answer as a node of chain whose latest block is the
// signed one, with the same validator set at every height and the given staking
// unbonding period. Like a real node, it refuses a header above its latest block.
func ServeSignedChain(node *rpcmock.CosmosNode, chain SignedChain, unbonding time.Duration) {
	node.Handle("status", func(json.RawMessage) (any, error) {
		return &coretypes.ResultStatus{
			NodeInfo: p2p.DefaultNodeInfo{},
			SyncInfo: coretypes.SyncInfo{LatestBlockHeight: chain.Header.Height},
		}, nil
	})
	node.Handle("commit", func(params json.RawMessage) (any, error) {
		var asked struct {
			Height string `json:"height"`
		}
		if err := json.Unmarshal(params, &asked); err != nil {
			return nil, err
		}
		if asked.Height != "" {
			height, err := strconv.ParseInt(asked.Height, 10, 64)
			if err != nil {
				return nil, err
			}
			if height > chain.Header.Height {
				return nil, fmt.Errorf("height %d must be less than or equal to the current blockchain height %d",
					height, chain.Header.Height)
			}
		}
		return &coretypes.ResultCommit{
			SignedHeader:    commettypes.SignedHeader{Header: chain.Header, Commit: chain.Commit},
			CanonicalCommit: true,
		}, nil
	})
	node.Handle("validators", func(json.RawMessage) (any, error) {
		return &coretypes.ResultValidators{
			BlockHeight: chain.Header.Height,
			Validators:  chain.Vals.Validators,
			Count:       chain.Vals.Size(),
			Total:       chain.Vals.Size(),
		}, nil
	})
	node.Handle("abci_query", func(json.RawMessage) (any, error) {
		params := stakingtypes.DefaultParams()
		params.UnbondingTime = unbonding
		value, err := proto.Marshal(&stakingtypes.QueryParamsResponse{Params: params})
		if err != nil {
			return nil, err
		}
		return &coretypes.ResultABCIQuery{Response: abci.ResponseQuery{Value: value}}, nil
	})
}
