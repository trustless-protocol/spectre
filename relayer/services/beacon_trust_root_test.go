package services

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	ibcexported "github.com/cosmos/ibc-go/v10/modules/core/exported"
	"github.com/ethereum/go-ethereum/common"

	relayerclient "relayer/client"
	"relayer/client/beacontest"
	"relayer/rpcmock"
)

const (
	ethTrustRootSlot          = "64"
	ethTrustRootPeriod uint64 = 0
	// ethTrustRootSpec is beacontest.ElectraSpec as a beacon node reports it.
	ethTrustRootSpec = `{"data":{"GENESIS_FORK_VERSION":"0x00000000",` +
		`"ALTAIR_FORK_VERSION":"0x01000000","ALTAIR_FORK_EPOCH":"0",` +
		`"BELLATRIX_FORK_VERSION":"0x02000000","BELLATRIX_FORK_EPOCH":"0",` +
		`"CAPELLA_FORK_VERSION":"0x03000000","CAPELLA_FORK_EPOCH":"0",` +
		`"DENEB_FORK_VERSION":"0x04000000","DENEB_FORK_EPOCH":"0",` +
		`"ELECTRA_FORK_VERSION":"0x05000000","ELECTRA_FORK_EPOCH":"0",` +
		`"SECONDS_PER_SLOT":"12","SLOTS_PER_EPOCH":"32",` +
		`"EPOCHS_PER_SYNC_COMMITTEE_PERIOD":"256","SYNC_COMMITTEE_SIZE":"8"}}`
)

// ethTrustRootChain is the stand-in chain an honest node serves, with its
// checkpoint at ethTrustRootSlot. It is built anew on each call, always the same.
func ethTrustRootChain(t *testing.T) *beacontest.Chain {
	t.Helper()
	return beacontest.NewChain(t, beacontest.ElectraSpec(), beacontest.Options{
		Execution: beacontest.Execution{StateRoot: "0x" + strings.Repeat("5e", 32), Timestamp: 1606824791, BlockNumber: 100},
	})
}

// ethTrustRootNode is what a stand-in beacon node says about the trust root. A test
// changes one field to make it disagree with the primary. Like a real node, it
// serves a bootstrap only for its own block at the checkpoint slot.
type ethTrustRootNode struct {
	// spec replaces ethTrustRootSpec when set.
	spec                  string
	genesisValidatorsRoot string
	// blockRoot is the node's block at the checkpoint slot; empty, it has none.
	blockRoot string
	// rootAtSlot, when set, is the block the node reports at the checkpoint slot
	// instead of blockRoot, whose bootstrap it still serves.
	rootAtSlot string
	// bootstrap is what the node serves for blockRoot, and update its light client
	// update for the checkpoint's period.
	bootstrap        relayerclient.BootstrapResponse
	update           relayerclient.LightClientUpdate
	servesCheckpoint bool
	servesUpdates    bool
}

// honestEthTrustRootNode serves ethTrustRootChain.
func honestEthTrustRootNode(t *testing.T) ethTrustRootNode {
	t.Helper()
	return ethTrustRootNodeOf(ethTrustRootChain(t))
}

// ethTrustRootNodeOf serves chain.
func ethTrustRootNodeOf(chain *beacontest.Chain) ethTrustRootNode {
	return ethTrustRootNode{
		genesisValidatorsRoot: chain.Spec.GenesisValidatorsRoot,
		blockRoot:             chain.CheckpointRoot,
		bootstrap:             chain.Bootstrap,
		update:                chain.Update,
		servesCheckpoint:      true,
		servesUpdates:         true,
	}
}

// fakeSyncCommittee is a committee of eight 48-byte keys derived from seed. They
// are not BLS keys: only a witness serves one, and nothing verifies a witness's
// committee, it is compared.
func fakeSyncCommittee(seed byte) *relayerclient.SyncCommittee {
	keys := make([]string, 8)
	for i := range keys {
		keys[i] = "0x" + strings.Repeat(fmt.Sprintf("%02x", int(seed)+i), 48)
	}
	return &relayerclient.SyncCommittee{Pubkeys: keys, AggregatePubkey: "0x" + strings.Repeat(fmt.Sprintf("%02x", seed), 48)}
}

