package main

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"math/big"
	"os"
	contractICS26Router "relayer/bindings/ICS26Router"
	"relayer/chain"
	"relayer/relay"
	"relayer/services"
	"relayer/subscriber"
	workergroup "relayer/workers"
	"strings"
	"testing"
	"time"

	channeltypesv2 "github.com/cosmos/ibc-go/v10/modules/core/04-channel/v2/types"
)

func ackTestPacket(sequence uint64) channeltypesv2.Packet {
	return channeltypesv2.Packet{
		Sequence: sequence, SourceClient: "08-wasm-0", DestinationClient: "eth-router-0",
	}
}

// The two halves of an owed acknowledgement land on OPPOSITE modules: a
// Cosmos-origin send is delivered by cosmos->eth (the debt) and the
// acknowledgement written for it comes back as an ETH WriteAcknowledgement
// relayed by eth->cosmos (the settlement), and the mirror image for an
// ETH-origin send. With the hooks on one module only, every module recorded
// debts the other settled, so nothing ever cleared.
//
// This asserts the shared tracker makes cross-module settlement work: record
// through one module's hook, clear through the other's.
func TestAckWatchHooks_OwedAckSettlesAcrossModules(t *testing.T) {
	svc := services.New(nil, nil, services.DefaultConfig())

	packet := ackTestPacket(7)
	if !svc.RecordAckDue(packet) {
		t.Fatal("recording the owed acknowledgement failed")
	}
	if got := svc.OverdueAcks(0); len(got) != 1 {
		t.Fatalf("overdue = %v, want the freshly recorded debt", got)
	}

	// The settlement arrives from the other direction's module, through the same
	// Services and therefore the same tracker.
	svc.ClearAckDue(packet)
	if got := svc.OverdueAcks(0); len(got) != 0 {
		t.Fatalf("overdue = %v after the acknowledgement was relayed, want none", got)
	}
}

// A nil AckDueTracker panics on the first RecordAckDue, and Services.New uses
// the default constructor -- so this is the ordinary adapter-engine path.
func TestAckWatchHooks_DefaultServicesCanRecordAnOwedAck(t *testing.T) {
	svc := services.New(nil, nil, services.DefaultConfig())
	if svc.BatchBuilder.AckDueTracker == nil {
		t.Fatal("the default batch builder left AckDueTracker nil; RecordAckDue would panic")
	}
	if !svc.RecordAckDue(ackTestPacket(1)) {
		t.Fatal("recording an owed acknowledgement on a default Services failed")
	}
}

// The cosmos<->eth engine registers a client-update observer on both of its
// modules; the two L2 builders did not, so an L2 process never printed a "last
// client update" line and `relayer status` had no client age for it. Every
// relay.NewModule in cmd must pair with a WithClientUpdateObserver -- checked
// structurally, like the log-label list, because these sit inside builders a
// unit test cannot drive without live endpoints.
func TestRunAdapterEngine_EveryModuleObservesItsClientUpdates(t *testing.T) {
	t.Parallel()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		modules := strings.Count(string(src), "relay.NewModule(")
		if modules == 0 {
			continue
		}
		seen += modules
		if observers := strings.Count(string(src), "relay.WithClientUpdateObserver("); observers < modules {
			t.Errorf("%s builds %d module(s) but registers %d client-update observer(s); the path's client age would never be reported", name, modules, observers)
		}
	}
	if seen < 4 {
		t.Fatalf("found %d relay.NewModule call(s) in cmd, expected the four relay paths", seen)
	}
}

// #643: the overdue report can only say what happened to an owed
// acknowledgement if the module that is handed it says so, and that is the
// module that did NOT record the debt. The observer is an argument of
// relay.WithAckWatch, so no module can be wired with the watch and without it
// by leaving a line out; what is left to pin is that no call passes nil. Read
// from the syntax tree, so a comment or a string cannot satisfy it.
func TestRunAdapterEngine_EveryAckWatchHasAnObserver(t *testing.T) {
	t.Parallel()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	seen := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "WithAckWatch" {
				return true
			}
			if pkgName, ok := sel.X.(*ast.Ident); !ok || pkgName.Name != "relay" {
				return true
			}
			seen++
			const observerArg = 4 // interval, threshold, due, settled, observed, overdue
			if len(call.Args) <= observerArg {
				t.Errorf("%s: relay.WithAckWatch with %d argument(s)", fset.Position(call.Pos()), len(call.Args))
				return true
			}
			if ident, ok := call.Args[observerArg].(*ast.Ident); ok && ident.Name == "nil" {
				t.Errorf("%s: relay.WithAckWatch without an observer; this module's acknowledgements would all be reported as not observed",
					fset.Position(call.Pos()))
			}
			return true
		})
	}
	if seen < 4 {
		t.Fatalf("found %d relay.WithAckWatch call(s) in cmd, expected one on each module of the two paths that record debts", seen)
	}
}

