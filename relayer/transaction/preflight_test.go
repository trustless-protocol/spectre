package transaction

import (
	"bytes"
	"errors"
	"math/big"
	"strings"
	"testing"

	contractICS26Router "relayer/bindings/ICS26Router"
	spectreContract "relayer/bindings/SpectreClient"
	"relayer/rpcmock"
	services "relayer/services"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

// revertDataHex is revert data for a custom error with no arguments.
func revertDataHex(signature string) string {
	selector := errorSelector(signature)
	return hexutil.Encode(selector[:])
}

// A packet transaction that reverts used to be discovered from its receipt, after
// its gas was paid, and the flush backstop offered the same packet again every
// pass (#575 M2). The eth_call before the broadcast is what makes a poison packet
// cost nothing.
func TestPreflightRefusesARevertingPacket(t *testing.T) {
	t.Run("single packet", func(t *testing.T) {
		node := rpcmock.NewEVMNode(t)
		node.MineEverything(rpcmock.RawReceipt{Status: 0, GasUsed: 16_000_000, BlockNumber: 100})
		node.FailCallWith(3, "execution reverted", revertDataHex("AppCallbackReverted()"))
		h, _ := testHandler(t)

		err := h.SendEthTx(testCtx(t), testEndpoint(t, node), "client-0", recvPacketMsg())
		if !errors.Is(err, services.ErrPermanentRelayFailure) {
			t.Fatalf("err = %v, want a permanent relay failure so the module drops the packet", err)
		}
		if sent := node.SentRawTxs(); len(sent) != 0 {
			t.Fatalf("broadcast %d transaction(s) for a packet the simulation showed reverting, want 0", len(sent))
		}
	})

	t.Run("multicall", func(t *testing.T) {
		node := rpcmock.NewEVMNode(t)
		node.MineEverything(rpcmock.RawReceipt{Status: 0, GasUsed: 16_000_000, BlockNumber: 100})
		node.FailCallWith(3, "execution reverted", revertDataHex("AppCallbackReverted()"))
		h, _ := testHandler(t)

		msgs := []any{recvPacketMsg(), recvPacketMsg()}
		err := h.SendEthTxBatch(testCtx(t), testEndpoint(t, node), "client-0", msgs)
		if !errors.Is(err, services.ErrPermanentRelayFailure) {
			t.Fatalf("err = %v, want a permanent relay failure so the module isolates the packets", err)
		}
		if !strings.Contains(err.Error(), "multicall labels=") {
			t.Fatalf("err = %v, want it to name the multicall's inner calls", err)
		}
		if sent := node.SentRawTxs(); len(sent) != 0 {
			t.Fatalf("broadcast %d transaction(s), want 0", len(sent))
		}
	})
}

// A refund the escrow's rate limit refuses reverts the whole acknowledgement or
// timeout (#613 12.3). The simulation must stop it before any gas is paid, name the
// escrow's error, and report it permanent: the module then isolates the packet from
// its batch-mates, and the drop ledger retries it with backoff for as long as it stays
// outstanding, which is what lets it through once the escrow's usage has decayed. A
// transient class would instead re-queue the whole batch, and every flush would
// rebuild the client update for packets that are refused again.
func TestPreflightRefusesARefundTheRateLimitHolds(t *testing.T) {
	for _, tc := range []struct {
		name string
		msg  any
	}{
		{"error acknowledgement", contractICS26Router.IICS26RouterMsgsMsgAckPacket{
			Packet: samplePacket(), Acknowledgement: []byte{0x47}, MembershipMsg: []byte{0xaa},
		}},
		{"timeout", contractICS26Router.IICS26RouterMsgsMsgTimeoutPacket{
			Packet: samplePacket(), NonMembershipMsg: []byte{0xaa},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := rpcmock.NewEVMNode(t)
			node.MineEverything(rpcmock.RawReceipt{Status: 0, GasUsed: 900_000, BlockNumber: 100})
			node.FailCallWith(3, "execution reverted", rateLimitExceededRevert)
			h, _ := testHandler(t)

			err := h.SendEthTx(testCtx(t), testEndpoint(t, node), "client-0", tc.msg)
			if !errors.Is(err, services.ErrPermanentRelayFailure) {
				t.Fatalf("err = %v, want a permanent relay failure so the module isolates the packet", err)
			}
			if errors.Is(err, services.ErrClientNotActive) || errors.Is(err, services.ErrValidatorCacheRace) {
				t.Fatalf("err = %v: a rate-limit refusal says nothing about the client", err)
			}
			if !strings.Contains(err.Error(), "RateLimitExceeded(1000, 1500)") {
				t.Fatalf("err = %v, want it to name the escrow's refusal", err)
			}
			if sent := node.SentRawTxs(); len(sent) != 0 {
				t.Fatalf("broadcast %d transaction(s) for a refund the simulation showed refused, want 0", len(sent))
			}
		})
	}
}

// The receipt path keeps two reverts apart from a poison packet, because neither
// says anything about the packet. The simulation must classify them the same way,
// or a frozen client would start dropping packets.
func TestPreflightKeepsTheReceiptPathErrorClasses(t *testing.T) {
	cases := []struct {
		name string
		data string
		want error
	}{
		{"validator cache race", revertDataHex("ValidatorSetCacheMiss(bytes32)") + strings.Repeat("00", 32), services.ErrValidatorCacheRace},
		{"frozen client", revertDataHex("FrozenClientState()"), services.ErrClientNotActive},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			node := rpcmock.NewEVMNode(t)
			node.FailCallWith(3, "execution reverted", tc.data)
			h, _ := testHandler(t)

			err := h.SendEthTx(testCtx(t), testEndpoint(t, node), "client-0", recvPacketMsg())
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if errors.Is(err, services.ErrPermanentRelayFailure) {
				t.Fatalf("err = %v must not be permanent: the packet was not shown to be the cause", err)
			}
			if sent := node.SentRawTxs(); len(sent) != 0 {
				t.Fatalf("broadcast %d transaction(s), want 0", len(sent))
			}
		})
	}
}