// serveEthTrustRoot serves everything CreateEthClient asks a beacon node for, with
// the checkpoint at ethTrustRootSlot finalized.
func serveEthTrustRoot(t *testing.T, n ethTrustRootNode) *rpcmock.BeaconNode {
	t.Helper()
	node := rpcmock.NewBeaconNode(t)
	node.Respond("/eth/v1/beacon/genesis", fmt.Sprintf(
		`{"data":{"genesis_time":"1606824023","genesis_validators_root":%q}}`, n.genesisValidatorsRoot))
	spec := ethTrustRootSpec
	if n.spec != "" {
		spec = n.spec
	}
	node.Respond("/eth/v1/config/spec", spec)
	node.Respond("/eth/v1/beacon/light_client/finality_update", fmt.Sprintf(
		`{"version":"electra","data":{"attested_header":{"beacon":{"slot":"96"}},`+
			`"finalized_header":{"beacon":{"slot":%q}},"signature_slot":"97"}}`, ethTrustRootSlot))
	if n.blockRoot != "" {
		rootAtSlot := n.blockRoot
		if n.rootAtSlot != "" {
			rootAtSlot = n.rootAtSlot
		}
		node.Respond("/eth/v1/beacon/blocks/"+ethTrustRootSlot+"/root", fmt.Sprintf(`{"data":{"root":%q}}`, rootAtSlot))
	}
	var blockNumber string
	if execution := n.bootstrap.Data.Header.Execution; execution != nil {
		blockNumber = execution.BlockNumber
	}
	node.Respond("/eth/v2/beacon/blocks/"+ethTrustRootSlot, fmt.Sprintf(
		`{"version":"electra","data":{"message":{"slot":%q,"body":{"execution_payload":{"block_number":%q}}}}}`,
		ethTrustRootSlot, blockNumber))
	if n.servesCheckpoint && n.blockRoot != "" {
		node.RespondJSON(t, "/eth/v1/beacon/light_client/bootstrap/"+n.blockRoot, n.bootstrap)
	}
	if n.servesUpdates {
		node.RespondJSON(t, "/eth/v1/beacon/light_client/updates",
			[]relayerclient.LightClientUpdateResponse{{Data: n.update}})
	}
	return node
}

// downBeaconWitness is a witness whose server is gone: every request to it fails.
func downBeaconWitness(t *testing.T) BeaconWitness {
	t.Helper()
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()
	return BeaconWitness{Name: "down", URL: server.URL}
}

