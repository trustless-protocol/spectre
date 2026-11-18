package services

import (
	"fmt"
	"strings"
	"testing"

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
	genesisValidatorsRoot string
	blockRoot             string
	nextCommitteeSeed     byte
	servesCheckpoint      bool
}

func honestEthTrustRootNode() ethTrustRootNode {
	return ethTrustRootNode{
		genesisValidatorsRoot: ethTrustRootGenesis,
		blockRoot:             ethTrustRootCheckpoint,
		nextCommitteeSeed:     9,
		servesCheckpoint:      true,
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

func serveEthTrustRoot(t *testing.T, n ethTrustRootNode) *rpcmock.BeaconNode {
	t.Helper()
	node := rpcmock.NewBeaconNode(t)
	node.Respond("/eth/v1/beacon/genesis", fmt.Sprintf(
		`{"data":{"genesis_time":"1606824023","genesis_validators_root":%q}}`, n.genesisValidatorsRoot))
	node.Respond("/eth/v1/config/spec", ethTrustRootSpec)
	node.Respond("/eth/v1/beacon/blocks/"+ethTrustRootSlot+"/root", fmt.Sprintf(`{"data":{"root":%q}}`, n.blockRoot))
	if n.servesCheckpoint {
		node.Respond("/eth/v1/beacon/light_client/bootstrap/"+ethTrustRootCheckpoint, fmt.Sprintf(
			`{"data":{"header":{"beacon":{"slot":%q,"proposer_index":"7","parent_root":"0x01","state_root":"0x02",`+
				`"body_root":"0x03"},"execution":{"block_hash":"0x04","block_number":"100"}},`+
				`"current_sync_committee":%s,"current_sync_committee_branch":[]}}`,
			ethTrustRootSlot, syncCommitteeJSON(1)))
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
	check := func(t *testing.T, nodes ...ethTrustRootNode) error {
		t.Helper()
		witnesses := make([]BeaconWitness, len(nodes))
		for i, n := range nodes {
			witnesses[i] = BeaconWitness{Name: fmt.Sprintf("w%d", i), URL: serveEthTrustRoot(t, n).URL()}
		}
		return checkEthTrustRootWitnesses(t.Context(), witnesses, primary, ethTrustRootPeriod)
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
		if err := check(t, honestEthTrustRootNode(), upper); err != nil {
			t.Fatalf("agreeing witnesses refused: %v", err)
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

	t.Run("a witness that does not know the checkpoint", func(t *testing.T) {
		other := honestEthTrustRootNode()
		other.servesCheckpoint = false
		refused(t, check(t, other), "witness w0: bootstrap for "+ethTrustRootCheckpoint)
	})
}
