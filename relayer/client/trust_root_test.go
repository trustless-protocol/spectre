package client

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"relayer/rpcmock"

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
	"github.com/ethereum/go-ethereum/crypto"
)

const (
	trustRootChainID         = "trust-root-1"
	trustRootHeight    int64 = 10
	trustRootUnbonding       = 21 * 24 * time.Hour
)

// trustRootChain is one signed block of a stand-in Cosmos chain: its header, the
// commit for it signed by every member of a four-validator set, and that set.
type trustRootChain struct {
	header *commettypes.Header
	commit *commettypes.Commit
	vals   *commettypes.ValidatorSet
}

// newTrustRootChain signs a block at trustRootHeight. appHash tells two chains
// apart: another value gives another header hash, signed just as validly, which
// is what a fake chain looks like to a client that has not pinned its root.
func newTrustRootChain(t *testing.T, appHash string) trustRootChain {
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
		ChainID:            trustRootChainID,
		Height:             trustRootHeight,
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
	voteSet := commettypes.NewVoteSet(trustRootChainID, trustRootHeight, 0, cmtproto.PrecommitType, vals)
	extCommit, err := commettypes.MakeExtCommit(blockID, trustRootHeight, 0, voteSet, signers, header.Time, false)
	if err != nil {
		t.Fatalf("sign the block: %v", err)
	}
	return trustRootChain{header: header, commit: extCommit.ToCommit(), vals: vals}
}