func TestCheckEthTrustRootWitnesses(t *testing.T) {
	checkpoint := ethTrustRootChain(t).CheckpointRoot
	primary, err := observeEthTrustRoot(t.Context(), serveEthTrustRoot(t, honestEthTrustRootNode(t)).URL(),
		ethTrustRootSlot, checkpoint, ethTrustRootPeriod)
	if err != nil {
		t.Fatalf("observe the primary: %v", err)
	}
	agree := func(t *testing.T, witnesses ...BeaconWitness) (ethTrustRootAgreement, error) {
		t.Helper()
		return checkEthTrustRootWitnesses(t.Context(), witnesses, primary, ethTrustRootPeriod, false)
	}
	served := func(t *testing.T, nodes ...ethTrustRootNode) []BeaconWitness {
		t.Helper()
		witnesses := make([]BeaconWitness, len(nodes))
		for i, n := range nodes {
			witnesses[i] = BeaconWitness{Name: fmt.Sprintf("w%d", i), URL: serveEthTrustRoot(t, n).URL()}
		}
		return witnesses
	}
	check := func(t *testing.T, nodes ...ethTrustRootNode) error {
		t.Helper()
		_, err := agree(t, served(t, nodes...)...)
		return err
	}
	refused := func(t *testing.T, err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v; want a refusal mentioning %q", err, want)
		}
	}

	t.Run("witnesses that report the same, whatever the case of their hex", func(t *testing.T) {
		upper := honestEthTrustRootNode(t)
		upper.genesisValidatorsRoot = "0x" + strings.ToUpper(strings.TrimPrefix(upper.genesisValidatorsRoot, "0x"))
		agreement, err := agree(t, served(t, honestEthTrustRootNode(t), upper)...)
		if err != nil || agreement.agreed != 2 || len(agreement.unanswered) != 0 {
			t.Fatalf("agreement = %+v, err = %v; want both witnesses agreeing", agreement, err)
		}
	})

	t.Run("no witness checks nothing", func(t *testing.T) {
		if err := check(t); err != nil {
			t.Fatalf("refused without a witness: %v", err)
		}
	})

	t.Run("a witness on another chain", func(t *testing.T) {
		other := honestEthTrustRootNode(t)
		other.genesisValidatorsRoot = "0x" + strings.Repeat("99", 32)
		refused(t, check(t, honestEthTrustRootNode(t), other), "witness w1: genesis validators root is")
	})

	// The checkpoint is the primary's choice. A node holds no bootstrap for a
	// root off its chain, so a witness that cannot confirm the checkpoint is
	// refused, not skipped: a primary could otherwise choose one no witness holds
	// and be trusted alone. The block roots are compared first, so the refusal
	// names the root.
	t.Run("a witness with another block at the checkpoint slot", func(t *testing.T) {
		other := honestEthTrustRootNode(t)
		other.blockRoot = "0x" + strings.Repeat("cd", 32)
		refused(t, check(t, other), "witness w0: block root at slot 64 is 0xcdcd")
	})

	t.Run("a witness with no block at the checkpoint slot", func(t *testing.T) {
		other := honestEthTrustRootNode(t)
		other.blockRoot = ""
		refused(t, check(t, other), "witness w0: no block root at slot 64, the primary's checkpoint")
	})

	t.Run("a witness that does not serve the checkpoint's bootstrap", func(t *testing.T) {
		other := honestEthTrustRootNode(t)
		other.servesCheckpoint = false
		refused(t, check(t, other), "witness w0: no light client bootstrap for the primary's checkpoint "+checkpoint)
	})

	t.Run("a witness that does not serve the checkpoint's light client update", func(t *testing.T) {
		other := honestEthTrustRootNode(t)
		other.servesUpdates = false
		refused(t, check(t, other), "witness w0: no light client update for period 0")
	})

	t.Run("a witness that reports another next sync committee", func(t *testing.T) {
		other := honestEthTrustRootNode(t)
		other.update.NextSyncCommittee = fakeSyncCommittee(20)
		err := check(t, other)
		refused(t, err, "witness w0: next sync committee is")
		if strings.Contains(err.Error(), "current sync committee") {
			t.Fatalf("err = %v; the current committee agrees and is not a problem", err)
		}
	})

	// Before Gloas the bootstrap carries these as given, bound to nothing the relayer
	// checks: a primary that forged one, with the beacon header and block hash left
	// alone, would otherwise pass every witness.
	for _, tc := range []struct {
		field  string
		change func(*relayerclient.ExecutionPayloadHeader)
	}{
		{"state root", func(e *relayerclient.ExecutionPayloadHeader) { e.StateRoot = "0x" + strings.Repeat("66", 32) }},
		{"timestamp", func(e *relayerclient.ExecutionPayloadHeader) { e.Timestamp = "1606824803" }},
		{"block number", func(e *relayerclient.ExecutionPayloadHeader) { e.BlockNumber = "101" }},
	} {
		t.Run("a witness with another execution "+tc.field, func(t *testing.T) {
			other := honestEthTrustRootNode(t)
			tc.change(other.bootstrap.Data.Header.Execution)
			refused(t, check(t, other), "witness w0: checkpoint execution "+tc.field+" is")
		})
	}

	// specWith is ethTrustRootSpec with extra keys. The primary's spec lists no Fulu
	// or Gloas fork, as a release that does not know them would.
	specWith := func(extra string) string {
		return strings.Replace(ethTrustRootSpec, `"SYNC_COMMITTEE_SIZE":"8"}}`, `"SYNC_COMMITTEE_SIZE":"8",`+extra+`}}`, 1)
	}

	// A release that knows a fork lists it with FAR_FUTURE_EPOCH until it is
	// scheduled; an older one omits it. Both describe the same chain.
	t.Run("a witness that lists, unscheduled, the forks the primary omits", func(t *testing.T) {
		other := honestEthTrustRootNode(t)
		other.spec = specWith(`"FULU_FORK_VERSION":"0x06000000","FULU_FORK_EPOCH":"18446744073709551615",` +
			`"GLOAS_FORK_VERSION":"0x07000000","GLOAS_FORK_EPOCH":"18446744073709551615"`)
		agreement, err := agree(t, served(t, other)...)
		if err != nil || agreement.agreed != 1 {
			t.Fatalf("agreement = %+v, err = %v; want the witness agreeing", agreement, err)
		}
	})

	// Each fork is its own value, so the refusal names the one that differs.
	t.Run("a witness that has scheduled a fork the primary has not", func(t *testing.T) {
		other := honestEthTrustRootNode(t)
		other.spec = specWith(`"FULU_FORK_VERSION":"0x06000000","FULU_FORK_EPOCH":"100"`)
		refused(t, check(t, other), "witness w0: fulu fork epoch is 100, the primary's 18446744073709551615")
	})

	t.Run("a witness with another version of a scheduled fork", func(t *testing.T) {
		other := honestEthTrustRootNode(t)
		other.spec = strings.Replace(ethTrustRootSpec,
			`"ELECTRA_FORK_VERSION":"0x05000000"`, `"ELECTRA_FORK_VERSION":"0x05000001"`, 1)
		refused(t, check(t, other), "witness w0: electra fork version is 0x05000001, the primary's 0x05000000")
	})

	t.Run("a witness with another checkpoint header", func(t *testing.T) {
		other := honestEthTrustRootNode(t)
		other.bootstrap.Data.Header.Beacon.BodyRoot = "0x33"
		refused(t, check(t, other), "witness w0: checkpoint header body root is 0x33, the primary's "+
			primary.checkpointHeader.Beacon.BodyRoot)
	})

	t.Run("a witness whose answer cannot be read stops it", func(t *testing.T) {
		other := honestEthTrustRootNode(t)
		other.spec = strings.Replace(ethTrustRootSpec, `"ALTAIR_FORK_EPOCH":"0"`, `"ALTAIR_FORK_EPOCH":"soon"`, 1)
		refused(t, check(t, other), "witness w0: fork schedule")
	})

	t.Run("a witness that is down is skipped, and the others still count", func(t *testing.T) {
		witnesses := append(served(t, honestEthTrustRootNode(t)), downBeaconWitness(t))
		agreement, err := agree(t, witnesses...)
		if err != nil || agreement.agreed != 1 || len(agreement.unanswered) != 1 ||
			!strings.Contains(agreement.unanswered[0], "witness down: did not answer: genesis") {
			t.Fatalf("agreement = %+v, err = %v; want one agreeing witness and down skipped", agreement, err)
		}
	})

	// specDown is a witness whose spec request fails after it has served its genesis.
	specDown := func(t *testing.T, n ethTrustRootNode) BeaconWitness {
		t.Helper()
		node := serveEthTrustRoot(t, n)
		node.Fail("/eth/v1/config/spec", http.StatusInternalServerError, `{"code":500,"message":"internal error"}`)
		return BeaconWitness{Name: "w-spec-down", URL: node.URL()}
	}

	t.Run("a witness whose spec request fails after an agreeing genesis is skipped", func(t *testing.T) {
		agreement, err := agree(t, specDown(t, honestEthTrustRootNode(t)))
		if err != nil || agreement.agreed != 0 || len(agreement.unanswered) != 1 ||
			!strings.Contains(agreement.unanswered[0], "witness w-spec-down: did not answer: spec") {
			t.Fatalf("agreement = %+v, err = %v; want w-spec-down skipped", agreement, err)
		}
	})

	t.Run("a witness on another chain stops it even when its spec request then fails", func(t *testing.T) {
		other := honestEthTrustRootNode(t)
		other.genesisValidatorsRoot = "0x" + strings.Repeat("99", 32)
		_, err := agree(t, specDown(t, other))
		refused(t, err, "witness w-spec-down: genesis validators root is")
	})

	t.Run("a witness that disagrees stops it even when another is down", func(t *testing.T) {
		other := honestEthTrustRootNode(t)
		other.genesisValidatorsRoot = "0x" + strings.Repeat("99", 32)
		_, err := agree(t, append([]BeaconWitness{downBeaconWitness(t)}, served(t, other)...)...)
		refused(t, err, "witness w0: genesis validators root is")
	})
}