// The observe hook is the decode half: the module hands it proto bytes and a
// stage, and the ledger must end up describing that packet's debt.
func TestAckWatchHooks_ObservedReachesTheLedger(t *testing.T) {
	svc := services.New(nil, nil, services.DefaultConfig())
	due, settled, observed := ackWatchHooks(svc)

	packet := ackTestPacket(7)
	raw, err := packet.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if !due(raw) {
		t.Fatal("recording the owed acknowledgement failed")
	}
	if got := svc.OverdueAcks(0); len(got) != 1 || got[0].Stage != services.AckNotObserved {
		t.Fatalf("overdue = %+v, want one debt not yet observed", got)
	}

	observed(raw, services.AckAwaitingHeight)
	if got := svc.OverdueAcks(0); len(got) != 1 || got[0].Stage != services.AckAwaitingHeight {
		t.Fatalf("overdue = %+v, want the debt reported as waiting for its height", got)
	}

	// Bytes that do not decode are the relay path's to report; the hook must
	// neither panic nor disturb the ledger.
	observed([]byte{0xff, 0xff}, services.AckRelayFailing)
	if got := svc.OverdueAcks(0); len(got) != 1 || got[0].Stage != services.AckAwaitingHeight {
		t.Fatalf("overdue = %+v after an undecodable note, want it unchanged", got)
	}

	settled(raw)
	if got := svc.OverdueAcks(0); len(got) != 0 {
		t.Fatalf("overdue = %+v after settlement, want none", got)
	}
}

// #643: the debt is recorded from the packet as one chain wrote it, and the
// note comes from the packet as the OTHER chain wrote it back. NoteAckObserved
// matches the two by packet identity, so both forms must give the same one:
// otherwise every note is dropped and the report says "not observed" of an
// acknowledgement sitting in the relay queue. The test above cannot show that,
// because it records and notes the same bytes.
func TestAckWatchHooks_ObservedMatchesTheDebtAcrossChains(t *testing.T) {
	// One packet in both forms: as Cosmos encodes it in its events
	// (encoded_packet_hex), and as the ETH router emits it, converted the way the
	// ETH and L2 sources convert it.
	forms := func(t *testing.T, sourceClient, destClient string) (cosmosRaw, ethRaw []byte) {
		t.Helper()
		const sequence, timeout = 9, 1_900_000_000
		value := []byte{0xde, 0xad, 0xbe, 0xef}
		cosmos := channeltypesv2.Packet{
			Sequence: sequence, SourceClient: sourceClient, DestinationClient: destClient, TimeoutTimestamp: timeout,
			Payloads: []channeltypesv2.Payload{{
				SourcePort: "transfer", DestinationPort: "transfer", Version: "ics20-1",
				Encoding: "application/x-solidity-abi", Value: value,
			}},
		}
		eth := subscriber.EthPacketToCosmosPacket(contractICS26Router.IICS26RouterMsgsPacket{
			Sequence: sequence, SourceClient: sourceClient, DestClient: destClient, TimeoutTimestamp: timeout,
			Payloads: []contractICS26Router.IICS26RouterMsgsPayload{{
				SourcePort: "transfer", DestPort: "transfer", Version: "ics20-1",
				Encoding: "application/x-solidity-abi", Value: value,
			}},
		}, new(big.Int).SetUint64(sequence))
		var err error
		if cosmosRaw, err = cosmos.Marshal(); err != nil {
			t.Fatal(err)
		}
		if ethRaw, err = eth.Marshal(); err != nil {
			t.Fatal(err)
		}
		return cosmosRaw, ethRaw
	}

	for _, tc := range []struct {
		name      string
		debt, ack func(cosmosRaw, ethRaw []byte) []byte
		src, dst  string
	}{
		{
			name: "a Cosmos send, acknowledged on Ethereum",
			src:  "08-wasm-0", dst: "client-0",
			debt: func(cosmosRaw, _ []byte) []byte { return cosmosRaw },
			ack:  func(_, ethRaw []byte) []byte { return ethRaw },
		},
		{
			name: "an Ethereum send, acknowledged on Cosmos",
			src:  "client-0", dst: "08-wasm-0",
			debt: func(_, ethRaw []byte) []byte { return ethRaw },
			ack:  func(cosmosRaw, _ []byte) []byte { return cosmosRaw },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := services.New(nil, nil, services.DefaultConfig())
			due, _, observed := ackWatchHooks(svc)
			cosmosRaw, ethRaw := forms(t, tc.src, tc.dst)

			if !due(tc.debt(cosmosRaw, ethRaw)) {
				t.Fatal("recording the owed acknowledgement failed")
			}
			observed(tc.ack(cosmosRaw, ethRaw), services.AckAwaitingHeight)
			if got := svc.OverdueAcks(0); len(got) != 1 || got[0].Stage != services.AckAwaitingHeight {
				t.Fatalf("overdue = %+v, want the debt reported as waiting for its height: the note from the other chain's form of the packet did not match the debt", got)
			}
		})
	}
}