// Anything short of a revert is not evidence about the packet. Refusing on it
// would turn an RPC hiccup into a dropped packet, so the send goes ahead exactly
// as it did before the simulation existed.
func TestPreflightSendsWhenTheSimulationIsInconclusive(t *testing.T) {
	t.Run("simulation passes", func(t *testing.T) {
		node := rpcmock.NewEVMNode(t)
		node.MineEverything(rpcmock.RawReceipt{Status: 1, GasUsed: 21_000, BlockNumber: 100})
		h, _ := testHandler(t)

		if err := h.SendEthTx(testCtx(t), testEndpoint(t, node), "client-0", recvPacketMsg()); err != nil {
			t.Fatalf("send: %v", err)
		}
		if sent := node.SentRawTxs(); len(sent) != 1 {
			t.Fatalf("broadcast %d transaction(s), want 1", len(sent))
		}
	})

	t.Run("transport error", func(t *testing.T) {
		node := rpcmock.NewEVMNode(t)
		node.MineEverything(rpcmock.RawReceipt{Status: 1, GasUsed: 21_000, BlockNumber: 100})
		node.FailCall(errors.New("connection reset by peer"))
		h, _ := testHandler(t)

		if err := h.SendEthTx(testCtx(t), testEndpoint(t, node), "client-0", recvPacketMsg()); err != nil {
			t.Fatalf("send: %v", err)
		}
		if sent := node.SentRawTxs(); len(sent) != 1 {
			t.Fatalf("broadcast %d transaction(s), want 1: a transport error is not a revert", len(sent))
		}
	})

	t.Run("bare revert that passes with more gas", func(t *testing.T) {
		// A nested out-of-gas reverts with no data at the transaction's own gas
		// limit and passes with more. That is the gas ladder's case, not a poison
		// packet.
		node := rpcmock.NewEVMNode(t)
		node.SetBlockNumber(50)
		node.MineEverything(rpcmock.RawReceipt{Status: 1, GasUsed: 21_000, BlockNumber: 51})
		node.FailCallAt(50, 1, 3, "execution reverted")
		h, _ := testHandler(t)

		if err := h.SendEthTx(testCtx(t), testEndpoint(t, node), "client-0", recvPacketMsg()); err != nil {
			t.Fatalf("send: %v", err)
		}
		if sent := node.SentRawTxs(); len(sent) != 1 {
			t.Fatalf("broadcast %d transaction(s), want 1", len(sent))
		}
	})

	t.Run("node behind this relayer's last mined block", func(t *testing.T) {
		// A lagging replica has not seen the client update this process just
		// mined, so it reports the packet's proof height as missing. Its revert
		// describes its own staleness.
		node := rpcmock.NewEVMNode(t)
		node.SetBlockNumber(10)
		node.MineEverything(rpcmock.RawReceipt{Status: 1, GasUsed: 21_000, BlockNumber: 100})
		h, _ := testHandler(t)
		endpoint := testEndpoint(t, node)

		if err := h.SendEthTx(testCtx(t), endpoint, "client-0", recvPacketMsg()); err != nil {
			t.Fatalf("first send: %v", err)
		}
		node.FailCallWith(3, "execution reverted", revertDataHex("ConsensusStateNotFound()"))
		if err := h.SendEthTx(testCtx(t), endpoint, "client-0", recvPacketMsg()); err != nil {
			t.Fatalf("second send: %v", err)
		}
		if sent := node.SentRawTxs(); len(sent) != 2 {
			t.Fatalf("broadcast %d transaction(s), want 2", len(sent))
		}
	})
}

