// Cross-checking what a new Ethereum light client on Cosmos trusts (#599 LC-12,
// the mirror of the Cosmos client's trust root in relayer/client/trust_root.go).
//
// create-clients-cosmos builds the client from one beacon API: the genesis, the
// fork schedule, a finalized checkpoint, its bootstrap with the current sync
// committee, and the next sync committee from a light client update. The 08-wasm
// client stores both committees as given and from then on accepts what they sign,
// so a wrong or compromised beacon node could install committees of its own.
// Witness beacon nodes must report exactly the same values.
//
// There is no out-of-band anchor here. Pinning the checkpoint root alone would not
// bind the next sync committee, which comes from a light client update: binding it
// needs that update's sync aggregate verified (BLS), and the relayer does not do
// that. With at least one honest witness, the comparison below covers it.
package services

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	relayerclient "relayer/client"
)

// ethTrustRootWitnessTimeout bounds everything asked of one witness.
const ethTrustRootWitnessTimeout = 90 * time.Second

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

// fields lists the compared values. Hex is lower-cased: beacon clients do not agree
// on its case, and nothing else about these values may differ.
func (r ethTrustRoot) fields() []ethTrustRootField {
	forks, err := json.Marshal(r.forkParameters)
	if err != nil {
		forks = []byte("unencodable: " + err.Error())
	}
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
	fields := []ethTrustRootField{
		{"genesis time", r.genesisTime},
		{"genesis validators root", r.genesisValidatorsRoot},
		{"fork schedule", string(forks)},
		{"seconds per slot", r.secondsPerSlot},
		{"slots per epoch", r.slotsPerEpoch},
		{"epochs per sync committee period", r.epochsPerSyncCommitteePeriod},
		{"sync committee size", r.syncCommitteeSize},
		{"block root at slot " + r.checkpointSlot, r.checkpointRoot},
		{"checkpoint header", fmt.Sprintf("%+v", r.checkpointHeader.Beacon)},
		{"checkpoint execution block hash", executionBlockHash},
		{"checkpoint execution state root", execution.StateRoot},
		{"checkpoint execution timestamp", execution.Timestamp},
		{"checkpoint execution block number", execution.BlockNumber},
		{"current sync committee", committee(r.currentSyncCommittee)},
		{"next sync committee", committee(r.nextSyncCommittee)},
	}
	for i := range fields {
		fields[i].value = strings.ToLower(fields[i].value)
	}
	return fields
}

// observeEthTrustRoot asks one beacon node for everything a client created from
// the given checkpoint would trust: the checkpoint itself is the primary's, so a
// node on another chain, or one that does not know that checkpoint, disagrees.
func observeEthTrustRoot(stdCtx context.Context, beaconURL, checkpointSlot, checkpointRoot string, period uint64) (ethTrustRoot, error) {
	ctx, cancel := context.WithTimeout(stdCtx, ethTrustRootWitnessTimeout)
	defer cancel()

	root := ethTrustRoot{checkpointSlot: checkpointSlot}
	genesis, err := relayerclient.GetBeaconGenesis(ctx, beaconURL)
	if err != nil {
		return root, fmt.Errorf("genesis: %w", err)
	}
	spec, err := relayerclient.GetBeaconSpec(ctx, beaconURL)
	if err != nil {
		return root, fmt.Errorf("spec: %w", err)
	}
	forkParameters, err := spec.ToForkParameters()
	if err != nil {
		return root, fmt.Errorf("fork schedule: %w", err)
	}
	blockRoot, err := relayerclient.GetBeaconBlockRoot(ctx, beaconURL, checkpointSlot)
	if err != nil {
		return root, fmt.Errorf("block root at slot %s: %w", checkpointSlot, err)
	}
	bootstrap, err := relayerclient.GetLightClientBootstrap(ctx, beaconURL, checkpointRoot)
	if err != nil {
		return root, fmt.Errorf("bootstrap for %s: %w", checkpointRoot, err)
	}
	current, err := bootstrap.Data.CurrentSyncCommittee.ToSummarizedSyncCommittee()
	if err != nil {
		return root, fmt.Errorf("current sync committee: %w", err)
	}
	updates, err := relayerclient.GetLightClientUpdates(ctx, beaconURL, period, 1)
	if err != nil {
		return root, fmt.Errorf("light client update for period %d: %w", period, err)
	}
	if len(updates) == 0 || updates[0].NextSyncCommittee == nil {
		return root, fmt.Errorf("no next sync committee for period %d", period)
	}
	next, err := updates[0].NextSyncCommittee.ToSummarizedSyncCommittee()
	if err != nil {
		return root, fmt.Errorf("next sync committee: %w", err)
	}

	root.genesisTime = genesis.GenesisTime
	root.genesisValidatorsRoot = genesis.GenesisValidatorsRoot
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

// checkEthTrustRootAgreement refuses unless every witness reports exactly what the
// primary reports. As for the Cosmos client, there is no majority vote: agreement
// means something only when the sources are independent, which nothing here can
// check, so one dissenting or silent witness is enough to stop.
func checkEthTrustRootAgreement(primary ethTrustRoot, witnesses []ethTrustRootObservation) error {
	want := primary.fields()
	var problems []string
	for _, witness := range witnesses {
		if witness.err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", witness.source, witness.err))
			continue
		}
		for i, got := range witness.root.fields() {
			if got.value != want[i].value {
				problems = append(problems, fmt.Sprintf("%s: %s is %s, the primary's %s",
					witness.source, want[i].name, shortValue(got.value), shortValue(want[i].value)))
			}
		}
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("refusing the Ethereum client's trust root at slot %s: %s",
		primary.checkpointSlot, strings.Join(problems, "; "))
}

// shortValue keeps a long value, such as the fork schedule, from swamping the error.
func shortValue(value string) string {
	const limit = 80
	if len(value) <= limit {
		return value
	}
	return value[:limit] + "…"
}

// checkEthTrustRootWitnesses asks every witness and refuses the trust root unless
// all of them agree with the primary.
func checkEthTrustRootWitnesses(stdCtx context.Context, witnesses []BeaconWitness, primary ethTrustRoot, period uint64) error {
	observations := make([]ethTrustRootObservation, 0, len(witnesses))
	for _, witness := range witnesses {
		root, err := observeEthTrustRoot(stdCtx, witness.URL, primary.checkpointSlot, primary.checkpointRoot, period)
		observations = append(observations, ethTrustRootObservation{source: "witness " + witness.Name, root: root, err: err})
	}
	if err := checkEthTrustRootAgreement(primary, observations); err != nil {
		return err
	}
	log.Printf("[CreateEthClient] trust root: checkpoint slot=%s root=%s currentSyncCommittee=%s nextSyncCommittee=%s witnesses=%d",
		primary.checkpointSlot, primary.checkpointRoot, primary.currentSyncCommittee.PubkeysHash,
		primary.nextSyncCommittee.PubkeysHash, len(witnesses))
	if len(witnesses) == 0 {
		log.Printf("WARN [CreateEthClient] the trust root was not cross-checked (no --witness-beacon): this client " +
			"will trust the checkpoint and sync committees of one beacon node. Cross-check it on a production " +
			"deployment (docs/runbooks/PRODUCTION_DEPLOYMENT.md, \"Pinning the trust root\")")
	}
	return nil
}
