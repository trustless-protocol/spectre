// Cross-checking what a new Ethereum light client on Cosmos trusts (#599 LC-12,
// the mirror of the Cosmos client's trust root in relayer/client/trust_root.go).
//
// create-clients-cosmos builds the client from one beacon API: the genesis, the
// fork schedule, a finalized checkpoint, its bootstrap with the current sync
// committee, and the next sync committee from a light client update. The 08-wasm
// client stores both committees as given and from then on accepts what they sign,
// so a wrong or compromised beacon node could install committees of its own.
// Witness beacon nodes must report the same values (a fork that is not scheduled is
// compared by its epoch alone, see forkFields). One that reports other values, or
// cannot confirm the checkpoint the primary chose, stops the run; one that is down
// is skipped with a warning, so the run still works when the beacon node in the
// config is the only one answering.
//
// CreateEthClient checks the bootstrap and the next sync committee against the
// checkpoint's block root (relayerclient.VerifyBootstrap and
// VerifyNextSyncCommittee). The beacon node in the config chooses that checkpoint
// unless --trusted-block-root pins it (pinnedCheckpoint): without a pin, a node
// serving a chain of its own passes those checks, and it takes an honest witness
// to catch it. The pin does not cover the spec values the client also stores,
// such as the fork schedule and the slot timing; the witnesses compare those.
package services

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	relayerclient "relayer/client"
)

// ethTrustRootWitnessTimeout bounds everything asked of one witness.
const ethTrustRootWitnessTimeout = 90 * time.Second

// errBeaconWitnessUnavailable marks a witness beacon node that is skipped with a
// warning: it did not serve its genesis or spec, which do not depend on anything
// the primary chose. A witness that answers with other values, or does not serve
// the block root, bootstrap or light client update of the primary's checkpoint,
// is not unavailable; it stops the run. So does one whose spec request fails
// after it served another genesis: that failure does not hide the dissent.
var errBeaconWitnessUnavailable = errors.New("did not answer")

// EthTrustRootCheck is what create-clients-cosmos checks the trust root of a new
// Ethereum light client against.
type EthTrustRootCheck struct {
	// TrustedBlockRoot, when set, pins the checkpoint: the root of a finalized
	// epoch-boundary block, obtained from a source other than the beacon node in
	// the config. The client is created from that block or not at all.
	TrustedBlockRoot string
	// Witnesses must report the same trust root as the beacon node in the config.
	Witnesses []BeaconWitness
}

// BeaconWitness is a beacon API consulted only to cross-check the trust root of a
// new Ethereum light client.
type BeaconWitness struct {
	// Name identifies the witness in errors, normally its redacted URL.
	Name string
	URL  string
}

// ethTrustRoot is what a new Ethereum light client trusts, as one beacon node
// reports it.
type ethTrustRoot struct {
	genesisTime                  string
	genesisValidatorsRoot        string
	forkParameters               *relayerclient.ForkParameters
	secondsPerSlot               string
	slotsPerEpoch                string
	epochsPerSyncCommitteePeriod string
	syncCommitteeSize            string
	checkpointSlot               string
	checkpointRoot               string
	checkpointHeader             relayerclient.LightClientHeader
	currentSyncCommittee         relayerclient.SummarizedSyncCommittee
	nextSyncCommittee            relayerclient.SummarizedSyncCommittee
}

type ethTrustRootField struct{ name, value string }

// lowerCased lower-cases each value: beacon clients do not agree on the case of
// hex, and nothing else about these values may differ.
func lowerCased(fields []ethTrustRootField) []ethTrustRootField {
	for i := range fields {
		fields[i].value = strings.ToLower(fields[i].value)
	}
	return fields
}

// reportedGenesis reports whether the node served its genesis, the first thing
// it is asked for.
func (r ethTrustRoot) reportedGenesis() bool {
	return r.genesisTime != "" || r.genesisValidatorsRoot != ""
}