// A bare revert that still reverts with more gas is a require() or a revert(),
// not a gas shortage: more gas cannot fix it, so it is refused like any revert.
func TestPreflightRefusesABareRevertThatMoreGasDoesNotFix(t *testing.T) {
	node := rpcmock.NewEVMNode(t)
	node.SetBlockNumber(50)
	node.MineEverything(rpcmock.RawReceipt{Status: 0, GasUsed: 3_000_000, BlockNumber: 51})
	node.FailCallAt(50, 2, 3, "execution reverted")
	h, _ := testHandler(t)

	err := h.SendEthTx(testCtx(t), testEndpoint(t, node), "client-0", recvPacketMsg())
	if !errors.Is(err, services.ErrPermanentRelayFailure) {
		t.Fatalf("err = %v, want a permanent relay failure", err)
	}
	if sent := node.SentRawTxs(); len(sent) != 0 {
		t.Fatalf("broadcast %d transaction(s), want 0", len(sent))
	}
}

// clientUpdateMsg is a client update of the given kind. Its content is not what
// these tests are about: the stub node answers the simulation as it is told to.
func clientUpdateMsg(kind services.ClientUpdateKind) services.CosmosClientUpdateBuildResult {
	msg := services.CosmosClientUpdateBuildResult{Kind: kind, HasMsg: true}
	msg.AppMsg.Time = big.NewInt(1_700_000_000)
	msg.AppMsg.TrustedConsensusState.Timestamp = big.NewInt(1_699_999_000)
	msg.AppMsg.ProposedHeader.SignedHeader.Header.Height = 42
	msg.AppMsg.ProposedHeader.SignedHeader.Header.Time = big.NewInt(1_700_000_000)
	proof := &msg.AppMsg.Proof
	for i := range proof.Proof {
		proof.Proof[i] = big.NewInt(int64(i + 1))
	}
	for i := range proof.Commitments {
		proof.Commitments[i] = big.NewInt(int64(i + 11))
	}
	for i := range proof.CommitmentPok {
		proof.CommitmentPok[i] = big.NewInt(int64(i + 21))
	}
	return msg
}