// TestEthTrustRootFields_CoverEveryForkAndHeaderField fails when a fork is added
// to ForkParameters, or a field to the beacon header, without being compared.
func TestEthTrustRootFields_CoverEveryForkAndHeaderField(t *testing.T) {
	compared := map[string]bool{}
	for _, field := range (ethTrustRoot{forkParameters: &relayerclient.ForkParameters{}}).fields() {
		compared[field.name] = true
	}
	want := func(name string) {
		t.Helper()
		if !compared[name] {
			t.Errorf("no compared value is named %q", name)
		}
	}
	// spaced is a field's JSON name with spaces, as the compared values name it.
	spaced := func(field reflect.StructField) string {
		return strings.ReplaceAll(strings.Split(field.Tag.Get("json"), ",")[0], "_", " ")
	}

	schedule := reflect.TypeFor[relayerclient.ForkParameters]()
	for i := range schedule.NumField() {
		field := schedule.Field(i)
		if field.Type == reflect.TypeFor[relayerclient.Fork]() {
			want(spaced(field) + " fork epoch")
			want(spaced(field) + " fork version")
			continue
		}
		want(spaced(field))
	}
	header := reflect.TypeFor[relayerclient.BeaconBlockHeader]()
	for i := range header.NumField() {
		want("checkpoint header " + spaced(header.Field(i)))
	}
}

