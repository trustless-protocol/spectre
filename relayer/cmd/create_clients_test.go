package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/zap"

	tendermintClient "relayer/client"
	"relayer/client/clienttest"
	"relayer/rpcmock"
	"relayer/services"
	"relayer/transaction"
)

// ethToCosmosPlusL2Config is the shape that makes #310 reachable: an eth_to_cosmos
// module supplies the beacon endpoint, an L2 module supplies the ics26_client_id
// selectCosmosSource promotes into CosmosToEthConfig, and no cosmos_to_eth module
// exists for the write-back to target. Every guard except the write itself passes.
const ethToCosmosPlusL2Config = `{
	"modules": [
		{"name": "eth-to-cosmos", "src_chain": "ethereum", "dst_chain": "cosmos",
		 "config": {"eth_beacon_api_url": "http://127.0.0.1:5052"}},
		{"name": "cosmos-to-arbitrum", "src_chain": "cosmos", "dst_chain": "arbitrum",
		 "config": {"tm_rpc_url": "http://127.0.0.1:26657", "eth_rpc_url": "http://127.0.0.1:8547",
		            "eth_ws_url": "ws://127.0.0.1:8548",
		            "ics26_address": "0x80741a37e3644612f0465145c9709a90b6d77ee3",
		            "ics26_client_id": "arb-client-0"}}
	]
}`

func writeConfigFixture(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(body), configFilePerm); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

// TestCreateClientsCosmos_RefusesAConfigItCannotRecordInto is the #310 regression.
//
// The RPC endpoints point at closed ports on purpose: the precheck must run BEFORE
// buildCreateClientsDeps dials anything, so a failure here has to be the recording
// destination and not a connection. If the check is ever moved below the dial, this
// test reports a dial error instead and fails.
func TestCreateClientsCosmos_RefusesAConfigItCannotRecordInto(t *testing.T) {
	configPath := writeConfigFixture(t, ethToCosmosPlusL2Config)
	cfg, err := loadConfig(configPath)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	sel := selectCosmosSource(cfg)
	// Precondition of the regression: this config reaches the spend in every other way.
	if sel.CosmosToEthConfig.ICS26ClientID != "arb-client-0" {
		t.Fatalf("selectCosmosSource picked %q, want the L2 module — fixture no longer reproduces the shape",
			sel.CosmosToEthConfig.ICS26ClientID)
	}
	if resolveBeaconURL(sel) == "" {
		t.Fatal("beacon URL empty — the earlier guard would abort and this fixture proves nothing")
	}

	_, err = runCreateClientsCosmos(zap.NewNop(), sel, configPath, "deadbeef", services.EthTrustRootCheck{})
	if err == nil {
		t.Fatal("runCreateClientsCosmos succeeded; want a refusal before any client is created")
	}
	if !strings.Contains(err.Error(), "could not be recorded") {
		t.Fatalf("error = %v; want the pre-spend refusal (a dial error means the check runs too late)", err)
	}
	if !strings.Contains(err.Error(), "arb-client-0") {
		t.Fatalf("error = %v; want it to name the unresolvable source id", err)
	}
}

const validCosmosToEthConfig = `{
	"modules": [
		{"name": "cosmos-to-eth", "src_chain": "cosmos", "dst_chain": "ethereum",
		 "config": {"tm_rpc_url": "http://127.0.0.1:26657", "eth_rpc_url": "http://127.0.0.1:8545",
		            "eth_ws_url": "ws://127.0.0.1:8546",
		            "ics26_address": "0x80741a37e3644612f0465145c9709a90b6d77ee3",
		            "ics26_client_id": "chain-a"}},
		{"name": "eth-to-cosmos", "src_chain": "ethereum", "dst_chain": "cosmos",
		 "config": {"eth_beacon_api_url": "http://127.0.0.1:5052"}}
	]
}`