// routerManagedEndpoint is testEndpoint with ICS26Router as the proof
// submitter, the deployment where a client update is a router call.
func routerManagedEndpoint(t *testing.T, node *rpcmock.EVMNode) services.EVMEndpoint {
	t.Helper()
	endpoint := testEndpoint(t, node)
	endpoint.Contracts.RoleManager = endpoint.Contracts.Router
	return endpoint
}

// clientUpdateCases is every shape a client update is sent in: both kinds, to
// the router or straight to SpectreClient.
func clientUpdateCases(t *testing.T) []struct {
	name     string
	msg      services.CosmosClientUpdateBuildResult
	endpoint func(*testing.T, *rpcmock.EVMNode) services.EVMEndpoint
} {
	t.Helper()
	return []struct {
		name     string
		msg      services.CosmosClientUpdateBuildResult
		endpoint func(*testing.T, *rpcmock.EVMNode) services.EVMEndpoint
	}{
		{"updateApplicationState via the router", clientUpdateMsg(services.ApplicationUpdate), routerManagedEndpoint},
		{"updateConsensusState via the router", clientUpdateMsg(services.ConsensusUpdate), routerManagedEndpoint},
		{"updateApplicationState to SpectreClient", clientUpdateMsg(services.ApplicationUpdate), testEndpoint},
		{"updateConsensusState to SpectreClient", clientUpdateMsg(services.ConsensusUpdate), testEndpoint},
	}
}

// #606 P1-2: a client update was the one EVM transaction never simulated. A
// proof the chain rejects -- keys from another setup, a wrong verifier, a
// hostile prover -- was broadcast and paid for, and the relay sent the update
// alone again on every flush.
func TestPreflightRefusesARevertingClientUpdate(t *testing.T) {
	for _, tc := range clientUpdateCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			node := rpcmock.NewEVMNode(t)
			node.MineEverything(rpcmock.RawReceipt{Status: 0, GasUsed: 900_000, BlockNumber: 100})
			node.FailCallWith(3, "execution reverted", revertDataHex("ProofVerificationFailed()"))
			h, _ := testHandler(t)

			err := h.SendEthTx(testCtx(t), tc.endpoint(t, node), "client-0", tc.msg)
			if !errors.Is(err, services.ErrPermanentRelayFailure) {
				t.Fatalf("err = %v, want a permanent relay failure", err)
			}
			if !strings.Contains(err.Error(), "ProofVerificationFailed") || !strings.Contains(err.Error(), "no gas spent") {
				t.Fatalf("err = %v, want it to name the revert and say nothing was spent", err)
			}
			if sent := node.SentRawTxs(); len(sent) != 0 {
				t.Fatalf("broadcast %d transaction(s) for an update the simulation showed reverting, want 0", len(sent))
			}
		})
	}
}

// What is simulated must be what is sent: the same contract and the same
// calldata, or the simulation answers for a different transaction.
func TestPreflightSimulatesTheClientUpdateItSends(t *testing.T) {
	for _, tc := range clientUpdateCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			node := rpcmock.NewEVMNode(t)
			node.MineEverything(rpcmock.RawReceipt{Status: 1, GasUsed: 900_000, BlockNumber: 100})
			h, _ := testHandler(t)

			if err := h.SendEthTx(testCtx(t), tc.endpoint(t, node), "client-0", tc.msg); err != nil {
				t.Fatalf("send: %v", err)
			}
			sent := node.SentRawTxs()
			calls := node.EthCalls()
			if len(sent) != 1 || len(calls) != 1 {
				t.Fatalf("want one simulation then one broadcast, got %d eth_call(s) and %d transaction(s)", len(calls), len(sent))
			}
			var tx types.Transaction
			if err := tx.UnmarshalBinary(common.FromHex(sent[0])); err != nil {
				t.Fatalf("decode the broadcast transaction: %v", err)
			}
			if tx.To() == nil || *tx.To() != calls[0].To {
				t.Fatalf("simulated a call to %s, sent one to %v", calls[0].To, tx.To())
			}
			if !bytes.Equal(tx.Data(), calls[0].Data) {
				t.Fatalf("simulated calldata differs from the calldata sent:\n simulated %x\n sent      %x", calls[0].Data, tx.Data())
			}
		})
	}
}