// wasmClientRecorder stands in for the transaction handler: it counts the
// MsgCreateClient broadcasts CreateEthClient asks for. Any other method panics on
// the nil embedded handler, which fails the test.
type wasmClientRecorder struct {
	TransactionHandler
	created int
}

func (r *wasmClientRecorder) CreateWasmClient(context.Context, CosmosEndpoint, ibcexported.ClientState, ibcexported.ConsensusState, string) (string, error) {
	r.created++
	return "08-wasm-0", nil
}

// TestCreateEthClient_SendsNothingWhenAWitnessDisagrees is #599 LC-12 at the
// level of the command: a witness that disagrees, or cannot confirm the primary's
// checkpoint, stops CreateEthClient before MsgCreateClient is broadcast, and one
// that is down is skipped. The agreeing case shows the stand-in nodes are
// complete enough for the refusal to come from the witness.
func TestCreateEthClient_SendsNothingWhenAWitnessDisagrees(t *testing.T) {
	create := func(t *testing.T, witness BeaconWitness) (int, error) {
		t.Helper()
		recorder := &wasmClientRecorder{}
		evm := EVMEndpoint{
			Client:       rpcmock.NewEVMNode(t).Client(t),
			BeaconAPIURL: serveEthTrustRoot(t, honestEthTrustRootNode(t)).URL(),
		}
		_, err := NewWorker(recorder, nil).CreateEthClient(t.Context(), CosmosEndpoint{}, evm, "client-0", "deadbeef",
			EthTrustRootCheck{Witnesses: []BeaconWitness{witness}})
		return recorder.created, err
	}
	serving := func(t *testing.T, n ethTrustRootNode) BeaconWitness {
		t.Helper()
		return BeaconWitness{Name: "w0", URL: serveEthTrustRoot(t, n).URL()}
	}
	refusedBeforeBroadcast := func(t *testing.T, witness BeaconWitness, want string) {
		t.Helper()
		created, err := create(t, witness)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v; want the witness to refuse the trust root (%q)", err, want)
		}
		if created != 0 {
			t.Fatalf("%d MsgCreateClient broadcast(s) after the refusal; want none", created)
		}
	}

	t.Run("an agreeing witness lets the client be created", func(t *testing.T) {
		created, err := create(t, serving(t, honestEthTrustRootNode(t)))
		if err != nil || created != 1 {
			t.Fatalf("created %d client(s), err = %v; want one and no error", created, err)
		}
	})

	t.Run("a witness that is down leaves the configured beacon to create the client", func(t *testing.T) {
		created, err := create(t, downBeaconWitness(t))
		if err != nil || created != 1 {
			t.Fatalf("created %d client(s), err = %v; want one and no error", created, err)
		}
	})

	t.Run("a witness with another execution state root stops it before the broadcast", func(t *testing.T) {
		other := honestEthTrustRootNode(t)
		other.bootstrap.Data.Header.Execution.StateRoot = "0x" + strings.Repeat("66", 32)
		refusedBeforeBroadcast(t, serving(t, other), "witness w0: checkpoint execution state root is")
	})

	t.Run("a checkpoint off the witness's chain stops it before the broadcast", func(t *testing.T) {
		other := honestEthTrustRootNode(t)
		other.blockRoot = "0x" + strings.Repeat("cd", 32)
		refusedBeforeBroadcast(t, serving(t, other), "witness w0: block root at slot 64 is")
	})
}

