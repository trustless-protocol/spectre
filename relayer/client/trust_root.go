// The block a new Cosmos light client is created from, and the checks it has to
// pass first (#599 LC-12).
//
// A SpectreClient trusts the validator set of that block for as long as it lives:
// every later update is proven against it, and misbehaviour is judged against it
// too, so a client created from a fake chain can never be frozen by the real one.
// The block used to come from one RPC, checked only against itself. The checks
// here are the ones the CometBFT light client makes before it trusts a first
// header (light/client.go, initializeWithTrustOptions, cometbft v0.38.18): the
// header must hash to a value obtained out of band, more than 2/3 of its own
// validators must have signed it, and other RPCs ("witnesses") must report the
// same block. A witness that reports another block stops the run; one that is
// down is skipped with a warning, so the run still works when the RPC in the
// config is the only one answering.
package client

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/cometbft/cometbft/crypto/tmhash"
	rpchttp "github.com/cometbft/cometbft/rpc/client/http"
	"github.com/ethereum/go-ethereum/crypto"
)

// maxWitnessLagBlocks bounds how far behind the primary a witness may be when the
// trusted height is chosen automatically. That height is the lowest latest height
// among the sources, so a witness far behind would move the trust root into the
// past. Such a witness stops the run: leaving it out would let a primary that
// reports blocks no witness has yet choose a height no witness can confirm.
const maxWitnessLagBlocks int64 = 100

// errWitnessUnavailable marks a witness that is skipped with a warning. Only a
// failure the primary cannot cause counts: the witness did not report its own
// latest block, did not serve the height the operator chose, or did not report
// the unbonding period. A witness that answers with another block, or does not
// serve a height chosen from the primary's latest block, is not unavailable; it
// stops the run.
var errWitnessUnavailable = errors.New("did not answer")

// TrustRootCheck selects the block a new Cosmos light client starts from and says
// how that block is checked. The zero value selects the primary's latest block and
// checks only that the primary's answer is consistent, which is enough for a
// devnet and not for a production deployment.
type TrustRootCheck struct {
	// Height of the trusted block. Zero selects the latest height that the primary
	// and every answering witness can serve.
	Height int64
	// Hash is the expected header hash at Height, obtained out of band: an own full
	// node, a block explorer, a validator operator. It requires Height.
	Hash []byte
	// UnbondingPeriod is the expected staking unbonding period in seconds. It is
	// not part of the header, so the hash does not cover it. Zero skips the check.
	UnbondingPeriod uint32
	// Witnesses are other RPC endpoints that must report the same header hash and
	// unbonding period as the primary. One that cannot answer is skipped and
	// listed in TrustRoot.UnansweredWitnesses.
	Witnesses []TrustRootWitness
}

// TrustRootWitness is an RPC endpoint consulted only to cross-check the trust root.
type TrustRootWitness struct {
	// Name identifies the witness in errors, normally its redacted URL.
	Name   string
	Client *rpchttp.HTTP
}

// TrustRoot records the block a client was created from. The operator keeps these
// values with the launch: ProductionVerify checks a deployed client against them
// (PRODUCTION_LIGHT_CLIENTS).
type TrustRoot struct {
	ChainID string
	// Height is the trusted block's height, the client's genesis revision height.
	Height uint64
	// BlockHash is the trusted header's hash, 0x-prefixed.
	BlockHash string
	// ConsensusStateHash is keccak256(abi.encode(consensusState)), the value
	// SpectreClient stores for Height (getConsensusStateHash).
	ConsensusStateHash string
	TrustingPeriod     uint32
	UnbondingPeriod    uint32
	// Pinned reports whether BlockHash was checked against a hash given out of band.
	Pinned bool
	// Witnesses is how many other RPCs reported the same block.
	Witnesses int
	// UnansweredWitnesses names each witness that could not answer, with the
	// reason. They were skipped, so they confirm nothing.
	UnansweredWitnesses []string
}

// Validate rejects a check that cannot be applied as written.
func (c TrustRootCheck) Validate() error {
	if c.Height < 0 {
		return fmt.Errorf("trusted height %d is negative", c.Height)
	}
	if len(c.Hash) != 0 {
		if c.Height == 0 {
			return fmt.Errorf("a trusted hash needs the height it belongs to")
		}
		if len(c.Hash) != tmhash.Size {
			return fmt.Errorf("trusted hash is %d bytes, want %d", len(c.Hash), tmhash.Size)
		}
	}
	for i, w := range c.Witnesses {
		if w.Client == nil {
			return fmt.Errorf("witness %d (%s) has no client", i, w.Name)
		}
	}
	return nil
}

// ParseTrustedHash reads a header hash given as hex, with or without 0x.
func ParseTrustedHash(text string) ([]byte, error) {
	hash, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(text), "0x"))
	if err != nil {
		return nil, fmt.Errorf("trusted hash %q is not hex: %w", text, err)
	}
	if len(hash) != tmhash.Size {
		return nil, fmt.Errorf("trusted hash %q is %d bytes, want %d", text, len(hash), tmhash.Size)
	}
	return hash, nil
}