// A frozen client and a validator-cache race keep their own classes for an
// update too: neither is the update's fault.
func TestPreflightKeepsTheReceiptPathErrorClassesForAClientUpdate(t *testing.T) {
	cases := []struct {
		name string
		data string
		want error
	}{
		{"validator cache race", revertDataHex("ValidatorSetCacheMiss(bytes32)") + strings.Repeat("00", 32), services.ErrValidatorCacheRace},
		{"frozen client", revertDataHex("FrozenClientState()"), services.ErrClientNotActive},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			node := rpcmock.NewEVMNode(t)
			node.FailCallWith(3, "execution reverted", tc.data)
			h, _ := testHandler(t)

			err := h.SendEthTx(testCtx(t), routerManagedEndpoint(t, node), "client-0", clientUpdateMsg(services.ApplicationUpdate))
			if !errors.Is(err, tc.want) || errors.Is(err, services.ErrPermanentRelayFailure) {
				t.Fatalf("err = %v, want %v and not a permanent failure", err, tc.want)
			}
			if sent := node.SentRawTxs(); len(sent) != 0 {
				t.Fatalf("broadcast %d transaction(s), want 0", len(sent))
			}
		})
	}
}

// An update overtaken by another one -- the periodic rotation runs outside the
// relay module's update lock -- is a race the next pass rebuilds past, not a
// refusal. The selector is trusted only for an update sent on its own: anything
// carrying a packet reaches an application callback, which can revert with the
// same four bytes and would otherwise turn a poison packet into a transient
// failure that is never isolated.
func TestPreflightTrustsNonMonotonicHeightOnlyForALoneUpdate(t *testing.T) {
	overtaken := revertDataHex("NonMonotonicHeightUpdate(uint64,uint64)") + strings.Repeat("00", 31) + "64" + strings.Repeat("00", 31) + "5a"

	t.Run("lone client update", func(t *testing.T) {
		node := rpcmock.NewEVMNode(t)
		node.FailCallWith(3, "execution reverted", overtaken)
		h, _ := testHandler(t)

		err := h.SendEthTx(testCtx(t), routerManagedEndpoint(t, node), "client-0", clientUpdateMsg(services.ApplicationUpdate))
		if !errors.Is(err, services.ErrClientAdvanced) || errors.Is(err, services.ErrPermanentRelayFailure) {
			t.Fatalf("err = %v, want ErrClientAdvanced and not a permanent failure", err)
		}
		if sent := node.SentRawTxs(); len(sent) != 0 {
			t.Fatalf("broadcast %d transaction(s), want 0", len(sent))
		}
	})

	t.Run("lone packet", func(t *testing.T) {
		node := rpcmock.NewEVMNode(t)
		node.FailCallWith(3, "execution reverted", overtaken)
		h, _ := testHandler(t)

		err := h.SendEthTx(testCtx(t), testEndpoint(t, node), "client-0", recvPacketMsg())
		if !errors.Is(err, services.ErrPermanentRelayFailure) || errors.Is(err, services.ErrClientAdvanced) {
			t.Fatalf("err = %v, want a permanent failure: a packet's selector is not trusted", err)
		}
	})

	t.Run("multicall", func(t *testing.T) {
		node := rpcmock.NewEVMNode(t)
		node.FailCallWith(3, "execution reverted", overtaken)
		h, _ := testHandler(t)

		err := h.SendEthTxBatch(testCtx(t), routerManagedEndpoint(t, node), "client-0",
			[]any{clientUpdateMsg(services.ApplicationUpdate), recvPacketMsg()})
		if !errors.Is(err, services.ErrPermanentRelayFailure) || errors.Is(err, services.ErrClientAdvanced) {
			t.Fatalf("err = %v, want a permanent failure: a multicall carries packets", err)
		}
	})
}