// TestDeployCosmosClientOnEth_ChecksTheModulesBeforeSpendingAnything is the #568
// regression for create-clients-eth. A module left out of the config reaches the
// SpectreClient constructor as address(0), and a module without code makes the
// client accept whatever it is shown; the deploy has to stop first, before any
// Cosmos work and before a transaction is sent.
//
// spectre_client is left empty on purpose: a configured one that is reusable returns
// early and is never deployed, so it is not judged here.
func TestDeployCosmosClientOnEth_ChecksTheModulesBeforeSpendingAnything(t *testing.T) {
	contracts := services.EVMContracts{
		UpdateClient: updateClientAddr, Membership: membershipAddr, Misbehaviour: misbehaviourAddr,
	}
	run := func(t *testing.T, evmNode *rpcmock.EVMNode, cosmosNode *rpcmock.CosmosNode, c services.EVMContracts) error {
		t.Helper()
		return deployWithTrustRoot(t, evmNode, cosmosNode, c, tendermintClient.TrustRootCheck{})
	}

	t.Run("an unset misbehaviour module", func(t *testing.T) {
		evmNode, cosmosNode := rpcmock.NewEVMNode(t), rpcmock.NewCosmosNode(t)
		evmNode.SetCode(updateClientAddr, deployedCode)
		evmNode.SetCode(membershipAddr, deployedCode)
		unset := contracts
		unset.Misbehaviour = common.HexToAddress("") // what an empty config field becomes

		err := run(t, evmNode, cosmosNode, unset)

		if err == nil || !strings.Contains(err.Error(), "cosmos_to_eth.misbehaviour is not set") {
			t.Fatalf("error = %v; want a refusal naming the unset misbehaviour module", err)
		}
		assertNothingSpent(t, evmNode, cosmosNode)
	})

	t.Run("a misbehaviour module without code", func(t *testing.T) {
		evmNode, cosmosNode := rpcmock.NewEVMNode(t), rpcmock.NewCosmosNode(t)
		evmNode.SetCode(updateClientAddr, deployedCode)
		evmNode.SetCode(membershipAddr, deployedCode) // nothing at misbehaviourAddr

		err := run(t, evmNode, cosmosNode, contracts)

		if err == nil || !strings.Contains(err.Error(), misbehaviourAddr.Hex()+" holds no code") {
			t.Fatalf("error = %v; want a refusal naming the module without code", err)
		}
		assertNothingSpent(t, evmNode, cosmosNode)
	})

	// The control: with every module deployed the check lets the run through, which
	// here means it fails later, on the Cosmos side that the stand-in does not serve.
	t.Run("all three deployed goes on to the Cosmos side", func(t *testing.T) {
		evmNode, cosmosNode := rpcmock.NewEVMNode(t), rpcmock.NewCosmosNode(t)
		for _, a := range []common.Address{updateClientAddr, membershipAddr, misbehaviourAddr} {
			evmNode.SetCode(a, deployedCode)
		}

		err := run(t, evmNode, cosmosNode, contracts)

		if err == nil || !strings.Contains(err.Error(), "failed to get genesis") {
			t.Fatalf("error = %v; want the run to get past the module check and fail fetching the Cosmos genesis", err)
		}
		if strings.Contains(err.Error(), "refusing to deploy") {
			t.Fatalf("refused to deploy modules that are all deployed: %v", err)
		}
	})
}

// deployWithTrustRoot runs deployCosmosClientOnEth against the stand-in nodes. A
// trusting period is passed so the unbonding-time query is not what fails.
func deployWithTrustRoot(
	t *testing.T,
	evmNode *rpcmock.EVMNode,
	cosmosNode *rpcmock.CosmosNode,
	contracts services.EVMContracts,
	trustRoot tendermintClient.TrustRootCheck,
) error {
	t.Helper()
	cfg := &appConfig{HasCosmosToEth: true, CosmosToEthConfig: cosmosToEthConfig{EthRpcUrl: evmNode.URL()}}
	deps := services.RelayDeps{
		Cosmos: services.CosmosEndpoint{Client: cosmosNode.Client(t)},
		EVM:    services.EVMEndpoint{Client: evmNode.Client(t), Contracts: contracts},
		IDs:    services.ClientIDs{CosmosOnEVM: "client-0", EVMOnCosmos: "08-wasm-0"},
	}
	_, err := deployCosmosClientOnEth(
		zap.NewNop(), cfg, "", "08-wasm-0", "2/3", 100, trustRoot, deps, deps.Cosmos.Client, &transaction.Handler{})
	return err
}

