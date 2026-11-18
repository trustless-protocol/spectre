package services

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	ibcexported "github.com/cosmos/ibc-go/v10/modules/core/exported"

	"relayer/rpcmock"
)

const (
	ethTrustRootSlot          = "64"
	ethTrustRootPeriod uint64 = 0
	ethTrustRootSpec          = `{"data":{"GENESIS_FORK_VERSION":"0x00000000",` +
		`"ALTAIR_FORK_VERSION":"0x01000000","ALTAIR_FORK_EPOCH":"0",` +
		`"BELLATRIX_FORK_VERSION":"0x02000000","BELLATRIX_FORK_EPOCH":"0",` +
		`"CAPELLA_FORK_VERSION":"0x03000000","CAPELLA_FORK_EPOCH":"0",` +
		`"DENEB_FORK_VERSION":"0x04000000","DENEB_FORK_EPOCH":"0",` +
		`"ELECTRA_FORK_VERSION":"0x05000000","ELECTRA_FORK_EPOCH":"0",` +
		`"SECONDS_PER_SLOT":"12","SLOTS_PER_EPOCH":"32",` +
		`"EPOCHS_PER_SYNC_COMMITTEE_PERIOD":"256","SYNC_COMMITTEE_SIZE":"4"}}`
)

var (
	ethTrustRootGenesis    = "0x" + strings.Repeat("4b", 32)
	ethTrustRootCheckpoint = "0x" + strings.Repeat("ab", 32)
)

// ethTrustRootNode is what a stand-in beacon node says about the trust root. A test
// changes one field to make it disagree with the primary.
type ethTrustRootNode struct {
	// spec replaces ethTrustRootSpec when set.
	spec                  string
	genesisValidatorsRoot string
	blockRoot             string
	execution             ethTrustRootExecution
	nextCommitteeSeed     byte
	servesCheckpoint      bool
}

// ethTrustRootExecution is the part of the checkpoint's execution header that the
// client stores: its first consensus state's state root and timestamp, and its
// latest execution block number.
type ethTrustRootExecution struct {
	stateRoot, timestamp, blockNumber string
}

func honestEthTrustRootNode() ethTrustRootNode {
	return ethTrustRootNode{
		genesisValidatorsRoot: ethTrustRootGenesis,
		blockRoot:             ethTrustRootCheckpoint,
		execution: ethTrustRootExecution{
			stateRoot:   "0x" + strings.Repeat("5e", 32),
			timestamp:   "1606824791",
			blockNumber: "100",
		},
		nextCommitteeSeed: 9,
		servesCheckpoint:  true,
	}
}

// syncCommitteeJSON is a four-member committee of 48-byte keys derived from seed.
func syncCommitteeJSON(seed byte) string {
	keys := make([]string, 4)
	for i := range keys {
		keys[i] = fmt.Sprintf("%q", "0x"+strings.Repeat(fmt.Sprintf("%02x", int(seed)+i), 48))
	}
	return fmt.Sprintf(`{"pubkeys":[%s],"aggregate_pubkey":"0x%s"}`,
		strings.Join(keys, ","), strings.Repeat(fmt.Sprintf("%02x", seed), 48))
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
	node.Respond("/eth/v1/beacon/blocks/"+ethTrustRootSlot+"/root", fmt.Sprintf(`{"data":{"root":%q}}`, n.blockRoot))
	node.Respond("/eth/v2/beacon/blocks/"+ethTrustRootSlot, fmt.Sprintf(
		`{"version":"electra","data":{"message":{"slot":%q,"body":{"execution_payload":{"block_number":%q}}}}}`,
		ethTrustRootSlot, n.execution.blockNumber))
	if n.servesCheckpoint {
		node.Respond("/eth/v1/beacon/light_client/bootstrap/"+ethTrustRootCheckpoint, fmt.Sprintf(
			`{"data":{"header":{"beacon":{"slot":%q,"proposer_index":"7","parent_root":"0x01","state_root":"0x02",`+
				`"body_root":"0x03"},"execution":{"block_hash":"0x04","state_root":%q,"timestamp":%q,"block_number":%q}},`+
				`"current_sync_committee":%s,"current_sync_committee_branch":[]}}`,
			ethTrustRootSlot, n.execution.stateRoot, n.execution.timestamp, n.execution.blockNumber,
			syncCommitteeJSON(1)))
	}
	node.Respond("/eth/v1/beacon/light_client/updates", fmt.Sprintf(
		`[{"version":"electra","data":{"next_sync_committee":%s}}]`, syncCommitteeJSON(n.nextCommitteeSeed)))
	return node
}