// createEthClientFrom runs CreateEthClient against primary, the beacon node in the
// config, and counts the MsgCreateClient broadcasts.
func createEthClientFrom(t *testing.T, primary ethTrustRootNode, check EthTrustRootCheck) (int, error) {
	t.Helper()
	return createEthClientWith(t, rpcmock.NewEVMNode(t), primary, check)
}

// createEthClientWith is createEthClientFrom with executionNode as the execution
// node in the config.
func createEthClientWith(t *testing.T, executionNode *rpcmock.EVMNode, primary ethTrustRootNode, check EthTrustRootCheck) (int, error) {
	t.Helper()
	recorder := &wasmClientRecorder{}
	evm := EVMEndpoint{
		Client:       executionNode.Client(t),
		BeaconAPIURL: serveEthTrustRoot(t, primary).URL(),
	}
	_, err := NewWorker(recorder, nil).CreateEthClient(t.Context(), CosmosEndpoint{}, evm, "client-0", "deadbeef", check)
	return recorder.created, err
}

// TestCreateEthClient_RefusesWhatTheCheckpointDoesNotProve is #599 LC-12 for the
// beacon node in the config: with or without witnesses, what it serves must be
// proven by the root of the checkpoint block, or nothing is broadcast.
func TestCreateEthClient_RefusesWhatTheCheckpointDoesNotProve(t *testing.T) {
	t.Run("answers that the checkpoint proves create the client", func(t *testing.T) {
		created, err := createEthClientFrom(t, honestEthTrustRootNode(t), EthTrustRootCheck{})
		if err != nil || created != 1 {
			t.Fatalf("created %d client(s), err = %v; want one and no error", created, err)
		}
	})

	for _, tc := range []struct {
		name   string
		change func(*testing.T, *beacontest.Chain)
		want   string
	}{
		{
			"an execution state root the checkpoint block does not carry",
			func(_ *testing.T, c *beacontest.Chain) {
				c.Bootstrap.Data.Header.Execution.StateRoot = "0x" + strings.Repeat("66", 32)
			},
			"the execution payload header is not proven against the body root",
		},
		{
			"a current sync committee the checkpoint state does not hold",
			func(_ *testing.T, c *beacontest.Chain) {
				c.Bootstrap.Data.CurrentSyncCommittee = *fakeSyncCommittee(20)
			},
			"the current sync committee is not proven against the bootstrap header's state root",
		},
		{
			"a bootstrap of another block than the checkpoint",
			func(_ *testing.T, c *beacontest.Chain) { c.Bootstrap.Data.Header.Beacon.ProposerIndex = "8" },
			"the bootstrap header hashes to",
		},
		{
			"a next sync committee the attested state does not hold",
			func(_ *testing.T, c *beacontest.Chain) { c.Update.NextSyncCommittee = fakeSyncCommittee(20) },
			"the next sync committee is not proven against the attested header's state root",
		},
		{
			"a next sync committee the checkpoint's committee did not sign for",
			func(t *testing.T, c *beacontest.Chain) { c.SignByNext(t, 0, 1, 2, 3, 4, 5, 6, 7) },
			"refusing the next sync committee of period 0: the sync aggregate is not a signature of the attested header",
		},
		{
			"a next sync committee too few members signed for",
			func(t *testing.T, c *beacontest.Chain) { c.Sign(t, c.Spec.GenesisValidatorsRoot, 0, 1, 2, 3, 4) },
			"fewer than two thirds",
		},
	} {
		t.Run(tc.name+" is refused before the broadcast", func(t *testing.T) {
			chain := ethTrustRootChain(t)
			tc.change(t, chain)
			created, err := createEthClientFrom(t, ethTrustRootNodeOf(chain), EthTrustRootCheck{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v; want the primary's answer refused (%q)", err, tc.want)
			}
			if created != 0 {
				t.Fatalf("%d MsgCreateClient broadcast(s) after the refusal; want none", created)
			}
		})
	}
}

// TestCreateEthClient_TrustsOnlyThePinnedCheckpoint is #599 LC-12 with
// --trusted-block-root: the client is created from the pinned block or not at
// all, whatever the beacon node in the config would have chosen, and with no
// witness to compare against.
func TestCreateEthClient_TrustsOnlyThePinnedCheckpoint(t *testing.T) {
	pinned := func(root string) EthTrustRootCheck { return EthTrustRootCheck{TrustedBlockRoot: root} }
	// ownChain is a chain of the beacon node's own, which every check against its
	// own checkpoint accepts.
	ownChain := func(t *testing.T) *beacontest.Chain {
		t.Helper()
		return beacontest.NewChain(t, beacontest.ElectraSpec(), beacontest.Options{
			Execution: beacontest.Execution{StateRoot: "0x" + strings.Repeat("66", 32), Timestamp: 1606824791, BlockNumber: 100},
		})
	}
	refusedBeforeBroadcast := func(t *testing.T, primary ethTrustRootNode, check EthTrustRootCheck, want string) {
		t.Helper()
		created, err := createEthClientFrom(t, primary, check)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v; want the trusted block root refused (%q)", err, want)
		}
		if created != 0 {
			t.Fatalf("%d MsgCreateClient broadcast(s) after the refusal; want none", created)
		}
	}

	t.Run("the pinned block, held as finalized by the beacon node", func(t *testing.T) {
		chain := ethTrustRootChain(t)
		created, err := createEthClientFrom(t, ethTrustRootNodeOf(chain), pinned(chain.CheckpointRoot))
		if err != nil || created != 1 {
			t.Fatalf("created %d client(s), err = %v; want one and no error", created, err)
		}
	})

	t.Run("the pinned block with a witness that agrees", func(t *testing.T) {
		chain := ethTrustRootChain(t)
		witness := BeaconWitness{Name: "w0", URL: serveEthTrustRoot(t, honestEthTrustRootNode(t)).URL()}
		created, err := createEthClientFrom(t, ethTrustRootNodeOf(chain),
			EthTrustRootCheck{TrustedBlockRoot: chain.CheckpointRoot, Witnesses: []BeaconWitness{witness}})
		if err != nil || created != 1 {
			t.Fatalf("created %d client(s), err = %v; want one and no error", created, err)
		}
	})

	t.Run("a beacon node on a chain of its own", func(t *testing.T) {
		fake := ownChain(t)
		// Unpinned and without witnesses, its own checkpoint passes every check.
		if created, err := createEthClientFrom(t, ethTrustRootNodeOf(fake), EthTrustRootCheck{}); err != nil || created != 1 {
			t.Fatalf("unpinned: created %d client(s), err = %v; want the stand-in to be self-consistent", created, err)
		}
		real := ethTrustRootChain(t)
		refusedBeforeBroadcast(t, ethTrustRootNodeOf(fake), pinned(real.CheckpointRoot),
			"no light client bootstrap for the trusted block root "+real.CheckpointRoot)
	})

	t.Run("a beacon node serving its own bootstrap for the pinned root", func(t *testing.T) {
		real := ethTrustRootChain(t)
		lying := ethTrustRootNodeOf(ownChain(t))
		lying.blockRoot = real.CheckpointRoot
		refusedBeforeBroadcast(t, lying, pinned(real.CheckpointRoot), "has a header that hashes to")
	})

	t.Run("a pinned block off the beacon node's chain", func(t *testing.T) {
		chain := ethTrustRootChain(t)
		node := ethTrustRootNodeOf(chain)
		node.rootAtSlot = "0x" + strings.Repeat("cd", 32)
		refusedBeforeBroadcast(t, node, pinned(chain.CheckpointRoot),
			"the beacon node's block at slot 64 is 0x"+strings.Repeat("cd", 32)+", not the trusted block root")
	})

	t.Run("a pinned block the beacon node has not finalized", func(t *testing.T) {
		later := beacontest.NewChain(t, beacontest.ElectraSpec(), beacontest.Options{CheckpointSlot: 128})
		refusedBeforeBroadcast(t, ethTrustRootNodeOf(later), pinned(later.CheckpointRoot),
			"the trusted block, at slot 128, is not finalized on the beacon node, whose finalized slot is 64")
	})
}

