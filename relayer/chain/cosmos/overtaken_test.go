package cosmos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"relayer/chain"
	relayerclient "relayer/client"
	"relayer/rpcmock"
	"relayer/services"

	abci "github.com/cometbft/cometbft/abci/types"
	cmtbytes "github.com/cometbft/cometbft/libs/bytes"
	cmtjson "github.com/cometbft/cometbft/libs/json"
	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	ibcwasmtypes "github.com/cosmos/ibc-go/modules/light-clients/08-wasm/v10/types"
	clienttypes "github.com/cosmos/ibc-go/v10/modules/core/02-client/types"
)

// ethClientErrorsPath is the Ethereum light client's error enum, whose Display
// text the relayer reads back out of the ABCI log.
const ethClientErrorsPath = "../../../programs/cw-ics08-wasm-eth/src/error.rs"

// overtakenLog is the ABCI log of a beacon update the client refused at slot
// 24 after being built on slot 16: the contract's text, wrapped by the SDK
// message router and 08-wasm (ErrWasmContractCallFailed).
const overtakenLog = "failed to execute message; message index: 0: " +
	"trusted slot 16 is not the latest slot 24: wasm contract call failed"

// #613 9.3: on a path two relayers serve, the slower relayer's beacon update is
// refused because the faster one moved the client on. That is a race the next
// pass rebuilds past, so it must be recognised wherever the chain answered it,
// and only there.
func TestOvertakenBeaconUpdate(t *testing.T) {
	failure := func(stage, log string, cause error) *services.CosmosTxFailure {
		return &services.CosmosTxFailure{Stage: stage, Code: 14, Codespace: "08-wasm", Log: log, Err: cause}
	}
	cases := []struct {
		name            string
		err             error
		trusted, latest uint64
		ok              bool
	}{
		{"refused at Simulate", failure(services.CosmosStageSimulation, overtakenLog, nil), 16, 24, true},
		{"refused at CheckTx", failure("CheckTx", overtakenLog, nil), 16, 24, true},
		{"refused at DeliverTx", failure("DeliverTx", overtakenLog, services.ErrPermanentRelayFailure), 16, 24, true},
		{"wrapped on the way", fmt.Errorf("send: %w", failure("DeliverTx", overtakenLog, nil)), 16, 24, true},
		{
			"in a split batch",
			&services.BatchPartialError{SucceededCount: 1, Err: failure("DeliverTx", overtakenLog, nil)},
			16, 24, true,
		},
		// A client below the slot the update trusted did not move past it.
		{
			"client behind the trusted slot",
			failure("DeliverTx", "trusted slot 24 is not the latest slot 16: wasm contract call failed", nil),
			0, 0, false,
		},
		{
			"another refusal",
			failure("DeliverTx", "invalid sync committee signature: wasm contract call failed", nil),
			0, 0, false,
		},
		// The text alone is not the chain's answer, nor is the relayer's own text
		// around one.
		{"not a chain answer", errors.New("trusted slot 16 is not the latest slot 24"), 0, 0, false},
		{
			"only in the relayer's text",
			fmt.Errorf("trusted slot 16 is not the latest slot 24: %w",
				failure("DeliverTx", "invalid sync committee signature: wasm contract call failed", nil)),
			0, 0, false,
		},
		{
			"slot out of range",
			failure("DeliverTx", "trusted slot 1 is not the latest slot 18446744073709551616", nil),
			0, 0, false,
		},
		{"no error", nil, 0, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			trusted, latest, ok := overtakenBeaconUpdate(tc.err)
			if ok != tc.ok || trusted != tc.trusted || latest != tc.latest {
				t.Fatalf("overtakenBeaconUpdate = (%d, %d, %v), want (%d, %d, %v)",
					trusted, latest, ok, tc.trusted, tc.latest, tc.ok)
			}
		})
	}

	// The pattern is a copy of the contract's Display text. Render the text from
	// the contract source, so a reworded error breaks this test, not a relayer
	// that starts holding on every lost race again.
	t.Run("matches the contract's error text", func(t *testing.T) {
		source, err := os.ReadFile(ethClientErrorsPath)
		if err != nil {
			t.Fatalf("read the Ethereum light client's errors: %v", err)
		}
		attr := regexp.MustCompile(`#\[error\("([^"]*)"\)\]\s*TrustedSlotNotLatest\b`).FindSubmatch(source)
		if attr == nil {
			t.Fatalf("no #[error(...)] TrustedSlotNotLatest in %s", ethClientErrorsPath)
		}
		text := strings.NewReplacer("{trusted_slot}", "7", "{latest_slot}", "9").Replace(string(attr[1]))
		trusted, latest, ok := overtakenBeaconUpdate(&services.CosmosTxFailure{Log: text + ": wasm contract call failed"})
		if !ok || trusted != 7 || latest != 9 {
			t.Fatalf("the contract's text %q reads as (%d, %d, %v), want (7, 9, true)", text, trusted, latest, ok)
		}
	})
}