// #613 9.3: a lone client update can also lose the race after its pre-flight,
// when another relayer's update is mined first. The mined revert is read like
// the pre-flight's: for a lone update only, known by the call the transaction
// made, because the receipt path sees nothing else.
func TestIsLoneClientUpdateCall(t *testing.T) {
	overtaken := revertDataHex("NonMonotonicHeightUpdate(uint64,uint64)") + strings.Repeat("00", 31) + "64" + strings.Repeat("00", 31) + "5a"

	// The selectors are written out by hand; what SendEthTx sends is the
	// reference, so a renamed method or a changed parameter list fails here.
	t.Run("every call that sends an update alone", func(t *testing.T) {
		for _, tc := range clientUpdateCases(t) {
			node := rpcmock.NewEVMNode(t)
			_, input, _, ok, err := ethCallInput(tc.endpoint(t, node), "client-0", tc.msg)
			if err != nil || !ok {
				t.Fatalf("%s: ok=%v err=%v", tc.name, ok, err)
			}
			if !isLoneClientUpdateCall(input) {
				t.Fatalf("%s: calldata %x is not read as a lone client update", tc.name, input[:4])
			}
		}
	})

	t.Run("no other call", func(t *testing.T) {
		node := rpcmock.NewEVMNode(t)
		_, recv, _, _, err := ethCallInput(testEndpoint(t, node), "client-0", recvPacketMsg())
		if err != nil {
			t.Fatalf("recvPacket input: %v", err)
		}
		for name, data := range map[string][]byte{
			"recvPacket": recv,
			"multicall":  common.FromHex(routerSelector(t, "multicall")),
			"short":      {0x01, 0x02},
			"empty":      nil,
		} {
			if isLoneClientUpdateCall(data) {
				t.Errorf("%s is read as a lone client update", name)
			}
		}
	})

	for _, tc := range clientUpdateCases(t) {
		t.Run("mined "+tc.name, func(t *testing.T) {
			node := rpcmock.NewEVMNode(t)
			node.SetBlockNumber(50)
			node.MineEverything(rpcmock.RawReceipt{Status: 0, GasUsed: 900_000, BlockNumber: 51})
			node.FailCallAtWith(51, 3, 3, "execution reverted", overtaken)
			h, _ := testHandler(t)

			err := h.SendEthTx(testCtx(t), tc.endpoint(t, node), "client-0", tc.msg)
			if !errors.Is(err, services.ErrClientAdvanced) || errors.Is(err, services.ErrPermanentRelayFailure) {
				t.Fatalf("err = %v, want ErrClientAdvanced and not a permanent failure", err)
			}
			if !strings.Contains(err.Error(), "NonMonotonicHeightUpdate") {
				t.Fatalf("err = %v, want it to name NonMonotonicHeightUpdate", err)
			}
			if sent := node.SentRawTxs(); len(sent) != 1 {
				t.Fatalf("broadcast %d transaction(s), want 1: the pre-flight passed before the race was lost", len(sent))
			}
		})
	}

	t.Run("mined multicall", func(t *testing.T) {
		node := rpcmock.NewEVMNode(t)
		node.SetBlockNumber(50)
		node.MineEverything(rpcmock.RawReceipt{Status: 0, GasUsed: 900_000, BlockNumber: 51})
		node.FailCallAtWith(51, 3, 3, "execution reverted", overtaken)
		h, _ := testHandler(t)

		err := h.SendEthTxBatch(testCtx(t), routerManagedEndpoint(t, node), "client-0",
			[]any{clientUpdateMsg(services.ApplicationUpdate), recvPacketMsg()})
		if !errors.Is(err, services.ErrPermanentRelayFailure) || errors.Is(err, services.ErrClientAdvanced) {
			t.Fatalf("err = %v, want a permanent failure: a multicall carries packets", err)
		}
	})

	t.Run("mined lone packet", func(t *testing.T) {
		node := rpcmock.NewEVMNode(t)
		node.SetBlockNumber(50)
		node.MineEverything(rpcmock.RawReceipt{Status: 0, GasUsed: 300_000, BlockNumber: 51})
		node.FailCallAtWith(51, 3, 3, "execution reverted", overtaken)
		h, _ := testHandler(t)

		err := h.SendEthTx(testCtx(t), testEndpoint(t, node), "client-0", recvPacketMsg())
		if !errors.Is(err, services.ErrPermanentRelayFailure) || errors.Is(err, services.ErrClientAdvanced) {
			t.Fatalf("err = %v, want a permanent failure: a packet's selector is not trusted", err)
		}
	})
}