// genesisFields lists the compared values of the node's genesis. They are
// compared even when a later request to the node failed.
func (r ethTrustRoot) genesisFields() []ethTrustRootField {
	return lowerCased([]ethTrustRootField{
		{"genesis time", r.genesisTime},
		{"genesis validators root", r.genesisValidatorsRoot},
	})
}

// farFutureEpoch is the epoch of a fork that is not scheduled: beacon nodes report
// FAR_FUTURE_EPOCH for a fork they know of, and ToForkParameters maps one they do
// not list to the same value.
const farFutureEpoch = ^uint64(0)

// forkNotScheduled stands in for the version of a fork that is not scheduled.
const forkNotScheduled = "not scheduled"

// forkFields lists the fork schedule one value per field, so a disagreement names
// the fork. A fork that is not scheduled is compared by its epoch alone: the
// client never selects it, and two honest nodes of one chain can differ on its
// version, since a release that knows the fork lists it while an older one omits
// it, which ToForkParameters reads as the zero version. A fork scheduled on one
// node only still differs on its epoch. A missing schedule compares as all zero.
func forkFields(schedule *relayerclient.ForkParameters) []ethTrustRootField {
	var p relayerclient.ForkParameters
	if schedule != nil {
		p = *schedule
	}
	fields := []ethTrustRootField{
		{"genesis fork version", p.GenesisForkVersion},
		{"genesis slot", strconv.FormatUint(p.GenesisSlot, 10)},
	}
	for _, fork := range []struct {
		name string
		fork relayerclient.Fork
	}{
		{"altair", p.Altair},
		{"bellatrix", p.Bellatrix},
		{"capella", p.Capella},
		{"deneb", p.Deneb},
		{"electra", p.Electra},
		{"fulu", p.Fulu},
		{"gloas", p.Gloas},
	} {
		version := fork.fork.Version
		if fork.fork.Epoch == farFutureEpoch {
			version = forkNotScheduled
		}
		fields = append(fields,
			ethTrustRootField{fork.name + " fork epoch", strconv.FormatUint(fork.fork.Epoch, 10)},
			ethTrustRootField{fork.name + " fork version", version},
		)
	}
	return fields
}

// fields lists every compared value, starting with genesisFields. Each is short
// enough to be printed in full, so a disagreement shows what differs.
func (r ethTrustRoot) fields() []ethTrustRootField {
	// The client takes its first consensus state's state root and timestamp, and its
	// latest execution block number, from the checkpoint's execution header. Before
	// Gloas the bootstrap carries that header as given: nothing the relayer checks
	// binds those fields to the block hash or to the beacon header, so each one is
	// compared. A Gloas bootstrap names the block by hash only, and the header
	// fetched for it must hash to that value (ResolveExecution); its fields stay
	// empty here.
	var execution relayerclient.ExecutionPayloadHeader
	executionBlockHash := r.checkpointHeader.ExecutionBlockHash
	if r.checkpointHeader.Execution != nil {
		execution = *r.checkpointHeader.Execution
		executionBlockHash = execution.BlockHash
	}
	committee := func(c relayerclient.SummarizedSyncCommittee) string {
		return c.PubkeysHash + "/" + c.AggregatePubkey
	}
	beacon := r.checkpointHeader.Beacon
	fields := append(r.genesisFields(), lowerCased(forkFields(r.forkParameters))...)
	return append(fields, lowerCased([]ethTrustRootField{
		{"seconds per slot", r.secondsPerSlot},
		{"slots per epoch", r.slotsPerEpoch},
		{"epochs per sync committee period", r.epochsPerSyncCommitteePeriod},
		{"sync committee size", r.syncCommitteeSize},
		{"block root at slot " + r.checkpointSlot, r.checkpointRoot},
		{"checkpoint header slot", beacon.Slot},
		{"checkpoint header proposer index", beacon.ProposerIndex},
		{"checkpoint header parent root", beacon.ParentRoot},
		{"checkpoint header state root", beacon.StateRoot},
		{"checkpoint header body root", beacon.BodyRoot},
		{"checkpoint execution block hash", executionBlockHash},
		{"checkpoint execution state root", execution.StateRoot},
		{"checkpoint execution timestamp", execution.Timestamp},
		{"checkpoint execution block number", execution.BlockNumber},
		{"current sync committee", committee(r.currentSyncCommittee)},
		{"next sync committee", committee(r.nextSyncCommittee)},
	})...)
}