// TestBeaconUpdateTrustedSlot pins what the pre-check reads: the first header's
// trusted slot, and nothing when a header does not carry one.
func TestBeaconUpdateTrustedSlot(t *testing.T) {
	cases := []struct {
		name     string
		payloads [][]byte
		slot     uint64
		known    bool
		err      bool
	}{
		{"the first header's", [][]byte{beaconHeaderBuiltOn(t, "20", 12), beaconHeaderBuiltOn(t, "30", 20)}, 12, true, false},
		{"slot zero is a slot", [][]byte{beaconHeaderBuiltOn(t, "20", 0)}, 0, true, false},
		{"a header that does not say", [][]byte{[]byte(`{"consensus_update":{"signature_slot":"20"}}`)}, 0, false, false},
		{"no header", nil, 0, false, false},
		{"not JSON", [][]byte{[]byte("not-json")}, 0, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			slot, known, err := beaconUpdateTrustedSlot(tc.payloads)
			if (err != nil) != tc.err || slot != tc.slot || known != tc.known {
				t.Fatalf("beaconUpdateTrustedSlot = (%d, %v, %v), want (%d, %v, error %v)",
					slot, known, err, tc.slot, tc.known, tc.err)
			}
		})
	}
}

// updateClientOvertakenSubtests runs inside TestDestination: they pin what
// UpdateClient hands the relay module when another update moved the client past
// its beacon update, before the send and after it.
func updateClientOvertakenSubtests(t *testing.T) {
	// Built on slot 16, the client's slot in ethClientCosmos: the pre-check lets
	// it through, and the chain's answer decides.
	update := chain.ClientUpdate{Height: 456, Payloads: [][]byte{beaconHeaderBuiltOn(t, "20", 16)}}

	// The client is at 16 and the update was built on 12: the chain would refuse
	// it. Nothing is sent, and the catch-up wait, up to five minutes, is skipped.
	t.Run("an update built on a slot the client has left is not sent", func(t *testing.T) {
		handler := &refusingTestTxHandler{err: errors.New("must not be sent")}
		cosmos, node := ethClientCosmos(t, "08-wasm-7")
		d := &Destination{worker: services.NewWorker(handler, nil), cosmos: cosmos, clientID: "08-wasm-7"}
		stale := chain.ClientUpdate{Height: 456, Payloads: [][]byte{beaconHeaderBuiltOn(t, "20", 12)}}

		err := d.UpdateClient(context.Background(), "08-wasm-7", stale)
		if handler.calls != 0 {
			t.Fatalf("submitted %d time(s), want 0: the client already moved past this update", handler.calls)
		}
		if calls := node.Calls("status"); calls != 0 {
			t.Fatalf("waited for catch-up (%d status read(s)) for an update that is not sent", calls)
		}
		if !errors.Is(err, services.ErrClientAdvanced) || errors.Is(err, services.ErrPermanentRelayFailure) {
			t.Fatalf("err = %v, want ErrClientAdvanced and not a permanent failure", err)
		}
		for _, want := range []string{"slot 12", "slot 16", "not sent"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("err = %v, want it to name %q", err, want)
			}
		}
	})

	// Only a client that moved forward is the race. One behind the update, and a
	// header that does not say what it trusts, go to the chain as before.
	for _, tc := range []struct {
		name    string
		payload []byte
	}{
		{"an update built ahead of the client is sent", beaconHeaderBuiltOn(t, "20", 20)},
		{"a header that does not say its trusted slot is sent", []byte(`{"consensus_update":{"signature_slot":"20"}}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refusal := errors.New("refused by the chain")
			handler := &refusingTestTxHandler{err: refusal}
			cosmos, _ := ethClientCosmos(t, "08-wasm-7")
			d := &Destination{worker: services.NewWorker(handler, nil), cosmos: cosmos, clientID: "08-wasm-7"}

			err := d.UpdateClient(context.Background(), "08-wasm-7", chain.ClientUpdate{Height: 456, Payloads: [][]byte{tc.payload}})
			if handler.calls != 1 {
				t.Fatalf("submitted %d time(s), want 1", handler.calls)
			}
			if !errors.Is(err, refusal) || errors.Is(err, services.ErrClientAdvanced) {
				t.Fatalf("err = %v, want the chain's answer and not ErrClientAdvanced", err)
			}
		})
	}

	// An update can still land between the pre-check and the send. The relay
	// module reads ErrClientAdvanced as "rebuild on the next pass" and logs a
	// warning. The permanent class a DeliverTx failure carries would hold the
	// direction behind an ATTENTION line instead, so it must not survive.
	t.Run("an update overtaken after the pre-check is ErrClientAdvanced", func(t *testing.T) {
		for _, stage := range []struct {
			name  string
			cause error
		}{
			{services.CosmosStageSimulation, nil},
			{"CheckTx", nil},
			{"DeliverTx", services.ErrPermanentRelayFailure},
		} {
			t.Run(stage.name, func(t *testing.T) {
				handler := &refusingTestTxHandler{err: &services.CosmosTxFailure{
					Stage: stage.name, Code: 14, Codespace: "08-wasm", Log: overtakenLog, Err: stage.cause,
				}}
				cosmos, _ := ethClientCosmos(t, "08-wasm-7")
				d := &Destination{worker: services.NewWorker(handler, nil), cosmos: cosmos, clientID: "08-wasm-7"}

				err := d.UpdateClient(context.Background(), "08-wasm-7", update)
				if handler.calls != 1 {
					t.Fatalf("submitted %d time(s), want 1", handler.calls)
				}
				if !errors.Is(err, services.ErrClientAdvanced) {
					t.Fatalf("err = %v, want ErrClientAdvanced", err)
				}
				if errors.Is(err, services.ErrPermanentRelayFailure) || chain.IsPermanent(err) ||
					services.IsCosmosSimulationRejection(err) {
					t.Fatalf("err = %v carries a refusal class, which would hold the direction", err)
				}
				for _, want := range []string{"slot 16", "slot 24", "exec block 456"} {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("err = %v, want it to name %q", err, want)
					}
				}
			})
		}
	})

	t.Run("any other refusal keeps its class", func(t *testing.T) {
		handler := &refusingTestTxHandler{err: &services.CosmosTxFailure{
			Stage: "DeliverTx", Code: 14, Codespace: "08-wasm",
			Log: "invalid sync committee signature: wasm contract call failed",
			Err: services.ErrPermanentRelayFailure,
		}}
		cosmos, _ := ethClientCosmos(t, "08-wasm-7")
		d := &Destination{worker: services.NewWorker(handler, nil), cosmos: cosmos, clientID: "08-wasm-7"}

		err := d.UpdateClient(context.Background(), "08-wasm-7", update)
		if !errors.Is(err, services.ErrPermanentRelayFailure) || errors.Is(err, services.ErrClientAdvanced) {
			t.Fatalf("err = %v, want the permanent refusal and not ErrClientAdvanced", err)
		}
	})
}

// refusingTestTxHandler signs as a fixed address and fails every Cosmos send
// with err.
type refusingTestTxHandler struct {
	services.TransactionHandler
	err   error
	calls int
}

func (*refusingTestTxHandler) CosmosSignerAddress() (string, error) { return "cosmos1test", nil }

func (h *refusingTestTxHandler) SendCosmosTxBatch(context.Context, services.CosmosEndpoint, []any) error {
	h.calls++
	return h.err
}

// beaconHeaderBuiltOn is a beacon update header at signatureSlot, built on
// trustedSlot: the client's latest slot when the update was built.
func beaconHeaderBuiltOn(t *testing.T, signatureSlot string, trustedSlot uint64) []byte {
	t.Helper()
	payload, err := json.Marshal(relayerclient.EthereumHeader{
		ConsensusUpdate: relayerclient.LightClientUpdate{
			SignatureSlot: signatureSlot,
			FinalizedHeader: relayerclient.LightClientHeader{
				Beacon: relayerclient.BeaconBlockHeader{Slot: signatureSlot},
			},
		},
		TrustedSlot: trustedSlot,
	})
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	return payload
}

// ethClientCosmos is a Cosmos node that answers the two reads UpdateClient makes
// before it sends: the Ethereum client's state, at slot 16, and a block time far
// enough past the update's signature slot that the catch-up wait passes at once.
func ethClientCosmos(t *testing.T, clientID string) (services.CosmosEndpoint, *rpcmock.CosmosNode) {
	t.Helper()
	state, err := json.Marshal(relayerclient.EthereumClientState{
		LatestSlot: 16, LatestExecutionBlockNumber: 400,
		SlotsPerEpoch: 8, EpochsPerSyncCommitteePeriod: 4,
		SecondsPerSlot: 1, SyncCommitteeSize: 8,
	})
	if err != nil {
		t.Fatal(err)
	}
	wasmState, err := codectypes.NewAnyWithValue(&ibcwasmtypes.ClientState{Data: state})
	if err != nil {
		t.Fatal(err)
	}
	response := clienttypes.QueryClientStateResponse{ClientState: wasmState}
	responseBytes, err := response.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	node := rpcmock.NewCosmosNode(t)
	node.Handle("abci_query", func(params json.RawMessage) (any, error) {
		var query struct {
			Path string            `json:"path"`
			Data cmtbytes.HexBytes `json:"data"`
		}
		if err := cmtjson.Unmarshal(params, &query); err != nil {
			return nil, err
		}
		var req clienttypes.QueryClientStateRequest
		if err := req.Unmarshal(query.Data); err != nil {
			return nil, err
		}
		if query.Path != "/ibc.core.client.v1.Query/ClientState" || req.ClientId != clientID {
			return nil, fmt.Errorf("unexpected client query: path=%q client=%q", query.Path, req.ClientId)
		}
		return &coretypes.ResultABCIQuery{Response: abci.ResponseQuery{Value: responseBytes}}, nil
	})
	node.Handle("status", func(json.RawMessage) (any, error) {
		return &coretypes.ResultStatus{SyncInfo: coretypes.SyncInfo{LatestBlockTime: time.Unix(1000, 0)}}, nil
	})
	return services.CosmosEndpoint{Client: node.Client(t)}, node
}
