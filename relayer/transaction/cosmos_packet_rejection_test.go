package transaction

import (
	"context"
	"errors"
	"testing"

	errorsmod "cosmossdk.io/errors"
	abci "github.com/cometbft/cometbft/abci/types"
	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	errortypes "github.com/cosmos/cosmos-sdk/types/errors"
	channeltypesv2 "github.com/cosmos/ibc-go/v10/modules/core/04-channel/v2/types"
	host "github.com/cosmos/ibc-go/v10/modules/core/24-host"

	"relayer/services"
)

// poisonRecvPacket is a receive of a packet any app on the source chain can
// send: ICS26Router.sendPacket checks neither the version nor the destination
// port (#606 P1-4).
func poisonRecvPacket() sdk.Msg {
	return &channeltypesv2.MsgRecvPacket{
		Packet: channeltypesv2.Packet{
			Sequence: 1, SourceClient: "client-0", DestinationClient: "08-wasm-0", TimeoutTimestamp: 1,
			Payloads: []channeltypesv2.Payload{{
				SourcePort: "0xapp", DestinationPort: "not-a-port", Version: "", Encoding: "application/json", Value: []byte{1},
			}},
		},
		ProofCommitment: []byte{1},
	}
}

// TestCosmosPacketRejectionIsPermanentAtCheckTx pins which CheckTx refusals of
// a packet are the packet's own. Transient, they re-queued the packet every
// flush, and a packet whose Simulate failed is broadcast alone and meets them
// here: it was never dropped and came back into every batch (#606 P1-4).
func TestCosmosPacketRejectionIsPermanentAtCheckTx(t *testing.T) {
	packet := []sdk.Msg{poisonRecvPacket()}
	// Every packet message kind the relayer sends to Cosmos, each alone and each
	// behind a client update the way a folded transaction carries it.
	pkt := poisonRecvPacket().(*channeltypesv2.MsgRecvPacket).Packet
	carriers := map[string][]sdk.Msg{
		"recv":          packet,
		"ack":           {&channeltypesv2.MsgAcknowledgement{Packet: pkt}},
		"timeout":       {&channeltypesv2.MsgTimeout{Packet: pkt}},
		"update + recv": {cosmosOOGTestMessage(), poisonRecvPacket()},
	}

	// The codes come from the registrations, not restated, so an upstream
	// renumbering fails here instead of silently reclassifying.
	for _, registered := range []*errorsmod.Error{
		channeltypesv2.ErrInvalidPacket,
		channeltypesv2.ErrInvalidPayload,
		channeltypesv2.ErrInvalidAcknowledgement,
		channeltypesv2.ErrTimeoutElapsed,
		host.ErrInvalidID,
		errorsmod.ErrPanic,
	} {
		codespace, code := registered.Codespace(), registered.ABCICode()
		t.Run(registered.Error(), func(t *testing.T) {
			for kind, msgs := range carriers {
				if err := newCosmosCheckTxFailure(msgs, code, codespace, registered.Error(), nil); !errors.Is(err, services.ErrPermanentRelayFailure) {
					t.Fatalf("%s/%d refusing a %s transaction must be permanent, got %v", codespace, code, kind, err)
				}
			}
			// A client update sent alone keeps its classification.
			if err := newCosmosCheckTxFailure([]sdk.Msg{cosmosOOGTestMessage()}, code, codespace, registered.Error(), nil); errors.Is(err, services.ErrPermanentRelayFailure) {
				t.Fatalf("%s/%d refusing a lone client update must not become permanent, got %v", codespace, code, err)
			}
		})
	}

	// Refusals about the signer, the fee or the mempool pass with time, a
	// timeout sent early is the timeout scanner's to retry, and a missing
	// commitment can mean the packet settled or was never sent: none of them is
	// the packet's own.
	for _, registered := range []*errorsmod.Error{
		errortypes.ErrWrongSequence,
		errortypes.ErrInsufficientFee,
		errortypes.ErrMempoolIsFull,
		errortypes.ErrInsufficientFunds,
		channeltypesv2.ErrTimeoutNotReached,
		channeltypesv2.ErrPacketCommitmentNotFound,
	} {
		codespace, code := registered.Codespace(), registered.ABCICode()
		if err := newCosmosCheckTxFailure(packet, code, codespace, registered.Error(), nil); errors.Is(err, services.ErrPermanentRelayFailure) {
			t.Fatalf("%s/%d must stay transient, got %v", codespace, code, err)
		}
	}

	// The classifications that were already there are untouched.
	if err := newCosmosCheckTxFailure(packet, 29, "client", "client state is not active", nil); !errors.Is(err, services.ErrClientNotActive) || errors.Is(err, services.ErrPermanentRelayFailure) {
		t.Fatalf("an inactive client must stay ErrClientNotActive, got %v", err)
	}
	if err := newCosmosCheckTxFailure(packet, 22, "channel", "redundant tx", nil); !errors.Is(err, services.ErrPermanentRelayFailure) {
		t.Fatalf("a redundant tx must stay permanent, got %v", err)
	}
	var failure *services.CosmosTxFailure
	if err := newCosmosCheckTxFailure(packet, 3, "channelv2", "payload version cannot be empty", nil); !errors.As(err, &failure) ||
		failure.Stage != "CheckTx" || failure.Codespace != "channelv2" || failure.Code != 3 {
		t.Fatalf("the ABCI metadata must be kept, got %v", err)
	}
}

// The path a poison packet takes once the relay module isolates it: alone, its
// Simulate refused, broadcast on fallback gas, refused again at CheckTx.
func TestCosmosLonePacketRefusedAtCheckTxIsPermanent(t *testing.T) {
	configureCosmosOOGTest(t)
	mock := &cosmosOOGRPC{
		t: t,
		simulation: &abci.ResponseQuery{
			Code: errortypes.ErrUnknownRequest.ABCICode(), Codespace: errortypes.ErrUnknownRequest.Codespace(),
			Log: "payload version cannot be empty: invalid payload: unknown request",
		},
		checkTx: &coretypes.ResultBroadcastTx{
			Code: channeltypesv2.ErrInvalidPayload.ABCICode(), Codespace: channeltypesv2.ErrInvalidPayload.Codespace(),
			Log: "invalid Payload: payload version cannot be empty: invalid payload",
		},
	}
	endpoint := newCosmosOOGEndpoint(t, mock)

	_, succ, err := (&Handler{}).sendCosmosTxBatchWithSplitting(
		context.Background(), endpoint, []sdk.Msg{poisonRecvPacket()}, 7, 10, true,
	)
	if !errors.Is(err, services.ErrPermanentRelayFailure) {
		t.Fatalf("a packet refused alone at CheckTx must be permanent, got %v", err)
	}
	if succ != 0 || mock.broadcasts != 1 {
		t.Fatalf("want one refused broadcast and nothing committed, got succ=%d broadcasts=%d", succ, mock.broadcasts)
	}
}