// disagreements names each value in which got differs from want, the primary's.
func disagreements(source string, want, got []ethTrustRootField) []string {
	var problems []string
	for i := range got {
		if got[i].value != want[i].value {
			problems = append(problems, fmt.Sprintf("%s: %s is %s, the primary's %s",
				source, want[i].name, shortValue(got[i].value), shortValue(want[i].value)))
		}
	}
	return problems
}

// observeEthTrustRoot asks one beacon node for everything a client created from
// the given checkpoint would trust: the checkpoint itself is the primary's, so a
// node on another chain disagrees. Only a failed genesis or spec request wraps
// errBeaconWitnessUnavailable; a genesis served before a failed spec request is
// returned with the error, to be compared. The checkpoint, and the sync committee
// period that follows from it, are the primary's choice, so a node that does not
// serve them has not confirmed them: otherwise a primary could choose a
// checkpoint off the witnesses' chain, which none of them holds a bootstrap for,
// and be trusted alone. The block root is compared first, so such a checkpoint is
// named as one.
func observeEthTrustRoot(stdCtx context.Context, beaconURL, checkpointSlot, checkpointRoot string, period uint64) (ethTrustRoot, error) {
	ctx, cancel := context.WithTimeout(stdCtx, ethTrustRootWitnessTimeout)
	defer cancel()

	unavailable := func(what string, err error) error {
		return fmt.Errorf("%w: %s: %w", errBeaconWitnessUnavailable, what, err)
	}
	root := ethTrustRoot{checkpointSlot: checkpointSlot}
	genesis, err := relayerclient.GetBeaconGenesis(ctx, beaconURL)
	if err != nil {
		return root, unavailable("genesis", err)
	}
	root.genesisTime = genesis.GenesisTime
	root.genesisValidatorsRoot = genesis.GenesisValidatorsRoot
	spec, err := relayerclient.GetBeaconSpec(ctx, beaconURL)
	if err != nil {
		return root, unavailable("spec", err)
	}
	forkParameters, err := spec.ToForkParameters()
	if err != nil {
		return root, fmt.Errorf("fork schedule: %w", err)
	}
	blockRoot, err := relayerclient.GetBeaconBlockRoot(ctx, beaconURL, checkpointSlot)
	if err != nil {
		return root, fmt.Errorf("no block root at slot %s, the primary's checkpoint: %w", checkpointSlot, err)
	}
	if !strings.EqualFold(blockRoot, checkpointRoot) {
		return root, fmt.Errorf("block root at slot %s is %s, the primary's %s", checkpointSlot, blockRoot, checkpointRoot)
	}
	bootstrap, err := relayerclient.GetLightClientBootstrap(ctx, beaconURL, checkpointRoot)
	if err != nil {
		return root, fmt.Errorf("no light client bootstrap for the primary's checkpoint %s: %w", checkpointRoot, err)
	}
	current, err := bootstrap.Data.CurrentSyncCommittee.ToSummarizedSyncCommittee()
	if err != nil {
		return root, fmt.Errorf("current sync committee: %w", err)
	}
	updates, err := relayerclient.GetLightClientUpdates(ctx, beaconURL, period, 1)
	if err != nil {
		return root, fmt.Errorf("no light client update for period %d, the primary's checkpoint's: %w", period, err)
	}
	if len(updates) == 0 || updates[0].NextSyncCommittee == nil {
		return root, fmt.Errorf("no next sync committee for period %d, the primary's checkpoint's", period)
	}
	next, err := updates[0].NextSyncCommittee.ToSummarizedSyncCommittee()
	if err != nil {
		return root, fmt.Errorf("next sync committee: %w", err)
	}

	root.forkParameters = forkParameters
	root.secondsPerSlot = spec.SecondsPerSlot
	root.slotsPerEpoch = spec.SlotsPerEpoch
	root.epochsPerSyncCommitteePeriod = spec.EpochsPerSyncCommitteePeriod
	root.syncCommitteeSize = spec.SyncCommitteeSize
	root.checkpointRoot = blockRoot
	root.checkpointHeader = bootstrap.Data.Header
	root.currentSyncCommittee = *current
	root.nextSyncCommittee = *next
	return root, nil
}

