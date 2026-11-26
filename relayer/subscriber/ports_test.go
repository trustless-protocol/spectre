package subscriber

import (
	"bytes"
	"context"
	"io"
	"log"
	"math/big"
	"strings"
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

// #611. A junk send is neither tracked -- a tracked send expires and is then
// timed out at the relayer's expense, into the sender's own onTimeoutPacket --
// nor queued: the queue drains a few packets per tick, in order, so a queued
// junk send delays every real packet behind it. A send from the transfer app
// aimed at a refused port is both: tracked for its refund, queued for the
// module to refuse its delivery.
func TestEnqueueEthSendPacket_OutsideAllowedPorts(t *testing.T) {
	send := func(seq int64, payloads []contractICS26Router.IICS26RouterMsgsPayload) *contractICS26Router.ContractICS26RouterSendPacket {
		return &contractICS26Router.ContractICS26RouterSendPacket{
			Sequence: big.NewInt(seq),
			Packet: contractICS26Router.IICS26RouterMsgsPacket{
				SourceClient: "eth-client-0", DestClient: "cosmos-client-0", Payloads: payloads,
			},
			Raw: gethtypes.Log{BlockNumber: 88, Index: uint(seq)},
		}
	}

	t.Run("a junk send is neither tracked nor queued", func(t *testing.T) {
		bb := services.NewBatchBuilder()
		var logs bytes.Buffer
		enqueued, err := enqueueEthSendPacket(bb, log.New(&logs, "", 0), send(7, junkEthPayloads()), map[ethEventKey]struct{}{})
		if err != nil || enqueued {
			t.Fatalf("enqueue = %v, %v; want false, nil", enqueued, err)
		}
		if _, eth := bb.QueueDepths(); eth != 0 || bb.EthPendingTracker.Len() != 0 {
			t.Fatalf("queued %d, tracked %d; want neither", eth, bb.EthPendingTracker.Len())
		}
		if !strings.Contains(logs.String(), "SendPacket seq=7 ignored: source port") {
			t.Fatalf("an ignored send must say so:\n%s", logs.String())
		}
	})

	t.Run("a transfer send aimed at a refused port is tracked and queued", func(t *testing.T) {
		bb := services.NewBatchBuilder()
		aimed := []contractICS26Router.IICS26RouterMsgsPayload{{SourcePort: "transfer", DestPort: junkPort}}
		enqueued, err := enqueueEthSendPacket(bb, log.New(io.Discard, "", 0), send(8, aimed), map[ethEventKey]struct{}{})
		if err != nil || !enqueued {
			t.Fatalf("enqueue = %v, %v; want true, nil", enqueued, err)
		}
		if _, eth := bb.QueueDepths(); eth != 1 || bb.EthPendingTracker.Len() != 1 {
			t.Fatalf("queued %d, tracked %d; want 1 and 1", eth, bb.EthPendingTracker.Len())
		}
	})
}

// The acknowledgement half: an ack the router wrote for a Cosmos send runs the
// Cosmos source app when relayed, so a junk Cosmos app's ack stays out of the
// queue too.
func TestEnqueueEthWriteAcknowledgement_OutsideAllowedPortsIsNotQueued(t *testing.T) {
	bb := services.NewBatchBuilder()
	ev := &contractICS26Router.ContractICS26RouterWriteAcknowledgement{
		Sequence:         big.NewInt(9),
		Acknowledgements: [][]byte{[]byte("ack")},
		Packet: contractICS26Router.IICS26RouterMsgsPacket{
			SourceClient: "cosmos-client-0", DestClient: "eth-client-0", Payloads: junkEthPayloads(),
		},
		Raw: gethtypes.Log{BlockNumber: 99},
	}

	if enqueueEthWriteAcknowledgement(bb, log.New(io.Discard, "", 0), ev, map[ethEventKey]struct{}{}) {
		t.Fatal("a junk app's acknowledgement was queued")
	}
	if _, eth := bb.QueueDepths(); eth != 0 {
		t.Fatalf("queued %d, want 0", eth)
	}
}

// The Cosmos live path mirrors the ETH one.
func TestEnqueueCosmosPackets_LiveKeepsJunkOutOfTheQueue(t *testing.T) {
	const ethOnCosmos, cosmosOnEVM = "08-wasm-0", "eth-router-0"
	junk := cosmosTestPacket(1, ethOnCosmos, cosmosOnEVM)
	junk.Packet.Payloads = []channeltypesv2.Payload{{SourcePort: junkPort, DestinationPort: "transfer"}}
	aimed := cosmosTestPacket(2, ethOnCosmos, cosmosOnEVM)
	aimed.Packet.Payloads = []channeltypesv2.Payload{{SourcePort: "transfer", DestinationPort: junkPort}}

	bb := services.NewBatchBuilder()
	stats, err := enqueueCosmosPackets(context.Background(), cosmosTestDeps(ethOnCosmos, cosmosOnEVM), bb,
		[]services.CosmosPacket{junk, aimed}, map[cosmosEventKey]struct{}{}, false)
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if stats.skipped != 1 || stats.recovered != 1 {
		t.Fatalf("stats = %+v, want the junk send skipped and the aimed one queued", stats)
	}
	if cosmos, _ := bb.QueueDepths(); cosmos != 1 {
		t.Fatalf("queued %d packet(s), want only the transfer app's", cosmos)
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

// An acknowledgement written on ETH proves the Cosmos send was received, so the
// live path removes its timeout record whatever its ports. Recovery of the same
// event must do the same for a refused packet, or a record written before
// allowed_ports was narrowed outlives the acknowledgement that settled it.
func TestRecoverEthWriteAcknowledgements_SettlesARefusedPacketLikeTheLivePath(t *testing.T) {
	router := common.HexToAddress("0x00000000000000000000000000000000000000AA")
	server := ethRecoveryRPCServer(t, ethRecoveryLog(t, router, "WriteAcknowledgement", junkEthPayloads()))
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
	// The record as an older relayer, or a wider allowed_ports, left it:
	// straight into the tracker, since trackSend would refuse it now.
	packet := EthPacketToCosmosPacket(contractICS26Router.IICS26RouterMsgsPacket{
		SourceClient: "eth-client-0", DestClient: "cosmos-client-0", Payloads: junkEthPayloads(),
	}, big.NewInt(8))
	if !bb.PendingTracker.Add(packet, 1) {
		t.Fatal("could not seed the pending tracker")
	}

	if _, err := recoverEthWriteAcknowledgements(context.Background(), deps, bb, filterer, 80, 90, nil); err != nil {
		t.Fatalf("recovery: %v", err)
	}
	if got := bb.PendingTracker.Len(); got != 0 {
		t.Fatalf("pending tracker holds %d record(s) after the acknowledgement was recovered, want 0", got)
	}
}
