package subscriber

import (
	"context"
	"io"
	"log"
	"math/big"
	"testing"

	contractICS26Router "relayer/bindings/ICS26Router"
	"relayer/services"

	channeltypesv2 "github.com/cosmos/ibc-go/v10/modules/core/04-channel/v2/types"
	"github.com/ethereum/go-ethereum/common"
	gethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
)

// junkPort is the port addIBCApp(address) gives a permissionless app.
const junkPort = "0x5fbdb2315678afecb367f032d93f642f64180aa3"

func junkEthPayloads() []contractICS26Router.IICS26RouterMsgsPayload {
	return []contractICS26Router.IICS26RouterMsgsPayload{{SourcePort: junkPort, DestPort: "transfer"}}
}

// #611. A junk send on the live path is still queued -- the relay module
// refuses it there and reports it -- but it is never tracked: a tracked send
// expires and is then timed out at the relayer's expense, into the sender's
// own onTimeoutPacket.
func TestEnqueueEthSendPacket_OutsideAllowedPortsIsNotTracked(t *testing.T) {
	bb := services.NewBatchBuilder()
	ev := &contractICS26Router.ContractICS26RouterSendPacket{
		Sequence: big.NewInt(7),
		Packet: contractICS26Router.IICS26RouterMsgsPacket{
			SourceClient: "eth-client-0", DestClient: "cosmos-client-0", Payloads: junkEthPayloads(),
		},
		Raw: gethtypes.Log{BlockNumber: 88},
	}

	enqueued, err := enqueueEthSendPacket(bb, ev, nil)
	if err != nil || !enqueued {
		t.Fatalf("enqueue = %v, %v; want the event handed on for the module to refuse", enqueued, err)
	}
	if got := bb.EthPendingTracker.Len(); got != 0 {
		t.Fatalf("eth pending tracker len = %d, want 0", got)
	}
}

