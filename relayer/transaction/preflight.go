// Pre-flight simulation of an EVM packet or client-update transaction.
//
// The Cosmos half Simulates before it broadcasts (sendCosmosTxBatchAtHeadroom).
// The EVM half did not: a packet transaction that reverts was only discovered
// from its receipt, after its gas was paid, and the flush backstop then offered
// the same packet again on every pass (#575 M2). This file is the EVM mirror of
// that simulation.
//
// A client update sent on its own was left out of it, and was the one EVM
// transaction broadcast unsimulated (#606 P1-2). A proof the chain rejects -- a
// prover loaded with keys from another setup, a verifier the bucket registry
// does not match, a hostile prover -- then cost a paid revert, and the relay
// sent the update alone again on every flush. The eth_call runs the same
// on-chain verifier, so it is also the relayer's only check of a proof before
// it is sent.
package transaction

import (
	"context"
	"fmt"
	"log"
	"math/big"
	"math/bits"
	"strings"

	contractICS26Router "relayer/bindings/ICS26Router"
	spectreContract "relayer/bindings/SpectreClient"
	relayerclient "relayer/client"
	services "relayer/services"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
)

// ethCallInput ABI-encodes msg as the call SendEthTx is about to make, and
// returns the contract it goes to. ok is false for a direct light-client call
// (verifyMembership, verifyNonMembership): those are not simulated.
//
// A client update goes to ICS26Router when the router submits proofs, and to
// SpectreClient itself otherwise, exactly as SendEthTx sends it.
func ethCallInput(endpoint services.EVMEndpoint, cosmosClientID string, msg any) (to common.Address, input []byte, label string, ok bool, err error) {
	var (
		method string
		args   []any
	)
	contract := contractICS26Router.ContractICS26RouterMetaData
	to = *endpoint.RouterContract()
	switch m := msg.(type) {
	case contractICS26Router.IICS26RouterMsgsMsgRecvPacket:
		method, label, args = "recvPacket", fmt.Sprintf("recvPacket seq=%d", m.Packet.Sequence), []any{m}
	case contractICS26Router.IICS26RouterMsgsMsgAckPacket:
		method, label, args = "ackPacket", fmt.Sprintf("ackPacket seq=%d", m.Packet.Sequence), []any{m}
	case contractICS26Router.IICS26RouterMsgsMsgTimeoutPacket:
		method, label, args = "timeoutPacket", fmt.Sprintf("timeoutPacket seq=%d", m.Packet.Sequence), []any{m}
	case services.CosmosClientUpdateBuildResult:
		var data []byte
		method, data, err = encodeClientUpdate(m)
		if err != nil {
			return common.Address{}, nil, "", false, err
		}
		label = method
		if endpoint.RouterManagesProofSubmission() {
			args = []any{cosmosClientID, data}
		} else {
			contract = spectreContract.ContractSpectreClientMetaData
			to = *endpoint.SpectreClientContract()
			args = []any{data}
		}
	default:
		return common.Address{}, nil, "", false, nil
	}
	parsedABI, err := contract.GetAbi()
	if err != nil {
		return common.Address{}, nil, "", false, fmt.Errorf("[SendEthTx] failed to load ABI for %s: %w", label, err)
	}
	input, err = parsedABI.Pack(method, args...)
	if err != nil {
		return common.Address{}, nil, "", false, fmt.Errorf("[SendEthTx] pack %s: %w", label, err)
	}
	return to, input, label, true, nil
}

// encodeClientUpdate returns the light-client method a client update calls and
// its encoded message, the bytes SendEthTx passes to that method.
func encodeClientUpdate(msg services.CosmosClientUpdateBuildResult) (method string, data []byte, err error) {
	if msg.Kind == services.ConsensusUpdate {
		data, err = relayerclient.EncodeUpdateConsensusStateMsg(msg.AppMsg, msg.NewValSet)
		if err != nil {
			return "", nil, fmt.Errorf("failed to encode updateConsensusState msg: %w", err)
		}
		return "updateConsensusState", data, nil
	}
	data, err = relayerclient.EncodeUpdateApplicationStateMsg(msg.AppMsg)
	if err != nil {
		return "", nil, fmt.Errorf("failed to encode updateApplicationState msg: %w", err)
	}
	return "updateApplicationState", data, nil
}

// noteMinedBlock records the highest block one of this process's transactions was
// mined in, per endpoint. preflightEthCall will not trust a node that is behind it.
func (h *Handler) noteMinedBlock(client *ethclient.Client, block *big.Int) {
	if client == nil || block == nil || !block.IsUint64() {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.minedBlocks == nil {
		h.minedBlocks = make(map[*ethclient.Client]uint64)
	}
	if n := block.Uint64(); n > h.minedBlocks[client] {
		h.minedBlocks[client] = n
	}
}

func (h *Handler) minedBlockFloor(client *ethclient.Client) uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.minedBlocks[client]
}