// TestDeployCosmosClientOnEth_ChecksTheTrustRootBeforeSpendingAnything is #599 LC-12
// at the command level: the trust-root check reaches the genesis fetch and stops the
// deploy before any transaction is sent. The checks themselves are tested in
// relayer/client (trust_root_test.go).
func TestDeployCosmosClientOnEth_ChecksTheTrustRootBeforeSpendingAnything(t *testing.T) {
	evmNode, cosmosNode := rpcmock.NewEVMNode(t), rpcmock.NewCosmosNode(t)
	for _, a := range []common.Address{updateClientAddr, membershipAddr, misbehaviourAddr} {
		evmNode.SetCode(a, deployedCode)
	}
	// A hash without the height it belongs to cannot be checked.
	unusable := tendermintClient.TrustRootCheck{Hash: make([]byte, 32)}

	err := deployWithTrustRoot(t, evmNode, cosmosNode, services.EVMContracts{
		UpdateClient: updateClientAddr, Membership: membershipAddr, Misbehaviour: misbehaviourAddr,
	}, unusable)

	if err == nil || !strings.Contains(err.Error(), "a trusted hash needs the height it belongs to") {
		t.Fatalf("error = %v; want the trust root check refused", err)
	}
	assertNothingSpent(t, evmNode, cosmosNode)
}

// TestDeployCosmosClientOnEth_SendsNothingWhenAWitnessDisagrees is #599 LC-12 at
// the command level with real answers: the RPC in the config serves a block
// signed by its validators, a witness that reports another chain's block stops
// the deploy before any transaction is sent, and one that does not answer is
// skipped.
func TestDeployCosmosClientOnEth_SendsNothingWhenAWitnessDisagrees(t *testing.T) {
	const chainID, height, unbonding = "trust-root-1", int64(10), 21 * 24 * time.Hour
	real := clienttest.NewSignedChain(t, chainID, height, "real")
	fake := clienttest.NewSignedChain(t, chainID, height, "fake")
	// The agreeing run gets as far as signing the deploy, which an empty key stops,
	// whatever the environment running the test holds.
	t.Setenv("ETH_PRIVATE_KEY", "")

	// deploy runs the command with one witness serving witnessChain, or answering
	// nothing at all when witnessChain is nil.
	deploy := func(t *testing.T, witnessChain *clienttest.SignedChain) (*rpcmock.EVMNode, error) {
		t.Helper()
		evmNode, cosmosNode, witnessNode := rpcmock.NewEVMNode(t), rpcmock.NewCosmosNode(t), rpcmock.NewCosmosNode(t)
		for _, a := range []common.Address{updateClientAddr, membershipAddr, misbehaviourAddr} {
			evmNode.SetCode(a, deployedCode)
		}
		clienttest.ServeSignedChain(cosmosNode, real, unbonding)
		if witnessChain != nil {
			clienttest.ServeSignedChain(witnessNode, *witnessChain, unbonding)
		}
		check := tendermintClient.TrustRootCheck{Witnesses: []tendermintClient.TrustRootWitness{
			{Name: "w0", Client: witnessNode.Client(t)},
		}}
		return evmNode, deployWithTrustRoot(t, evmNode, cosmosNode, services.EVMContracts{
			UpdateClient: updateClientAddr, Membership: membershipAddr, Misbehaviour: misbehaviourAddr,
		}, check)
	}

	t.Run("an agreeing witness lets the deploy reach signing", func(t *testing.T) {
		_, err := deploy(t, &real)
		if err == nil || !strings.Contains(err.Error(), "private key") {
			t.Fatalf("error = %v; want the deploy past the trust root, stopped at its signing key", err)
		}
	})

	t.Run("a witness that does not answer is skipped, and the deploy reaches signing", func(t *testing.T) {
		_, err := deploy(t, nil)
		if err == nil || !strings.Contains(err.Error(), "private key") {
			t.Fatalf("error = %v; want the deploy past the trust root, stopped at its signing key", err)
		}
	})

	t.Run("a witness on another chain stops it before any transaction", func(t *testing.T) {
		evmNode, err := deploy(t, &fake)
		if err == nil || !strings.Contains(err.Error(), "witness w0: header hashes to") {
			t.Fatalf("error = %v; want the witness to refuse the trust root", err)
		}
		if sent := evmNode.SentRawTxs(); len(sent) != 0 {
			t.Fatalf("%d transaction(s) were sent after the refusal; want none", len(sent))
		}
	})
}