// witnessTip is what a witness reported about its own chain before the trusted
// height was chosen from the primary's.
type witnessTip struct {
	latest int64
	err    error
}

// selectTrustedHeight returns the height to trust and, when that height comes
// from the primary, what each witness reported as its latest block (tips[i] for
// check.Witnesses[i]; nil for an explicit height, which is the operator's and is
// used as given). The height is then the lowest latest height among the primary
// and the witnesses that answer, so that each of them can serve it. A witness
// that answers is never left out of the choice: one more than
// maxWitnessLagBlocks behind the primary stops the run, since it cannot be told
// apart from a primary that reports blocks the witnesses do not have.
func selectTrustedHeight(ctx context.Context, primary *rpchttp.HTTP, check TrustRootCheck) (int64, []witnessTip, error) {
	if check.Height > 0 {
		return check.Height, nil, nil
	}
	status, err := primary.Status(ctx)
	if err != nil {
		return 0, nil, fmt.Errorf("failed to get status: %w", err)
	}
	latest := status.SyncInfo.LatestBlockHeight
	height := latest
	tips := make([]witnessTip, len(check.Witnesses))
	var behind []string
	for i, w := range check.Witnesses {
		witnessStatus, err := w.Client.Status(ctx)
		if err != nil {
			tips[i].err = err
			continue
		}
		tips[i].latest = witnessStatus.SyncInfo.LatestBlockHeight
		if lag := latest - tips[i].latest; lag > maxWitnessLagBlocks {
			behind = append(behind, fmt.Sprintf("witness %s: latest block %d, %d behind the primary's %d",
				w.Name, tips[i].latest, lag, latest))
		}
		height = min(height, tips[i].latest)
	}
	if len(behind) != 0 {
		return 0, nil, fmt.Errorf("refusing to choose the trusted height: %s. A witness that far behind lags, or the "+
			"primary reports blocks the witnesses do not have; nothing here tells the two apart. Drop the witness, or "+
			"pass --trusted-block with a height it holds", strings.Join(behind, "; "))
	}
	if height <= 0 {
		return 0, nil, fmt.Errorf("no block to trust: the latest height reported is %d", height)
	}
	return height, tips, nil
}

// verifyTrustedHeader checks that the trusted header is the one asked for, that
// its commit is for it, and that more than 2/3 of its own validator set signed
// it. These catch a broken or inconsistent answer. They do not catch a fake
// chain, whose own validators sign it just as well: the out-of-band hash and the
// witnesses are for that.
func verifyTrustedHeader(lightBlock *LightBlock) error {
	signedHeader := lightBlock.SignedHeader
	// Header and Commit both carry a Height, so each is named.
	if signedHeader.Header.Height != lightBlock.BlockHeight {
		return fmt.Errorf("asked for the header at height %d, got height %d", lightBlock.BlockHeight, signedHeader.Header.Height)
	}
	if err := signedHeader.ValidateBasic(signedHeader.Header.ChainID); err != nil {
		return fmt.Errorf("trusted header at height %d is malformed: %w", lightBlock.BlockHeight, err)
	}
	if err := lightBlock.ValSet.VerifyCommitLight(
		signedHeader.Header.ChainID, signedHeader.Commit.BlockID, signedHeader.Header.Height, signedHeader.Commit,
	); err != nil {
		return fmt.Errorf("trusted header at height %d is not signed by its validator set: %w", lightBlock.BlockHeight, err)
	}
	return nil
}

// trustRootObservation is what one source reports about the trusted height.
type trustRootObservation struct {
	source    string
	blockHash []byte
	unbonding uint32
	err       error
}

// observeWitness asks one witness for the header hash at height and for the
// unbonding period. tip is what the witness reported before the height was chosen
// from the primary's, nil for an explicit height. A failure is recorded, not
// returned, and judged together with every other source's answer: one the primary
// cannot cause wraps errWitnessUnavailable, any other is a wrong answer. A height
// chosen from the primary's that the witness does not serve is a wrong answer,
// or a primary could pick a height no witness holds and be trusted alone.
func observeWitness(ctx context.Context, witness TrustRootWitness, height int64, tip *witnessTip) trustRootObservation {
	observation := trustRootObservation{source: "witness " + witness.Name}
	if tip != nil && tip.err != nil {
		observation.err = fmt.Errorf("%w: failed to report its latest block: %w", errWitnessUnavailable, tip.err)
		return observation
	}
	commit, err := witness.Client.Commit(ctx, &height)
	if err != nil {
		if tip == nil {
			observation.err = fmt.Errorf("%w: failed to fetch the header at height %d: %w", errWitnessUnavailable, height, err)
		} else {
			observation.err = fmt.Errorf("did not serve the header at height %d, chosen from the primary's latest block, "+
				"although its own latest block is %d: %w", height, tip.latest, err)
		}
		return observation
	}
	if commit.Header == nil || commit.Header.Height != height {
		observation.err = fmt.Errorf("did not return the header at height %d", height)
		return observation
	}
	observation.blockHash = commit.Header.Hash()
	unbonding, err := GetUnbondingTime(witness.Client)
	if err != nil {
		observation.err = fmt.Errorf("%w: failed to get the unbonding period: %w", errWitnessUnavailable, err)
		return observation
	}
	observation.unbonding = uint32(unbonding)
	return observation
}