func TestEthTrustRootAgreement_Warnings(t *testing.T) {
	skipped := "witness w: did not answer: genesis"
	for _, tc := range []struct {
		name      string
		agreement ethTrustRootAgreement
		pinned    bool
		want      []string
	}{
		{"a confirming witness", ethTrustRootAgreement{agreed: 1}, false, nil},
		{"a confirming witness and a pin", ethTrustRootAgreement{agreed: 1}, true, nil},
		{"nothing", ethTrustRootAgreement{}, false, []string{"the trust root was not cross-checked"}},
		{"a pin alone", ethTrustRootAgreement{}, true, []string{"the fork schedule and the slot timing were not cross-checked"}},
		{"a skipped witness beside a confirming one", ethTrustRootAgreement{agreed: 1, unanswered: []string{skipped}}, false,
			[]string{"skipped " + skipped}},
		{"a skipped witness and a pin", ethTrustRootAgreement{unanswered: []string{skipped}}, true,
			[]string{"skipped " + skipped, "the fork schedule and the slot timing were not cross-checked"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.agreement.warnings(tc.pinned)
			if len(got) != len(tc.want) {
				t.Fatalf("warnings = %q; want %d", got, len(tc.want))
			}
			for i := range got {
				if !strings.Contains(got[i], tc.want[i]) {
					t.Fatalf("warning %d = %q; want it to mention %q", i, got[i], tc.want[i])
				}
			}
		})
	}
}