// A direct light-client call is still not simulated.
func TestEthCallInputLeavesOutDirectLightClientCalls(t *testing.T) {
	node := rpcmock.NewEVMNode(t)
	if _, _, _, ok, err := ethCallInput(testEndpoint(t, node), "client-0", spectreContract.ILightClientMsgsMsgVerifyMembership{}); ok || err != nil {
		t.Fatalf("verifyMembership: ok=%v err=%v, want it left out of the simulation", ok, err)
	}
	to, input, label, ok, err := ethCallInput(testEndpoint(t, node), "client-0", recvPacketMsg())
	if err != nil || !ok {
		t.Fatalf("recvPacket: ok=%v err=%v", ok, err)
	}
	if to != *testEndpoint(t, node).RouterContract() {
		t.Fatalf("recvPacket simulated against %s, want the router", to)
	}
	if !strings.HasPrefix(hexutil.Encode(input), "0x"+routerSelector(t, "recvPacket")) {
		t.Fatalf("input does not start with the recvPacket selector: %x", input[:4])
	}
	if !strings.HasPrefix(label, "recvPacket seq=") {
		t.Fatalf("label = %q", label)
	}
}

func TestPreflightProbeGas(t *testing.T) {
	cases := []struct {
		name            string
		gas, blockLimit uint64
		want            uint64
	}{
		{"multiplied", 1_000_000, 0, 8_000_000},
		{"clamped to the block limit", 16_000_000, 30_000_000, 30_000_000},
		{"overflow saturates", ^uint64(0) / 2, 0, ^uint64(0)},
		{"already at the block limit", 30_000_000, 30_000_000, 30_000_000},
	}
	for _, tc := range cases {
		if got := preflightProbeGas(tc.gas, tc.blockLimit); got != tc.want {
			t.Errorf("%s: preflightProbeGas(%d, %d) = %d, want %d", tc.name, tc.gas, tc.blockLimit, got, tc.want)
		}
	}
}

// L12: blockNumber is optional in a receipt. The line that logged a confirmed
// transaction dereferenced it, so a node omitting it crashed the relayer after
// the transaction had already succeeded.
func TestSendEthTx_ReceiptWithoutABlockNumber(t *testing.T) {
	t.Run("single message", func(t *testing.T) {
		node := rpcmock.NewEVMNode(t)
		node.MineEverything(rpcmock.RawReceipt{Status: 1, GasUsed: 21_000, OmitBlockNumber: true})
		h, _ := testHandler(t)

		if err := h.SendEthTx(testCtx(t), testEndpoint(t, node), "client-0", recvPacketMsg()); err != nil {
			t.Fatalf("send: %v", err)
		}
		if sent := node.SentRawTxs(); len(sent) != 1 {
			t.Fatalf("broadcast %d transaction(s), want 1", len(sent))
		}
	})

	t.Run("multicall", func(t *testing.T) {
		node := rpcmock.NewEVMNode(t)
		node.MineEverything(rpcmock.RawReceipt{Status: 1, GasUsed: 50_000, OmitBlockNumber: true})
		h, _ := testHandler(t)

		if err := h.SendEthTxBatch(testCtx(t), testEndpoint(t, node), "client-0", []any{recvPacketMsg(), recvPacketMsg()}); err != nil {
			t.Fatalf("send: %v", err)
		}
	})
}