// preflightEthCall executes a packet or client-update transaction as an
// eth_call at the node's head and returns an error when it would revert, so the
// caller does not broadcast it. No gas is spent and no nonce is taken.
//
// It returns the same error classes the receipt path returns for a mined revert
// (ErrValidatorCacheRace, ErrClientNotActive, ErrRouterPaused for a packet call,
// ErrPermanentRelayFailure), so every layer above reacts as it already does.
//
// loneUpdate says the call is a client update sent on its own. Its execution
// reaches only the router's client registry (when the router submits proofs),
// which forwards it to the client registered for the id, and that client:
// SpectreClient, its modules and the verifiers. Its revert selectors are
// theirs, and one more is read: NonMonotonicHeightUpdate is
// ErrClientAdvanced, not a refusal. The periodic pinned-set rotation runs
// outside the relay module's update lock, so it can land a newer height while a
// packet-driven update is being proven, and so can a second relayer serving the
// same path (#613 9.3); holding on that would stall the path over a race the
// next pass rebuilds past. Anything carrying a packet reaches an
// application's callback, which can revert with the same four bytes, so the
// selector is not read there.
//
// Only a positive revert signal stops the send:
//   - revert data;
//   - a bare "execution reverted" that still reverts with more gas. A nested
//     out-of-gas looks the same at the transaction's own gas limit, passes the
//     larger probe, and is left to the gas ladder.
//
// Everything else is not evidence, and the transaction is sent as before: a
// transport error, a top-frame out-of-gas, an unknown error shape, and a node
// that has not yet reached this process's own last mined block (a lagging
// replica would report the client update that just landed as missing).
//
// The call runs at the head block's timestamp, which is older than the block the
// transaction would mine in. That only makes it more lenient about time.
// SpectreClient checks a client update's own time -- the head timestamp the
// relayer read when it built the update -- against block.timestamp within
// clockDrift (30 s by default), and the header's time against the update's time,
// so an update refused here on time is refused when mined too. The exception is
// a node lagging the one the update's time came from by more than clockDrift.
func (h *Handler) preflightEthCall(
	stdCtx context.Context,
	endpoint services.EVMEndpoint,
	from, to common.Address,
	input []byte,
	gasLimit uint64,
	label string,
	loneUpdate bool,
) error {
	callCtx, cancel := context.WithTimeout(stdCtx, ethRevertProbeTimeout)
	defer cancel()

	header, err := endpoint.EthClient().HeaderByNumber(callCtx, nil)
	if err != nil || header == nil || header.Number == nil {
		return nil
	}
	if floor := h.minedBlockFloor(endpoint.EthClient()); header.Number.IsUint64() && header.Number.Uint64() < floor {
		log.Printf("[SendEthTx] pre-flight skipped for %s: node head %s is behind this relayer's last mined block %d",
			label, header.Number, floor)
		return nil
	}

	callMsg := ethereum.CallMsg{From: from, To: &to, Gas: gasLimit, Data: input}
	_, callErr := endpoint.EthClient().CallContract(callCtx, callMsg, header.Number)
	if callErr == nil {
		return nil
	}

	if !revertDataPresent(callErr) {
		if !isBareExecutionRevert(callErr) {
			return nil
		}
		probeGas := preflightProbeGas(gasLimit, header.GasLimit)
		if probeGas > gasLimit {
			probeMsg := callMsg
			probeMsg.Gas = probeGas
			_, probeErr := endpoint.EthClient().CallContract(callCtx, probeMsg, header.Number)
			if probeErr == nil || !(revertDataPresent(probeErr) || isBareExecutionRevert(probeErr)) {
				return nil
			}
		}
	}

	if name, ok := validatorCacheRaceErrorName(callErr); ok {
		return fmt.Errorf("%s would revert with %s at block %s; not broadcast: %w",
			label, name, header.Number, services.ErrValidatorCacheRace)
	}
	// Before the generic ending, for the same reason as on the receipt path: a
	// frozen client is not a poison packet.
	if name, ok := clientNotActiveErrorName(callErr); ok {
		return fmt.Errorf("%s would revert with %s at block %s; not broadcast: %w",
			label, name, header.Number, services.ErrClientNotActive)
	}
	// A paused router refuses a receive, not the packet: classified permanent, a
	// lone receive was dropped and refunded instead of delivered after the pause
	// (#613 9.1). Read for a packet call only: the router does not pause updates.
	if !loneUpdate {
		if name, ok := routerPausedErrorName(callErr); ok {
			return fmt.Errorf("%s would revert with %s at block %s; not broadcast: %w",
				label, name, header.Number, services.ErrRouterPaused)
		}
	}
	if loneUpdate {
		if name, ok := clientAdvancedErrorName(callErr); ok {
			return fmt.Errorf("%s would revert with %s at block %s: the client moved past this update after it "+
				"was built; not broadcast: %w", label, name, header.Number, services.ErrClientAdvanced)
		}
	}
	cause := ""
	if decoded, ok := decodeRevert(callErr); ok {
		cause = " with " + decoded
	}
	log.Printf("WARN [SendEthTx] pre-flight: %s would revert%s at block %s; not broadcast, no gas spent",
		label, cause, header.Number)
	return fmt.Errorf("%s would revert%s at block %s; not broadcast, no gas spent: %w",
		label, cause, header.Number, services.ErrPermanentRelayFailure)
}

// isBareExecutionRevert reports a revert that carries no data: the node executed
// the call and it reverted, but nothing says whether a require() or a nested
// out-of-gas did it.
func isBareExecutionRevert(err error) bool {
	return err != nil && !revertDataPresent(err) && strings.Contains(strings.ToLower(err.Error()), "execution reverted")
}

// preflightProbeGas is the larger gas the ambiguous case is replayed with:
// gasProbeMultiplier times the limit, clamped to the block gas limit.
func preflightProbeGas(gasLimit, blockGasLimit uint64) uint64 {
	hi, probe := bits.Mul64(gasLimit, gasProbeMultiplier)
	if hi != 0 {
		probe = ^uint64(0)
	}
	if blockGasLimit > 0 && probe > blockGasLimit {
		probe = blockGasLimit
	}
	return probe
}