// TestCreateEthClient_ChecksTheExecutionBlockOfAGloasCheckpoint: a Gloas-format
// bootstrap names its execution block by hash only, and the client takes its
// first state root, timestamp and block number from the header the execution
// node serves for that hash. The hash must be the one the checkpoint block
// proves, or nothing is broadcast.
func TestCreateEthClient_ChecksTheExecutionBlockOfAGloasCheckpoint(t *testing.T) {
	gloasSpec := strings.Replace(ethTrustRootSpec, `"SYNC_COMMITTEE_SIZE":"8"}}`,
		`"SYNC_COMMITTEE_SIZE":"8","FULU_FORK_VERSION":"0x06000000","FULU_FORK_EPOCH":"0",`+
			`"GLOAS_FORK_VERSION":"0x07000000","GLOAS_FORK_EPOCH":"0"}}`, 1)
	setup := func(t *testing.T) (*beacontest.Chain, ethTrustRootNode, *rpcmock.EVMNode) {
		t.Helper()
		chain := beacontest.NewChain(t, beacontest.GloasSpec(0), beacontest.Options{})
		node := ethTrustRootNodeOf(chain)
		node.spec = gloasSpec
		executionNode := rpcmock.NewEVMNode(t)
		executionNode.SetRawHeader(common.HexToHash(chain.Bootstrap.Data.Header.ExecutionBlockHash), chain.ExecutionHeaderRLP)
		return chain, node, executionNode
	}

	t.Run("the execution block the checkpoint proves", func(t *testing.T) {
		_, node, executionNode := setup(t)
		created, err := createEthClientWith(t, executionNode, node, EthTrustRootCheck{})
		if err != nil || created != 1 {
			t.Fatalf("created %d client(s), err = %v; want one and no error", created, err)
		}
	})

	t.Run("another execution block, which the execution node also serves", func(t *testing.T) {
		chain, node, executionNode := setup(t)
		forged := chain.Execution
		forged.StateRoot = "0x" + strings.Repeat("66", 32)
		hash, raw := beacontest.ExecutionHeaderRLP(t, forged)
		executionNode.SetRawHeader(hash, raw)
		node.bootstrap.Data.Header.ExecutionBlockHash = hash.Hex()
		created, err := createEthClientWith(t, executionNode, node, EthTrustRootCheck{})
		if err == nil || !strings.Contains(err.Error(), "the execution block hash is not proven against the body root") {
			t.Fatalf("err = %v; want the execution block refused", err)
		}
		if created != 0 {
			t.Fatalf("%d MsgCreateClient broadcast(s) after the refusal; want none", created)
		}
	})
}
