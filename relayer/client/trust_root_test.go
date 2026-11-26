package client

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"relayer/client/clienttest"
	"relayer/rpcmock"

	"github.com/cometbft/cometbft/p2p"
	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	commettypes "github.com/cometbft/cometbft/types"
	"github.com/ethereum/go-ethereum/crypto"
)

const (
	trustRootChainID         = "trust-root-1"
	trustRootHeight    int64 = 10
	trustRootUnbonding       = 21 * 24 * time.Hour
)

func TestGetGenesis_ChecksTheTrustRoot(t *testing.T) {
	real := clienttest.NewSignedChain(t, trustRootChainID, trustRootHeight, "real")
	fake := clienttest.NewSignedChain(t, trustRootChainID, trustRootHeight, "fake")
	realHash := real.Header.Hash()
	unbondingSeconds := uint32(trustRootUnbonding.Seconds())

	primary := func(t *testing.T, chain clienttest.SignedChain, unbonding time.Duration) *rpcmock.CosmosNode {
		t.Helper()
		node := rpcmock.NewCosmosNode(t)
		clienttest.ServeSignedChain(node, chain, unbonding)
		return node
	}
	witness := func(t *testing.T, name string, chain clienttest.SignedChain, unbonding time.Duration) TrustRootWitness {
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

	t.Run("unchecked, it trusts the primary's latest block and warns that nothing confirmed it", func(t *testing.T) {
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
		if !reflect.DeepEqual(genesis.TrustRoot, want) {
			t.Fatalf("trust root = %+v\nwant %+v", genesis.TrustRoot, want)
		}
		if warnings := genesis.TrustRoot.Warnings(); len(warnings) != 1 || !strings.Contains(warnings[0], "not cross-checked") {
			t.Fatalf("warnings = %q; want one saying the trust root was not cross-checked", warnings)
		}
	})

	t.Run("a list of witnesses that all agree is enough without a trusted hash", func(t *testing.T) {
		node := primary(t, real, trustRootUnbonding)
		check := TrustRootCheck{Witnesses: []TrustRootWitness{
			witness(t, "w1", real, trustRootUnbonding),
			witness(t, "w2", real, trustRootUnbonding),
		}}

		genesis, err := GetGenesis(node.Client(t), check, 0, "2/3", "", 0)
		if err != nil {
			t.Fatalf("GetGenesis: %v", err)
		}
		if root := genesis.TrustRoot; root.Pinned || root.Witnesses != 2 || len(root.Warnings()) != 0 {
			t.Fatalf("trust root = %+v, warnings %q; want two witnesses and no warning", root, root.Warnings())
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
		if root := genesis.TrustRoot; !root.Pinned || !root.UnbondingPinned || root.Witnesses != 2 {
			t.Fatalf("trust root = %+v; want it and its unbonding period pinned, with two witnesses", root)
		}
	})

	// The hash covers the header, not the staking unbonding period, from which the
	// default trusting period is derived.
	t.Run("pinned by a trusted hash alone, it warns that nothing confirmed the unbonding period", func(t *testing.T) {
		node := primary(t, real, trustRootUnbonding)

		genesis, err := GetGenesis(node.Client(t), TrustRootCheck{Height: trustRootHeight, Hash: realHash}, 0, "2/3", "", 0)
		if err != nil {
			t.Fatalf("GetGenesis: %v", err)
		}
		warnings := genesis.TrustRoot.Warnings()
		if len(warnings) != 1 ||
			!strings.Contains(warnings[0], fmt.Sprintf("unbonding period (%ds) was not cross-checked", unbondingSeconds)) {
			t.Fatalf("warnings = %q; want one saying nothing confirmed the unbonding period", warnings)
		}

		check := TrustRootCheck{Height: trustRootHeight, Hash: realHash, UnbondingPeriod: unbondingSeconds}
		genesis, err = GetGenesis(node.Client(t), check, 0, "2/3", "", 0)
		if err != nil {
			t.Fatalf("GetGenesis: %v", err)
		}
		if warnings := genesis.TrustRoot.Warnings(); len(warnings) != 0 {
			t.Fatalf("warnings = %q; want none once --unbonding-period confirmed it", warnings)
		}
	})

	t.Run("a primary whose commit its validators did not sign", func(t *testing.T) {
		forged := real
		commit := *real.Commit
		commit.Signatures = append([]commettypes.CommitSig(nil), real.Commit.Signatures...)
		commit.Signatures[0].Signature = bytes.Repeat([]byte{0x01}, len(commit.Signatures[0].Signature))
		forged.Commit = &commit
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

	silent := func(t *testing.T) TrustRootWitness {
		return TrustRootWitness{Name: "w-silent", Client: rpcmock.NewCosmosNode(t).Client(t)}
	}

	t.Run("a witness that cannot answer is skipped with a warning", func(t *testing.T) {
		node := primary(t, real, trustRootUnbonding)
		check := TrustRootCheck{Witnesses: []TrustRootWitness{witness(t, "w1", real, trustRootUnbonding), silent(t)}}

		genesis, err := GetGenesis(node.Client(t), check, 0, "2/3", "", 0)
		if err != nil {
			t.Fatalf("GetGenesis: %v", err)
		}
		root := genesis.TrustRoot
		if root.Witnesses != 1 || len(root.UnansweredWitnesses) != 1 ||
			!strings.Contains(root.UnansweredWitnesses[0], "witness w-silent: did not answer: failed to report its latest block") {
			t.Fatalf("trust root = %+v; want one agreeing witness and w-silent listed as unanswered", root)
		}
		warnings := root.Warnings()
		if len(warnings) != 1 || !strings.Contains(warnings[0], "skipped witness w-silent") {
			t.Fatalf("warnings = %q; want only the skipped witness", warnings)
		}
	})

	t.Run("with every witness silent, the primary alone still builds the client, with warnings", func(t *testing.T) {
		node := primary(t, real, trustRootUnbonding)
		// With an explicit height too, a witness that is down is skipped.
		check := TrustRootCheck{Height: trustRootHeight, Witnesses: []TrustRootWitness{silent(t)}}

		genesis, err := GetGenesis(node.Client(t), check, 0, "2/3", "", 0)
		if err != nil {
			t.Fatalf("GetGenesis: %v", err)
		}
		warnings := genesis.TrustRoot.Warnings()
		if genesis.TrustRoot.Witnesses != 0 || len(warnings) != 2 ||
			!strings.Contains(warnings[0], "skipped witness w-silent") || !strings.Contains(warnings[1], "not cross-checked") {
			t.Fatalf("trust root = %+v, warnings %q; want no confirmation and both warnings", genesis.TrustRoot, warnings)
		}
	})

	// The height comes from the primary's latest block, so a witness that answers
	// but cannot serve it is not skipped: a primary could otherwise choose a height
	// no witness holds and be trusted alone.
	t.Run("a primary far ahead of every witness is refused, not trusted alone", func(t *testing.T) {
		node := primary(t, clienttest.NewSignedChain(t, trustRootChainID, 500, "fake"), trustRootUnbonding)
		check := TrustRootCheck{Witnesses: []TrustRootWitness{witness(t, "w1", real, trustRootUnbonding)}}

		_, err := GetGenesis(node.Client(t), check, 0, "2/3", "", 0)

		refused(t, err, "witness w1: latest block 10, 490 behind the primary's 500", "--trusted-block")
	})

	t.Run("a primary behind what a witness still holds is refused, not trusted alone", func(t *testing.T) {
		node := primary(t, fake, trustRootUnbonding)
		pruned := rpcmock.NewCosmosNode(t)
		clienttest.ServeSignedChain(pruned, clienttest.NewSignedChain(t, trustRootChainID, 300, "real"), trustRootUnbonding)
		pruned.Handle("commit", func(json.RawMessage) (any, error) {
			return nil, fmt.Errorf("height %d is not available, lowest height is 200", trustRootHeight)
		})
		check := TrustRootCheck{Witnesses: []TrustRootWitness{{Name: "w-pruned", Client: pruned.Client(t)}}}

		_, err := GetGenesis(node.Client(t), check, 0, "2/3", "", 0)

		refused(t, err, "witness w-pruned: did not serve the header at height 10", "its own latest block is 300")
	})

	// The operator's height may have been read off the primary, which can report
	// the heights of a fake chain: above every witness's latest block, or below what
	// they keep. A witness that answers but cannot serve it is refused, not skipped,
	// or the primary would be trusted alone.
	t.Run("a height read off a primary far ahead of every witness is refused, not trusted alone", func(t *testing.T) {
		node := primary(t, clienttest.NewSignedChain(t, trustRootChainID, 500, "fake"), trustRootUnbonding)
		check := TrustRootCheck{Height: 500, Witnesses: []TrustRootWitness{witness(t, "w1", real, trustRootUnbonding)}}

		_, err := GetGenesis(node.Client(t), check, 0, "2/3", "", 0)

		refused(t, err, "witness w1: latest block 10, below the trusted height 500", "--trusted-block")
	})

	t.Run("a height a witness no longer holds is refused, not trusted alone", func(t *testing.T) {
		node := primary(t, fake, trustRootUnbonding)
		pruned := rpcmock.NewCosmosNode(t)
		clienttest.ServeSignedChain(pruned, clienttest.NewSignedChain(t, trustRootChainID, 300, "real"), trustRootUnbonding)
		pruned.Handle("commit", func(json.RawMessage) (any, error) {
			return nil, fmt.Errorf("height %d is not available, lowest height is 200", trustRootHeight)
		})
		check := TrustRootCheck{Height: trustRootHeight, Witnesses: []TrustRootWitness{{Name: "w-pruned", Client: pruned.Client(t)}}}

		_, err := GetGenesis(node.Client(t), check, 0, "2/3", "", 0)

		refused(t, err, "witness w-pruned: did not serve the header at height 10", "its own latest block is 300")
	})

	t.Run("a witness that reports another block stops it even when it then fails to answer", func(t *testing.T) {
		node := primary(t, fake, trustRootUnbonding)
		dissenting := rpcmock.NewCosmosNode(t)
		clienttest.ServeSignedChain(dissenting, real, trustRootUnbonding)
		dissenting.Handle("abci_query", func(json.RawMessage) (any, error) {
			return nil, fmt.Errorf("query unavailable")
		})
		check := TrustRootCheck{Witnesses: []TrustRootWitness{{Name: "w-real", Client: dissenting.Client(t)}}}

		_, err := GetGenesis(node.Client(t), check, 0, "2/3", "", 0)

		refused(t, err, "witness w-real: header hashes to")
	})

	t.Run("a witness that reports the same block, then fails to report the unbonding period, is skipped", func(t *testing.T) {
		node := primary(t, real, trustRootUnbonding)
		noUnbonding := rpcmock.NewCosmosNode(t)
		clienttest.ServeSignedChain(noUnbonding, real, trustRootUnbonding)
		noUnbonding.Handle("abci_query", func(json.RawMessage) (any, error) {
			return nil, fmt.Errorf("query unavailable")
		})
		check := TrustRootCheck{Witnesses: []TrustRootWitness{
			witness(t, "w1", real, trustRootUnbonding),
			{Name: "w-no-unbonding", Client: noUnbonding.Client(t)},
		}}

		genesis, err := GetGenesis(node.Client(t), check, 0, "2/3", "", 0)
		if err != nil {
			t.Fatalf("GetGenesis: %v", err)
		}
		if root := genesis.TrustRoot; root.Witnesses != 1 || len(root.UnansweredWitnesses) != 1 ||
			!strings.Contains(root.UnansweredWitnesses[0], "witness w-no-unbonding: did not answer: failed to get the unbonding period") {
			t.Fatalf("trust root = %+v; want one agreeing witness and w-no-unbonding skipped", root)
		}
	})

	t.Run("a witness that answers with a header at another height stops it", func(t *testing.T) {
		node := primary(t, real, trustRootUnbonding)
		later := clienttest.NewSignedChain(t, trustRootChainID, trustRootHeight+1, "real")
		check := TrustRootCheck{Height: trustRootHeight, Witnesses: []TrustRootWitness{
			witness(t, "w-later", later, trustRootUnbonding),
		}}

		_, err := GetGenesis(node.Client(t), check, 0, "2/3", "", 0)

		refused(t, err, "witness w-later: did not return the header at height 10")
	})

	t.Run("a witness that reports another block stops it even when another cannot answer", func(t *testing.T) {
		node := primary(t, real, trustRootUnbonding)
		check := TrustRootCheck{Witnesses: []TrustRootWitness{silent(t), witness(t, "w-fake", fake, trustRootUnbonding)}}

		_, err := GetGenesis(node.Client(t), check, 0, "2/3", "", 0)

		refused(t, err, "witness w-fake: header hashes to")
	})
}

func TestVerifyTrustedHeader(t *testing.T) {
	chain := clienttest.NewSignedChain(t, trustRootChainID, trustRootHeight, "real")
	lightBlock := func() *LightBlock {
		commit := *chain.Commit
		commit.Signatures = append([]commettypes.CommitSig(nil), chain.Commit.Signatures...)
		return &LightBlock{
			SignedHeader: commettypes.SignedHeader{Header: chain.Header, Commit: &commit},
			ValSet:       *chain.Vals,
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

	t.Run("an explicit height is used as given, and each witness reports its latest block", func(t *testing.T) {
		node := rpcmock.NewCosmosNode(t)
		check := TrustRootCheck{Height: 42, Witnesses: []TrustRootWitness{witnessAt(t, 30)}}
		height, tips, err := selectTrustedHeight(t.Context(), node.Client(t), check)
		if err != nil || height != 42 || !reflect.DeepEqual(tips, []witnessTip{{latest: 30}}) {
			t.Fatalf("height=%d tips=%v err=%v; want 42 and the witness's tip", height, tips, err)
		}
		if n := node.Calls("status"); n != 0 {
			t.Fatalf("asked the primary for status %d time(s)", n)
		}
	})

	t.Run("otherwise the lowest latest height, which every source can serve", func(t *testing.T) {
		check := TrustRootCheck{Witnesses: []TrustRootWitness{witnessAt(t, 108), witnessAt(t, 107)}}
		height, tips, err := selectTrustedHeight(t.Context(), statusNode(t, 110).Client(t), check)
		if err != nil || height != 107 || !reflect.DeepEqual(tips, []witnessTip{{latest: 108}, {latest: 107}}) {
			t.Fatalf("height=%d tips=%v err=%v; want 107 and both tips", height, tips, err)
		}
	})

	t.Run("a witness far behind stops it rather than being left out", func(t *testing.T) {
		latest := 10 + maxWitnessLagBlocks + 1
		check := TrustRootCheck{Witnesses: []TrustRootWitness{witnessAt(t, 10), witnessAt(t, latest-1)}}
		_, _, err := selectTrustedHeight(t.Context(), statusNode(t, latest).Client(t), check)
		if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("witness w10: latest block 10, %d behind", latest-10)) ||
			strings.Contains(err.Error(), fmt.Sprintf("witness w%d", latest-1)) {
			t.Fatalf("err = %v; want only w10 named as too far behind", err)
		}
	})

	t.Run("a witness that does not answer is left out", func(t *testing.T) {
		silent := TrustRootWitness{Name: "w-silent", Client: rpcmock.NewCosmosNode(t).Client(t)}
		check := TrustRootCheck{Witnesses: []TrustRootWitness{silent, witnessAt(t, 108)}}
		height, tips, err := selectTrustedHeight(t.Context(), statusNode(t, 110).Client(t), check)
		if err != nil || height != 108 || len(tips) != 2 || tips[0].err == nil || tips[1].latest != 108 {
			t.Fatalf("height=%d tips=%v err=%v; want 108, the silent witness's failure recorded", height, tips, err)
		}
	})
}

func TestCheckTrustRootAgreement_NamesEveryProblem(t *testing.T) {
	primaryHash := bytes.Repeat([]byte{0xaa}, 32)
	check := TrustRootCheck{Hash: bytes.Repeat([]byte{0xbb}, 32)}
	primary := trustRootObservation{source: "primary", blockHash: primaryHash, unbonding: 100}
	witnesses := []trustRootObservation{
		{source: "witness agrees", blockHash: primaryHash, unbonding: 100},
		{source: "witness down", err: fmt.Errorf("%w: connection refused", errWitnessUnavailable)},
		{source: "witness wrong answer", err: fmt.Errorf("did not return the header at height 7")},
		{source: "witness other chain", blockHash: bytes.Repeat([]byte{0xcc}, 32), unbonding: 100},
		{source: "witness other chain then down", blockHash: bytes.Repeat([]byte{0xdd}, 32),
			err: fmt.Errorf("%w: failed to get the unbonding period", errWitnessUnavailable)},
	}

	agreement, err := checkTrustRootAgreement(7, check, primary, witnesses)

	if err == nil {
		t.Fatal("accepted; want refused")
	}
	for _, want := range []string{
		"height 7", "not the trusted hash", "witness wrong answer: did not return", "witness other chain: header hashes to",
		"witness other chain then down: header hashes to",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %v; want it to mention %q", err, want)
		}
	}
	for _, notWant := range []string{"witness agrees", "witness down"} {
		if strings.Contains(err.Error(), notWant) {
			t.Fatalf("error = %v; %q is not a reason to refuse", err, notWant)
		}
	}
	if agreement.agreed != 1 || !reflect.DeepEqual(agreement.unanswered, []string{"witness down: did not answer: connection refused"}) {
		t.Fatalf("agreement = %+v; want one agreeing witness and witness down unanswered", agreement)
	}
	if _, err := checkTrustRootAgreement(7, TrustRootCheck{}, primary, witnesses[:2]); err != nil {
		t.Fatalf("an agreeing witness and a silent one were refused: %v", err)
	}
}

func TestTrustRoot_Warnings(t *testing.T) {
	for _, tc := range []struct {
		name string
		root TrustRoot
		want []string
	}{
		{"pinned by a trusted hash and an expected unbonding period, no witness",
			TrustRoot{Pinned: true, UnbondingPinned: true}, nil},
		{"pinned by a trusted hash alone, which does not cover the unbonding period",
			TrustRoot{Pinned: true, UnbondingPeriod: 1814400}, []string{"unbonding period (1814400s) was not cross-checked"}},
		{"confirmed by a witness, no hash", TrustRoot{Witnesses: 1}, nil},
		{"neither", TrustRoot{Height: 7, BlockHash: "0xab"}, []string{"not cross-checked", "block 7 (0xab)"}},
		{"a skipped witness beside a confirming one", TrustRoot{Witnesses: 1, UnansweredWitnesses: []string{"witness w: did not answer: x"}},
			[]string{"skipped witness w: did not answer: x"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := strings.Join(tc.root.Warnings(), "\n")
			if len(tc.want) == 0 && got != "" {
				t.Fatalf("warnings = %q; want none", got)
			}
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Fatalf("warnings = %q; want them to mention %q", got, want)
				}
			}
		})
	}
}

func TestTrustRootCheck_IsZero(t *testing.T) {
	if !(TrustRootCheck{}).IsZero() {
		t.Fatalf("the zero check is not zero")
	}
	for name, check := range map[string]TrustRootCheck{
		"a trusted height":    {Height: 5},
		"a trusted hash":      {Hash: bytes.Repeat([]byte{1}, 32)},
		"an unbonding period": {UnbondingPeriod: 1814400},
		"a witness":           {Witnesses: []TrustRootWitness{{Name: "w"}}},
	} {
		if check.IsZero() {
			t.Errorf("a check with %s is zero", name)
		}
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