// trustRootAgreement is what the witnesses said about the trust root.
type trustRootAgreement struct {
	// agreed counts the witnesses that reported exactly what the primary reports.
	agreed int
	// unanswered names each witness that could not answer, with the reason.
	unanswered []string
}

// checkTrustRootAgreement refuses the trust root unless the primary matches the
// out-of-band hash and unbonding period, when given, and every witness that
// answers reports exactly what the primary reports. There is no majority vote:
// agreement means something only when the sources are independent, which nothing
// here can check, so one dissenting witness is enough to stop. A witness that
// cannot answer is skipped and listed, not counted as agreeing.
func checkTrustRootAgreement(height int64, check TrustRootCheck, primary trustRootObservation, witnesses []trustRootObservation) (trustRootAgreement, error) {
	var agreement trustRootAgreement
	var problems []string
	if len(check.Hash) != 0 && !bytes.Equal(primary.blockHash, check.Hash) {
		problems = append(problems, fmt.Sprintf(
			"the primary's header hashes to %X, not the trusted hash %X", primary.blockHash, check.Hash))
	}
	if check.UnbondingPeriod != 0 && primary.unbonding != check.UnbondingPeriod {
		problems = append(problems, fmt.Sprintf(
			"the primary reports an unbonding period of %ds, not the expected %ds", primary.unbonding, check.UnbondingPeriod))
	}
	for _, witness := range witnesses {
		switch {
		case errors.Is(witness.err, errWitnessUnavailable):
			agreement.unanswered = append(agreement.unanswered, fmt.Sprintf("%s: %v", witness.source, witness.err))
		case witness.err != nil:
			problems = append(problems, fmt.Sprintf("%s: %v", witness.source, witness.err))
		case !bytes.Equal(witness.blockHash, primary.blockHash):
			problems = append(problems, fmt.Sprintf(
				"%s: header hashes to %X, the primary's to %X", witness.source, witness.blockHash, primary.blockHash))
		case witness.unbonding != primary.unbonding:
			problems = append(problems, fmt.Sprintf(
				"%s: unbonding period %ds, the primary's %ds", witness.source, witness.unbonding, primary.unbonding))
		default:
			agreement.agreed++
		}
	}
	if len(problems) == 0 {
		return agreement, nil
	}
	return agreement, fmt.Errorf("refusing to trust the block at height %d: %s", height, strings.Join(problems, "; "))
}

// Warnings says what the trust root was not checked against: each witness that
// could not answer, and, when neither a trusted hash nor a witness confirmed the
// block, that it rests on the RPC in the config alone. A run with that one RPC
// still builds; these say so.
func (r TrustRoot) Warnings() []string {
	warnings := make([]string, 0, len(r.UnansweredWitnesses)+1)
	for _, unanswered := range r.UnansweredWitnesses {
		warnings = append(warnings, "skipped "+unanswered)
	}
	if !r.Pinned && r.Witnesses == 0 {
		warnings = append(warnings, fmt.Sprintf(
			"the trust root was not cross-checked: no --trusted-hash, and no witness RPC confirmed block %d (%s), "+
				"so the client trusts it on the word of the RPC in the config alone. Cross-check it on a production "+
				"deployment (docs/runbooks/PRODUCTION_DEPLOYMENT.md, \"Pinning the trust root\")", r.Height, r.BlockHash))
	}
	return warnings
}

// trustRootOf summarises what genesis was built from.
func trustRootOf(genesis *SpectreClientGenesis, blockHash []byte, pinned bool, agreement trustRootAgreement) (TrustRoot, error) {
	encoded, err := EncodeConsensusState(genesis.TrustedConsensusState)
	if err != nil {
		return TrustRoot{}, fmt.Errorf("encode consensus state: %w", err)
	}
	clientState := genesis.TrustedClientState
	return TrustRoot{
		ChainID:             clientState.ChainId,
		Height:              clientState.LatestHeight.RevisionHeight,
		BlockHash:           "0x" + hex.EncodeToString(blockHash),
		ConsensusStateHash:  crypto.Keccak256Hash(encoded).Hex(),
		TrustingPeriod:      clientState.TrustingPeriod,
		UnbondingPeriod:     clientState.UnbondingPeriod,
		Pinned:              pinned,
		Witnesses:           agreement.agreed,
		UnansweredWitnesses: agreement.unanswered,
	}, nil
}