// serveTrustRootChain makes node answer as a node of chain whose latest block is
// the signed one, with the same validator set at every height.
func serveTrustRootChain(node *rpcmock.CosmosNode, chain trustRootChain, unbonding time.Duration) {
	node.Handle("status", func(json.RawMessage) (any, error) {
		return &coretypes.ResultStatus{
			NodeInfo: p2p.DefaultNodeInfo{},
			SyncInfo: coretypes.SyncInfo{LatestBlockHeight: chain.header.Height},
		}, nil
	})
	node.Handle("commit", func(json.RawMessage) (any, error) {
		return &coretypes.ResultCommit{
			SignedHeader:    commettypes.SignedHeader{Header: chain.header, Commit: chain.commit},
			CanonicalCommit: true,
		}, nil
	})
	node.Handle("validators", func(json.RawMessage) (any, error) {
		return &coretypes.ResultValidators{
			BlockHeight: chain.header.Height,
			Validators:  chain.vals.Validators,
			Count:       chain.vals.Size(),
			Total:       chain.vals.Size(),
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

func TestGetGenesis_ChecksTheTrustRoot(t *testing.T) {
	real := newTrustRootChain(t, "real")
	fake := newTrustRootChain(t, "fake")
	realHash := real.header.Hash()
	unbondingSeconds := uint32(trustRootUnbonding.Seconds())

	primary := func(t *testing.T, chain trustRootChain, unbonding time.Duration) *rpcmock.CosmosNode {
		t.Helper()
		node := rpcmock.NewCosmosNode(t)
		serveTrustRootChain(node, chain, unbonding)
		return node
	}
	witness := func(t *testing.T, name string, chain trustRootChain, unbonding time.Duration) TrustRootWitness {
		t.Helper()
		return TrustRootWitness{Name: name, Client: primary(t, chain, unbonding).Client(t)}
	}
	refused := func(t *testing.T, err error, want ...string) {
		t.Helper()
		if err == nil {
			t.Fatal("the trust root was accepted; want it refused")
		}
		for _, w := range want {
			if !strings.Contains(err.Error(), w) {
				t.Fatalf("error = %v; want it to mention %q", err, w)
			}
		}
	}

	t.Run("unchecked, it trusts the primary's latest block and says it is not pinned", func(t *testing.T) {
		node := primary(t, real, trustRootUnbonding)

		genesis, err := GetGenesis(node.Client(t), TrustRootCheck{}, 0, "2/3", "", 0)
		if err != nil {
			t.Fatalf("GetGenesis: %v", err)
		}

		encoded, err := EncodeConsensusState(genesis.TrustedConsensusState)
		if err != nil {
			t.Fatalf("encode consensus state: %v", err)
		}
		want := TrustRoot{
			ChainID:            trustRootChainID,
			Height:             uint64(trustRootHeight),
			BlockHash:          fmt.Sprintf("0x%x", []byte(realHash)), // HexBytes prints upper case even for %x
			ConsensusStateHash: crypto.Keccak256Hash(encoded).Hex(),
			TrustingPeriod:     unbondingSeconds * 2 / 3,
			UnbondingPeriod:    unbondingSeconds,
		}
		if genesis.TrustRoot != want {
			t.Fatalf("trust root = %+v\nwant %+v", genesis.TrustRoot, want)
		}
	})

	t.Run("pinned and witnessed, it trusts the block and records how", func(t *testing.T) {
		node := primary(t, real, trustRootUnbonding)
		check := TrustRootCheck{
			Height:          trustRootHeight,
			Hash:            realHash,
			UnbondingPeriod: unbondingSeconds,
			Witnesses: []TrustRootWitness{
				witness(t, "w1", real, trustRootUnbonding),
				witness(t, "w2", real, trustRootUnbonding),
			},
		}

		genesis, err := GetGenesis(node.Client(t), check, 0, "2/3", "", 0)
		if err != nil {
			t.Fatalf("GetGenesis: %v", err)
		}
		if !genesis.TrustRoot.Pinned || genesis.TrustRoot.Witnesses != 2 {
			t.Fatalf("trust root = %+v; want it pinned with two witnesses", genesis.TrustRoot)
		}
	})

	t.Run("a primary whose commit its validators did not sign", func(t *testing.T) {
		forged := real
		commit := *real.commit
		commit.Signatures = append([]commettypes.CommitSig(nil), real.commit.Signatures...)
		commit.Signatures[0].Signature = bytes.Repeat([]byte{0x01}, len(commit.Signatures[0].Signature))
		forged.commit = &commit
		node := primary(t, forged, trustRootUnbonding)

		_, err := GetGenesis(node.Client(t), TrustRootCheck{}, 0, "2/3", "", 0)

		refused(t, err, "not signed by its validator set")
	})

	t.Run("a primary serving another block than the trusted hash", func(t *testing.T) {
		node := primary(t, fake, trustRootUnbonding)

		_, err := GetGenesis(node.Client(t), TrustRootCheck{Height: trustRootHeight, Hash: realHash}, 0, "2/3", "", 0)

		refused(t, err, "not the trusted hash", fmt.Sprintf("%X", realHash))
	})

	t.Run("an unbonding period other than the expected one", func(t *testing.T) {
		node := primary(t, real, trustRootUnbonding)

		_, err := GetGenesis(node.Client(t), TrustRootCheck{UnbondingPeriod: unbondingSeconds + 1}, 0, "2/3", "", 0)

		refused(t, err, "not the expected")
	})

	t.Run("a witness that reports another block", func(t *testing.T) {
		node := primary(t, real, trustRootUnbonding)
		check := TrustRootCheck{Witnesses: []TrustRootWitness{
			witness(t, "w-real", real, trustRootUnbonding),
			witness(t, "w-fake", fake, trustRootUnbonding),
		}}

		_, err := GetGenesis(node.Client(t), check, 0, "2/3", "", 0)

		refused(t, err, "witness w-fake: header hashes to")
		if strings.Contains(err.Error(), "w-real") {
			t.Fatalf("error = %v; the agreeing witness is not a problem", err)
		}
	})

	t.Run("a witness that reports another unbonding period", func(t *testing.T) {
		node := primary(t, real, trustRootUnbonding)
		check := TrustRootCheck{Witnesses: []TrustRootWitness{witness(t, "w1", real, 14*24*time.Hour)}}

		_, err := GetGenesis(node.Client(t), check, 0, "2/3", "", 0)

		refused(t, err, "witness w1: unbonding period")
	})

	t.Run("a witness that cannot answer", func(t *testing.T) {
		node := primary(t, real, trustRootUnbonding)
		silent := TrustRootWitness{Name: "w-silent", Client: rpcmock.NewCosmosNode(t).Client(t)}
		// An explicit height, so the witness is first asked for the header itself.
		check := TrustRootCheck{Height: trustRootHeight, Witnesses: []TrustRootWitness{silent}}

		_, err := GetGenesis(node.Client(t), check, 0, "2/3", "", 0)

		refused(t, err, "witness w-silent: failed to fetch the header")
	})
}

func TestVerifyTrustedHeader(t *testing.T) {
	chain := newTrustRootChain(t, "real")
	lightBlock := func() *LightBlock {
		commit := *chain.commit
		commit.Signatures = append([]commettypes.CommitSig(nil), chain.commit.Signatures...)
		return &LightBlock{
			SignedHeader: commettypes.SignedHeader{Header: chain.header, Commit: &commit},
			ValSet:       *chain.vals,
			BlockHeight:  trustRootHeight,
		}
	}

	if err := verifyTrustedHeader(lightBlock()); err != nil {
		t.Fatalf("a block signed by its whole set was refused: %v", err)
	}

	t.Run("a header at another height than the one asked for", func(t *testing.T) {
		block := lightBlock()
		block.BlockHeight = trustRootHeight + 1
		if err := verifyTrustedHeader(block); err == nil || !strings.Contains(err.Error(), "asked for the header at height 11") {
			t.Fatalf("err = %v; want the height mismatch refused", err)
		}
	})

	t.Run("a commit with a signature its validator did not make", func(t *testing.T) {
		block := lightBlock()
		forged := append([]byte(nil), block.SignedHeader.Commit.Signatures[0].Signature...)
		forged[0] ^= 0xff
		block.SignedHeader.Commit.Signatures[0].Signature = forged
		if err := verifyTrustedHeader(block); err == nil || !strings.Contains(err.Error(), "not signed by its validator set") {
			t.Fatalf("err = %v; want the forged signature refused", err)
		}
	})
}

func TestSelectTrustedHeight(t *testing.T) {
	statusNode := func(t *testing.T, latest int64) *rpcmock.CosmosNode {
		t.Helper()
		node := rpcmock.NewCosmosNode(t)
		node.Handle("status", func(json.RawMessage) (any, error) {
			return &coretypes.ResultStatus{NodeInfo: p2p.DefaultNodeInfo{}, SyncInfo: coretypes.SyncInfo{LatestBlockHeight: latest}}, nil
		})
		return node
	}
	witnessAt := func(t *testing.T, latest int64) TrustRootWitness {
		return TrustRootWitness{Name: fmt.Sprintf("w%d", latest), Client: statusNode(t, latest).Client(t)}
	}

	t.Run("an explicit height is used without asking anyone", func(t *testing.T) {
		node := rpcmock.NewCosmosNode(t)
		height, err := selectTrustedHeight(t.Context(), node.Client(t), TrustRootCheck{Height: 42})
		if err != nil || height != 42 {
			t.Fatalf("height=%d err=%v; want 42", height, err)
		}
		if n := node.Calls("status"); n != 0 {
			t.Fatalf("asked for status %d time(s)", n)
		}
	})

	t.Run("otherwise the lowest latest height, which every source can serve", func(t *testing.T) {
		check := TrustRootCheck{Witnesses: []TrustRootWitness{witnessAt(t, 108), witnessAt(t, 107)}}
		height, err := selectTrustedHeight(t.Context(), statusNode(t, 110).Client(t), check)
		if err != nil || height != 107 {
			t.Fatalf("height=%d err=%v; want 107", height, err)
		}
	})

	t.Run("a witness far behind is refused rather than followed into the past", func(t *testing.T) {
		check := TrustRootCheck{Witnesses: []TrustRootWitness{witnessAt(t, 10)}}
		_, err := selectTrustedHeight(t.Context(), statusNode(t, 10+maxWitnessLagBlocks+1).Client(t), check)
		if err == nil || !strings.Contains(err.Error(), "blocks behind") {
			t.Fatalf("err = %v; want the lagging witness refused", err)
		}
	})
}

func TestCheckTrustRootAgreement_NamesEveryProblem(t *testing.T) {
	primaryHash := bytes.Repeat([]byte{0xaa}, 32)
	check := TrustRootCheck{Hash: bytes.Repeat([]byte{0xbb}, 32)}
	primary := trustRootObservation{source: "primary", blockHash: primaryHash, unbonding: 100}
	witnesses := []trustRootObservation{
		{source: "witness agrees", blockHash: primaryHash, unbonding: 100},
		{source: "witness down", err: fmt.Errorf("connection refused")},
		{source: "witness other chain", blockHash: bytes.Repeat([]byte{0xcc}, 32), unbonding: 100},
	}

	err := checkTrustRootAgreement(7, check, primary, witnesses)

	if err == nil {
		t.Fatal("accepted; want refused")
	}
	for _, want := range []string{"height 7", "not the trusted hash", "witness down: connection refused", "witness other chain: header hashes to"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %v; want it to mention %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "witness agrees") {
		t.Fatalf("error = %v; the agreeing witness is not a problem", err)
	}
	if err := checkTrustRootAgreement(7, TrustRootCheck{}, primary, witnesses[:1]); err != nil {
		t.Fatalf("an agreeing witness was refused: %v", err)
	}
}

func TestTrustRootCheck_Validate(t *testing.T) {
	hash := bytes.Repeat([]byte{1}, 32)
	for _, tc := range []struct {
		name  string
		check TrustRootCheck
		want  string
	}{
		{"a hash without its height", TrustRootCheck{Hash: hash}, "needs the height"},
		{"a short hash", TrustRootCheck{Height: 5, Hash: hash[:20]}, "is 20 bytes"},
		{"a negative height", TrustRootCheck{Height: -1}, "negative"},
		{"a witness without a client", TrustRootCheck{Witnesses: []TrustRootWitness{{Name: "w"}}}, "has no client"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.check.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v; want %q", err, tc.want)
			}
		})
	}
	if err := (TrustRootCheck{Height: 5, Hash: hash}).Validate(); err != nil {
		t.Fatalf("a usable check was refused: %v", err)
	}
}

func TestParseTrustedHash(t *testing.T) {
	want := bytes.Repeat([]byte{0xab}, 32)
	for _, text := range []string{fmt.Sprintf("%X", want), fmt.Sprintf("0x%x", want), fmt.Sprintf(" %x\n", want)} {
		got, err := ParseTrustedHash(text)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("ParseTrustedHash(%q) = %x, %v", text, got, err)
		}
	}
	for _, text := range []string{"not-hex", "abcd"} {
		if _, err := ParseTrustedHash(text); err == nil {
			t.Fatalf("ParseTrustedHash(%q) accepted a value that is not a 32-byte hash", text)
		}
	}
}