// assertNothingSpent proves the refusal came first: no transaction reached the
// Ethereum node and the Cosmos node was not asked for anything the deploy needs.
func assertNothingSpent(t *testing.T, evmNode *rpcmock.EVMNode, cosmosNode *rpcmock.CosmosNode) {
	t.Helper()
	if sent := evmNode.SentRawTxs(); len(sent) != 0 {
		t.Fatalf("%d transaction(s) were sent before the modules were checked", len(sent))
	}
	for _, method := range []string{"status", "block", "commit", "validators", "abci_query"} {
		if n := cosmosNode.Calls(method); n != 0 {
			t.Fatalf("the Cosmos node was asked %q %d time(s) before the modules were checked", method, n)
		}
	}
}

// TestCreateClientsCosmos_RefusesTheEthTrustRootFlagsOnAnL2Run runs the command:
// --trusted-block-root on a run with --l2-config, which creates L2 clients only,
// stops it after the preflight and before the L2 config is even read, so nothing
// is created and nothing is signed.
func TestCreateClientsCosmos_RefusesTheEthTrustRootFlagsOnAnL2Run(t *testing.T) {
	evm := rpcmock.NewEVMNode(t)
	cosmos := rpcmock.NewCosmosNode(t)
	cosmos.Handle("status", func(json.RawMessage) (any, error) { return statusResult("chain-a"), nil })
	beacon := rpcmock.NewBeaconNode(t)
	beacon.Respond("/eth/v1/beacon/genesis",
		`{"data":{"genesis_time":"1606824023","genesis_validators_root":"0x`+strings.Repeat("4b", 32)+`"}}`)
	configPath := writeConfigFixture(t, fmt.Sprintf(`{
	"modules": [
		{"name": "cosmos-to-eth", "src_chain": "cosmos", "dst_chain": "ethereum",
		 "config": {"tm_rpc_url": %q, "eth_rpc_url": %q, "eth_ws_url": "ws://127.0.0.1:1",
		            "ics26_address": "0x80741a37e3644612f0465145c9709a90b6d77ee3", "ics26_client_id": "chain-a"}},
		{"name": "eth-to-cosmos", "src_chain": "ethereum", "dst_chain": "cosmos",
		 "config": {"eth_beacon_api_url": %q}}
	]
}`, cosmos.URL(), evm.URL(), beacon.URL()))

	cmd := CreateClientsCosmos(zap.NewNop())
	cmd.SetArgs([]string{"--" + flagConfigPath, configPath, "--" + flagL2Config, filepath.Join(t.TempDir(), "absent.json"),
		"--" + flagTrustedRoot, "0x" + strings.Repeat("ab", 32)})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "which a run with --"+flagL2Config+" does not create") {
		t.Fatalf("err = %v; want --%s refused on an L2 run", err, flagTrustedRoot)
	}
	if calls := cosmos.Calls("status"); calls == 0 {
		t.Fatal("the preflight did not reach the Cosmos node; the refusal came from somewhere else")
	}
}