type ethTrustRootObservation struct {
	source string
	root   ethTrustRoot
	err    error
}

// ethTrustRootAgreement is what the witness beacon nodes said about the trust root.
type ethTrustRootAgreement struct {
	// agreed counts the witnesses that reported exactly what the primary reports.
	agreed int
	// unanswered names each witness that could not answer, with the reason.
	unanswered []string
}

// checkEthTrustRootAgreement refuses unless every witness that answers reports
// exactly what the primary reports. As for the Cosmos client, there is no majority
// vote: agreement means something only when the sources are independent, which
// nothing here can check, so one dissenting witness is enough to stop. A witness
// that cannot answer is skipped and listed, not counted as agreeing, unless the
// genesis it served before a later request failed differs from the primary's.
func checkEthTrustRootAgreement(primary ethTrustRoot, witnesses []ethTrustRootObservation) (ethTrustRootAgreement, error) {
	want := primary.fields()
	var agreement ethTrustRootAgreement
	var problems []string
	for _, witness := range witnesses {
		if errors.Is(witness.err, errBeaconWitnessUnavailable) {
			// A genesis the witness served counts even when its spec request then
			// failed: one that differs is a dissent, which that failure does not hide.
			if witness.root.reportedGenesis() {
				if dissent := disagreements(witness.source, primary.genesisFields(), witness.root.genesisFields()); len(dissent) != 0 {
					problems = append(problems, dissent...)
					continue
				}
			}
			agreement.unanswered = append(agreement.unanswered, fmt.Sprintf("%s: %v", witness.source, witness.err))
			continue
		}
		if witness.err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", witness.source, witness.err))
			continue
		}
		if dissent := disagreements(witness.source, want, witness.root.fields()); len(dissent) != 0 {
			problems = append(problems, dissent...)
			continue
		}
		agreement.agreed++
	}
	if len(problems) == 0 {
		return agreement, nil
	}
	return agreement, fmt.Errorf("refusing the Ethereum client's trust root at slot %s: %s",
		primary.checkpointSlot, strings.Join(problems, "; "))
}

// shortValue keeps an overlong value, which only a broken or hostile node sends,
// from swamping the error. The limit is above every well-formed value, the longest
// being a sync committee (a 66-character pubkeys hash, "/" and a 98-character
// aggregate key), so a disagreement between well-formed answers is shown in full.
func shortValue(value string) string {
	const limit = 200
	if len(value) <= limit {
		return value
	}
	return value[:limit] + "…"
}

// warnings says what only the beacon node in the config vouches for: each witness
// that could not answer and, when no witness confirmed the trust root, either all
// of it or, with the checkpoint pinned, the spec values the pin does not cover.
func (a ethTrustRootAgreement) warnings(pinned bool) []string {
	warnings := make([]string, 0, len(a.unanswered)+1)
	for _, unanswered := range a.unanswered {
		warnings = append(warnings, "skipped "+unanswered)
	}
	switch {
	case a.agreed > 0:
	case pinned:
		warnings = append(warnings, "the fork schedule and the slot timing were not cross-checked: the trusted block "+
			"root binds the checkpoint and both sync committees, but no witness beacon confirmed the spec of the beacon "+
			"node in the config")
	default:
		warnings = append(warnings, "the trust root was not cross-checked: no witness beacon confirmed it, so "+
			"this client trusts the checkpoint and sync committees of the beacon node in the config alone. Pin it "+
			"with --trusted-block-root and cross-check it on a production deployment "+
			"(docs/runbooks/PRODUCTION_DEPLOYMENT.md, \"Pinning the trust root\")")
	}
	return warnings
}