// The reporter names stuck packets, so it must not die unnoticed (#575). Its
// panic cancels the engine and comes back as the engine's error.
func TestStartQueueReporter_APanicCancelsTheEngineAndIsReported(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// A nil Services panics on the reporter's first report.
	panicked := startQueueReporter(ctx, cancel, nil)

	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the reporter panicked and the engine was not cancelled")
	}
	if err := panicked(); !errors.Is(err, workergroup.ErrWorkerPanicked) || !strings.Contains(err.Error(), "queue-reporter") {
		t.Fatalf("err = %v, want the reporter's panic", err)
	}
}

// portFilter is the decode half of allowed_ports (#611): the module hands it
// proto bytes, and it must read the ports out of them the way every adapter
// encodes a packet.
func TestPortFilter(t *testing.T) {
	filter := portFilter(services.New(nil, nil, services.DefaultConfig()))
	encode := func(sourcePort, destPort string) []byte {
		t.Helper()
		pkt := ackTestPacket(1)
		pkt.Payloads = []channeltypesv2.Payload{{SourcePort: sourcePort, DestinationPort: destPort}}
		raw, err := pkt.Marshal()
		if err != nil {
			t.Fatalf("marshal packet: %v", err)
		}
		return raw
	}

	const junk = "0x5fbdb2315678afecb367f032d93f642f64180aa3"

	if err := filter(chain.SendPacket, encode("transfer", "transfer")); err != nil {
		t.Fatalf("filter(recv transfer) = %v, want nil", err)
	}
	if err := filter(chain.SendPacket, encode(junk, "transfer")); err == nil {
		t.Fatal("filter(recv from a permissionless app) = nil, want a refusal")
	}
	// A receive runs the destination app, an acknowledgement or timeout the
	// source app alone.
	if err := filter(chain.SendPacket, encode("transfer", junk)); err == nil {
		t.Fatal("filter(recv aimed at a permissionless app) = nil, want a refusal")
	}
	for _, typ := range []chain.EventType{chain.AckPacket, chain.TimeoutPacket} {
		if err := filter(typ, encode("transfer", junk)); err != nil {
			t.Fatalf("filter(%s of a transfer send) = %v, want nil: it runs only the source app", typ, err)
		}
		if err := filter(typ, encode(junk, "transfer")); err == nil {
			t.Fatalf("filter(%s owed to a permissionless app) = nil, want a refusal", typ)
		}
	}
	if err := filter(chain.SendPacket, []byte{0xff, 0xff}); !errors.Is(err, relay.ErrUndecodable) {
		t.Fatalf("filter(garbage) = %v, want relay.ErrUndecodable: the module must not offer it to the track hook", err)
	}
}

// sourcePortCheck is what the L2 enumeration backstop uses to recognise a send
// it will never relay. It judges the source port alone: a transfer send aimed
// at a refused port is still the transfer app's, tracked for its refund.
func TestSourcePortCheck(t *testing.T) {
	check := sourcePortCheck(services.New(nil, nil, services.DefaultConfig()))
	encode := func(sourcePort, destPort string) []byte {
		t.Helper()
		pkt := ackTestPacket(1)
		pkt.Payloads = []channeltypesv2.Payload{{SourcePort: sourcePort, DestinationPort: destPort}}
		raw, err := pkt.Marshal()
		if err != nil {
			t.Fatalf("marshal packet: %v", err)
		}
		return raw
	}
	const junk = "0x5fbdb2315678afecb367f032d93f642f64180aa3"
	if err := check(encode("transfer", junk)); err != nil {
		t.Fatalf("check(transfer -> junk) = %v, want nil", err)
	}
	if err := check(encode(junk, "transfer")); err == nil {
		t.Fatal("check(junk -> transfer) = nil, want a refusal")
	}
}