func TestReceiptBlock(t *testing.T) {
	if got := receiptBlock(nil); got != "unknown" {
		t.Errorf("receiptBlock(nil) = %q", got)
	}
	if got := receiptBlock(&types.Receipt{}); got != "unknown" {
		t.Errorf("receipt without a block number = %q, want unknown", got)
	}
	if got := receiptBlock(&types.Receipt{BlockNumber: big.NewInt(1234)}); got != "1234" {
		t.Errorf("receiptBlock = %q, want 1234", got)
	}
}

// #613 9.1: a paused ICS26Router refuses a receive with EnforcedPause(). The
// packet is not dead -- it lands after the unpause -- so the refusal keeps its own
// class, in the pre-flight and in a mined receipt, and the relay module decides.
// The router does not pause client updates, so a lone update keeps the generic
// class: the four bytes cannot be the router's there.
func TestPausedRouterRefusalIsNotPermanent(t *testing.T) {
	paused := revertDataHex("EnforcedPause()")

	t.Run("pre-flight of a receive", func(t *testing.T) {
		node := rpcmock.NewEVMNode(t)
		node.FailCallWith(3, "execution reverted", paused)
		h, _ := testHandler(t)

		err := h.SendEthTx(testCtx(t), testEndpoint(t, node), "client-0", recvPacketMsg())
		if !errors.Is(err, services.ErrRouterPaused) || errors.Is(err, services.ErrPermanentRelayFailure) {
			t.Fatalf("err = %v, want ErrRouterPaused and not a permanent failure", err)
		}
		if sent := node.SentRawTxs(); len(sent) != 0 {
			t.Fatalf("broadcast %d transaction(s), want 0", len(sent))
		}
	})

	t.Run("pre-flight of a multicall", func(t *testing.T) {
		node := rpcmock.NewEVMNode(t)
		node.FailCallWith(3, "execution reverted", paused)
		h, _ := testHandler(t)

		err := h.SendEthTxBatch(testCtx(t), testEndpoint(t, node), "client-0", []any{recvPacketMsg(), recvPacketMsg()})
		if !errors.Is(err, services.ErrRouterPaused) || errors.Is(err, services.ErrPermanentRelayFailure) {
			t.Fatalf("err = %v, want ErrRouterPaused and not a permanent failure", err)
		}
		if sent := node.SentRawTxs(); len(sent) != 0 {
			t.Fatalf("broadcast %d transaction(s), want 0", len(sent))
		}
	})

	t.Run("receipt of a receive mined after the pause", func(t *testing.T) {
		node := rpcmock.NewEVMNode(t)
		node.SetBlockNumber(50)
		node.MineEverything(rpcmock.RawReceipt{Status: 0, GasUsed: 300_000, BlockNumber: 51})
		node.FailCallAtWith(51, 1, 3, "execution reverted", paused)
		h, _ := testHandler(t)

		err := h.SendEthTx(testCtx(t), testEndpoint(t, node), "client-0", recvPacketMsg())
		if !errors.Is(err, services.ErrRouterPaused) || errors.Is(err, services.ErrPermanentRelayFailure) {
			t.Fatalf("err = %v, want ErrRouterPaused and not a permanent failure", err)
		}
		if !strings.Contains(err.Error(), "EnforcedPause") {
			t.Fatalf("err = %v, want it to name EnforcedPause", err)
		}
		if sent := node.SentRawTxs(); len(sent) != 1 {
			t.Fatalf("broadcast %d transaction(s), want 1: the pre-flight passed before the pause", len(sent))
		}
	})

	t.Run("lone client update", func(t *testing.T) {
		node := rpcmock.NewEVMNode(t)
		node.FailCallWith(3, "execution reverted", paused)
		h, _ := testHandler(t)

		err := h.SendEthTx(testCtx(t), routerManagedEndpoint(t, node), "client-0", clientUpdateMsg(services.ApplicationUpdate))
		if errors.Is(err, services.ErrRouterPaused) || !errors.Is(err, services.ErrPermanentRelayFailure) {
			t.Fatalf("err = %v, want the generic permanent failure: the router does not pause updates", err)
		}
	})
}