// checkEthTrustRootWitnesses asks every witness and refuses the trust root if one
// that answers disagrees with the primary. It logs the warnings of the agreement;
// pinned says whether --trusted-block-root chose the checkpoint.
func checkEthTrustRootWitnesses(stdCtx context.Context, witnesses []BeaconWitness, primary ethTrustRoot, period uint64, pinned bool) (ethTrustRootAgreement, error) {
	observations := make([]ethTrustRootObservation, 0, len(witnesses))
	for _, witness := range witnesses {
		root, err := observeEthTrustRoot(stdCtx, witness.URL, primary.checkpointSlot, primary.checkpointRoot, period)
		observations = append(observations, ethTrustRootObservation{source: "witness " + witness.Name, root: root, err: err})
	}
	agreement, err := checkEthTrustRootAgreement(primary, observations)
	if err != nil {
		return agreement, err
	}
	log.Printf("[CreateEthClient] trust root: checkpoint slot=%s root=%s pinned=%t currentSyncCommittee=%s nextSyncCommittee=%s witnesses=%d",
		primary.checkpointSlot, primary.checkpointRoot, pinned, primary.currentSyncCommittee.PubkeysHash,
		primary.nextSyncCommittee.PubkeysHash, agreement.agreed)
	for _, warning := range agreement.warnings(pinned) {
		log.Printf("WARN [CreateEthClient] %s", warning)
	}
	return agreement, nil
}

// pinnedCheckpoint fetches the bootstrap of the checkpoint pinned with
// --trusted-block-root from the beacon node in the config, which must hold that
// block as finalized: the bootstrap header hashes to the pinned root, its slot is
// at or below finalizedSlot, the node's finalized slot, and the node's block at
// that slot is the pinned one. It returns the checkpoint's slot and bootstrap.
// What the bootstrap and the next sync committee must prove against the root is
// checked afterwards, as for a checkpoint the node chose.
func pinnedCheckpoint(stdCtx context.Context, beaconURL, trustedRoot string, finalizedSlot uint64) (string, *relayerclient.BootstrapResponse, error) {
	ctx, cancel := context.WithTimeout(stdCtx, 30*time.Second)
	defer cancel()
	bootstrap, err := relayerclient.GetLightClientBootstrap(ctx, beaconURL, trustedRoot)
	if err != nil {
		return "", nil, fmt.Errorf("no light client bootstrap for the trusted block root %s (a beacon node serves one "+
			"for a finalized epoch-boundary block only): %w", trustedRoot, err)
	}
	headerRoot, err := bootstrap.Data.Header.Beacon.HashTreeRoot()
	if err != nil {
		return "", nil, fmt.Errorf("bootstrap header for the trusted block root: %w", err)
	}
	if !strings.EqualFold(fmt.Sprintf("0x%x", headerRoot), trustedRoot) {
		return "", nil, fmt.Errorf("the bootstrap served for the trusted block root %s has a header that hashes to 0x%x",
			trustedRoot, headerRoot)
	}
	slot, err := strconv.ParseUint(bootstrap.Data.Header.Beacon.Slot, 10, 64)
	if err != nil {
		return "", nil, fmt.Errorf("bootstrap header slot: %w", err)
	}
	if slot > finalizedSlot {
		return "", nil, fmt.Errorf("the trusted block, at slot %d, is not finalized on the beacon node, whose finalized "+
			"slot is %d", slot, finalizedSlot)
	}
	checkpointSlot := strconv.FormatUint(slot, 10)
	root, err := relayerclient.GetBeaconBlockRoot(ctx, beaconURL, checkpointSlot)
	if err != nil {
		return "", nil, fmt.Errorf("block root at slot %s, the trusted block's: %w", checkpointSlot, err)
	}
	if !strings.EqualFold(root, trustedRoot) {
		return "", nil, fmt.Errorf("the beacon node's block at slot %s is %s, not the trusted block root %s",
			checkpointSlot, root, trustedRoot)
	}
	return checkpointSlot, bootstrap, nil
}