func TestCheckEthTrustRootWitnesses(t *testing.T) {
	primary, err := observeEthTrustRoot(t.Context(), serveEthTrustRoot(t, honestEthTrustRootNode()).URL(),
		ethTrustRootSlot, ethTrustRootCheckpoint, ethTrustRootPeriod)
	if err != nil {
		t.Fatalf("observe the primary: %v", err)
	}
	agree := func(t *testing.T, witnesses ...BeaconWitness) (ethTrustRootAgreement, error) {
		t.Helper()
		return checkEthTrustRootWitnesses(t.Context(), witnesses, primary, ethTrustRootPeriod)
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
	// down is a witness whose server is gone: every request to it fails.
	down := func(t *testing.T) BeaconWitness {
		t.Helper()
		server := httptest.NewServer(http.NotFoundHandler())
		server.Close()
		return BeaconWitness{Name: "down", URL: server.URL}
	}
	refused := func(t *testing.T, err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v; want a refusal mentioning %q", err, want)
		}
	}

	t.Run("witnesses that report the same, whatever the case of their hex", func(t *testing.T) {
		upper := honestEthTrustRootNode()
		upper.genesisValidatorsRoot = "0x" + strings.ToUpper(strings.TrimPrefix(ethTrustRootGenesis, "0x"))
		agreement, err := agree(t, served(t, honestEthTrustRootNode(), upper)...)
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
		other := honestEthTrustRootNode()
		other.genesisValidatorsRoot = "0x" + strings.Repeat("99", 32)
		refused(t, check(t, honestEthTrustRootNode(), other), "witness w1: genesis validators root is")
	})

	t.Run("a witness with another block at the checkpoint slot", func(t *testing.T) {
		other := honestEthTrustRootNode()
		other.blockRoot = "0x" + strings.Repeat("cd", 32)
		refused(t, check(t, other), "witness w0: block root at slot 64 is")
	})

	t.Run("a witness that reports another next sync committee", func(t *testing.T) {
		other := honestEthTrustRootNode()
		other.nextCommitteeSeed = 20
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
		change func(*ethTrustRootExecution)
	}{
		{"state root", func(e *ethTrustRootExecution) { e.stateRoot = "0x" + strings.Repeat("66", 32) }},
		{"timestamp", func(e *ethTrustRootExecution) { e.timestamp = "1606824803" }},
		{"block number", func(e *ethTrustRootExecution) { e.blockNumber = "101" }},
	} {
		t.Run("a witness with another execution "+tc.field, func(t *testing.T) {
			other := honestEthTrustRootNode()
			tc.change(&other.execution)
			refused(t, check(t, other), "witness w0: checkpoint execution "+tc.field+" is")
		})
	}

	t.Run("a witness whose answer cannot be read stops it", func(t *testing.T) {
		other := honestEthTrustRootNode()
		other.spec = strings.Replace(ethTrustRootSpec, `"ALTAIR_FORK_EPOCH":"0"`, `"ALTAIR_FORK_EPOCH":"soon"`, 1)
		refused(t, check(t, other), "witness w0: fork schedule")
	})

	t.Run("a witness that no longer serves the checkpoint is skipped", func(t *testing.T) {
		other := honestEthTrustRootNode()
		other.servesCheckpoint = false
		agreement, err := agree(t, served(t, other)...)
		if err != nil || agreement.agreed != 0 || len(agreement.unanswered) != 1 ||
			!strings.Contains(agreement.unanswered[0], "witness w0: did not answer: bootstrap for "+ethTrustRootCheckpoint) {
			t.Fatalf("agreement = %+v, err = %v; want w0 skipped as unanswered", agreement, err)
		}
	})

	t.Run("a witness that is down is skipped, and the others still count", func(t *testing.T) {
		witnesses := append(served(t, honestEthTrustRootNode()), down(t))
		agreement, err := agree(t, witnesses...)
		if err != nil || agreement.agreed != 1 || len(agreement.unanswered) != 1 ||
			!strings.Contains(agreement.unanswered[0], "witness down: did not answer: genesis") {
			t.Fatalf("agreement = %+v, err = %v; want one agreeing witness and down skipped", agreement, err)
		}
	})

	t.Run("a witness that disagrees stops it even when another is down", func(t *testing.T) {
		other := honestEthTrustRootNode()
		other.genesisValidatorsRoot = "0x" + strings.Repeat("99", 32)
		_, err := agree(t, append([]BeaconWitness{down(t)}, served(t, other)...)...)
		refused(t, err, "witness w0: genesis validators root is")
	})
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
// level of the command: a witness that disagrees stops CreateEthClient before
// MsgCreateClient is broadcast, and one that does not answer is skipped. The
// agreeing case shows the stand-in nodes are complete enough for the refusal to
// come from the witness.
func TestCreateEthClient_SendsNothingWhenAWitnessDisagrees(t *testing.T) {
	create := func(t *testing.T, witness ethTrustRootNode) (int, error) {
		t.Helper()
		recorder := &wasmClientRecorder{}
		evm := EVMEndpoint{
			Client:       rpcmock.NewEVMNode(t).Client(t),
			BeaconAPIURL: serveEthTrustRoot(t, honestEthTrustRootNode()).URL(),
		}
		witnesses := []BeaconWitness{{Name: "w0", URL: serveEthTrustRoot(t, witness).URL()}}
		_, err := NewWorker(recorder, nil).CreateEthClient(t.Context(), CosmosEndpoint{}, evm, "client-0", "deadbeef", witnesses)
		return recorder.created, err
	}

	t.Run("an agreeing witness lets the client be created", func(t *testing.T) {
		created, err := create(t, honestEthTrustRootNode())
		if err != nil || created != 1 {
			t.Fatalf("created %d client(s), err = %v; want one and no error", created, err)
		}
	})

	t.Run("a witness that does not answer leaves the configured beacon to create the client", func(t *testing.T) {
		silent := honestEthTrustRootNode()
		silent.servesCheckpoint = false
		created, err := create(t, silent)
		if err != nil || created != 1 {
			t.Fatalf("created %d client(s), err = %v; want one and no error", created, err)
		}
	})

	t.Run("a witness with another execution state root stops it before the broadcast", func(t *testing.T) {
		other := honestEthTrustRootNode()
		other.execution.stateRoot = "0x" + strings.Repeat("66", 32)
		created, err := create(t, other)
		if err == nil || !strings.Contains(err.Error(), "witness w0: checkpoint execution state root is") {
			t.Fatalf("err = %v; want the witness to refuse the trust root", err)
		}
		if created != 0 {
			t.Fatalf("%d MsgCreateClient broadcast(s) after the refusal; want none", created)
		}
	})
}