// Recovery asks Cosmos and ETH about every historical event before queueing
// it. A packet outside allowed_ports is never relayed, so those queries are
// skipped. The Cosmos endpoint here has no client: reaching a query fails the
// scan, which is how the tests see that it was not reached.
func TestEthRecovery_SkipsPacketsOutsideAllowedPortsBeforeQuerying(t *testing.T) {
	router := common.HexToAddress("0x00000000000000000000000000000000000000AA")
	for _, tc := range []struct {
		name    string
		event   string
		recover func(context.Context, ethDeps, *services.BatchBuilder, *contractICS26Router.ContractICS26RouterFilterer) (ethRecoveryStats, error)
	}{
		{"send packets", "SendPacket", func(ctx context.Context, deps ethDeps, bb *services.BatchBuilder, f *contractICS26Router.ContractICS26RouterFilterer) (ethRecoveryStats, error) {
			return recoverEthSendPackets(ctx, deps, bb, f, 80, 90, nil)
		}},
		{"write acknowledgements", "WriteAcknowledgement", func(ctx context.Context, deps ethDeps, bb *services.BatchBuilder, f *contractICS26Router.ContractICS26RouterFilterer) (ethRecoveryStats, error) {
			return recoverEthWriteAcknowledgements(ctx, deps, bb, f, 80, 90, nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(payloads []contractICS26Router.IICS26RouterMsgsPayload) (ethRecoveryStats, *services.BatchBuilder, error) {
				server := ethRecoveryRPCServer(t, ethRecoveryLog(t, router, tc.event, payloads))
				ethClient, err := ethclient.Dial(server.URL)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(ethClient.Close)
				filterer, err := contractICS26Router.NewContractICS26RouterFilterer(router, ethClient)
				if err != nil {
					t.Fatal(err)
				}
				deps := ethDeps{
					EVM:    services.EVMEndpoint{Client: ethClient, Contracts: services.EVMContracts{Router: router}},
					Logger: log.New(io.Discard, "", 0),
				}
				bb := services.NewBatchBuilder()
				stats, err := tc.recover(context.Background(), deps, bb, filterer)
				return stats, bb, err
			}

			stats, bb, err := run(junkEthPayloads())
			if err != nil {
				t.Fatalf("recovery queried Cosmos for a refused packet: %v", err)
			}
			if stats.skipped != 1 || stats.recovered != 0 {
				t.Fatalf("stats = %+v, want the refused packet counted as skipped", stats)
			}
			if _, eth := bb.QueueDepths(); eth != 0 || bb.EthPendingTracker.Len() != 0 {
				t.Fatalf("queued %d, tracked %d; want neither", eth, bb.EthPendingTracker.Len())
			}

			// The control: an ICS20 packet does reach the query, and fails it.
			if _, _, err := run(transferEthPayloads()); err == nil {
				t.Fatal("an ICS20 packet did not reach the Cosmos query; the test cannot tell a skip from a pass")
			}
			// So does one from the transfer app aimed at a refused port: it is not
			// delivered, but it is tracked for its timeout, which runs only the
			// source app.
			aimed := []contractICS26Router.IICS26RouterMsgsPayload{{SourcePort: "transfer", DestPort: junkPort}}
			if _, _, err := run(aimed); err == nil {
				t.Fatal("a send from the transfer app aimed at a refused port was skipped; it is owed its timeout")
			}
		})
	}
}

// The Cosmos mirror: recovery checks ETH before queueing a historical Cosmos
// event, and skips that query for a packet outside allowed_ports.
func TestEnqueueCosmosPackets_RecoverySkipsPacketsOutsideAllowedPorts(t *testing.T) {
	const ethOnCosmos, cosmosOnEVM = "08-wasm-0", "eth-router-0"
	packet := func(sourcePort string, destPort ...string) services.CosmosPacket {
		p := cosmosTestPacket(1, ethOnCosmos, cosmosOnEVM)
		dest := "transfer"
		if len(destPort) > 0 {
			dest = destPort[0]
		}
		p.Packet.Payloads = []channeltypesv2.Payload{{SourcePort: sourcePort, DestinationPort: dest}}
		return p
	}

	bb := services.NewBatchBuilder()
	stats, err := enqueueCosmosPackets(context.Background(), cosmosTestDeps(ethOnCosmos, cosmosOnEVM), bb,
		[]services.CosmosPacket{packet(junkPort)}, map[cosmosEventKey]struct{}{}, true)
	if err != nil {
		t.Fatalf("recovery queried ETH for a refused packet: %v", err)
	}
	if stats.skipped != 1 || stats.recovered != 0 {
		t.Fatalf("stats = %+v, want the refused packet counted as skipped", stats)
	}
	if cosmos, _ := bb.QueueDepths(); cosmos != 0 {
		t.Fatalf("queued %d packet(s), want 0", cosmos)
	}

	// The control: cosmosTestDeps has no ETH client, so an ICS20 packet fails
	// at the query the junk one skipped.
	if _, err := enqueueCosmosPackets(context.Background(), cosmosTestDeps(ethOnCosmos, cosmosOnEVM), services.NewBatchBuilder(),
		[]services.CosmosPacket{packet("transfer")}, map[cosmosEventKey]struct{}{}, true); err == nil {
		t.Fatal("an ICS20 packet did not reach the ETH query; the test cannot tell a skip from a pass")
	}
	// One from the transfer app aimed at a refused port goes on to the module,
	// which tracks it for its timeout.
	if _, err := enqueueCosmosPackets(context.Background(), cosmosTestDeps(ethOnCosmos, cosmosOnEVM), services.NewBatchBuilder(),
		[]services.CosmosPacket{packet("transfer", junkPort)}, map[cosmosEventKey]struct{}{}, true); err == nil {
		t.Fatal("a send from the transfer app aimed at a refused port was skipped; it is owed its timeout")
	}
}
