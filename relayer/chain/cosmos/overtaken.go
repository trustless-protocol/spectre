package cosmos

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"

	"relayer/services"
)

// trustedSlotNotLatest matches the Display text of the Ethereum light client's
// ContractError::TrustedSlotNotLatest (programs/cw-ics08-wasm-eth/src/error.rs).
// 08-wasm wraps the contract's error text into the ABCI log
// (ErrWasmContractCallFailed), so the log carries it at Simulate, CheckTx and
// DeliverTx alike.
var trustedSlotNotLatest = regexp.MustCompile(`trusted slot (\d+) is not the latest slot (\d+)`)

// overtakenBeaconUpdate reports a beacon update the Ethereum light client on
// Cosmos refused because another update moved the client past the slot this one
// was built on, and returns both slots.
//
// The client verifies a header only against its latest slot
// (ensure_trusted_slot_is_latest, programs/cw-ics08-wasm-eth/src/state.rs). An
// update built before another one landed -- another relayer's on a path two
// relayers serve, or this relayer's own Cosmos timeout scanner's -- was built on
// the slot that one has just replaced, so it is refused. That is the Cosmos side
// of services.ErrClientAdvanced: the next pass rebuilds from the client's new
// slot. A latest slot below the trusted one is not that race, and keeps its error.
//
// It reads the ABCI log the chain answered with, not the error text the relayer
// wrapped around it. Call it only for a transaction that carries nothing but
// client updates: a packet message reaches an application callback, whose error
// can say anything.
func overtakenBeaconUpdate(err error) (trusted, latest uint64, ok bool) {
	var failure *services.CosmosTxFailure
	if !errors.As(err, &failure) {
		return 0, 0, false
	}
	match := trustedSlotNotLatest.FindStringSubmatch(failure.Log)
	if match == nil {
		return 0, 0, false
	}
	trusted, trustedErr := strconv.ParseUint(match[1], 10, 64)
	latest, latestErr := strconv.ParseUint(match[2], 10, 64)
	if trustedErr != nil || latestErr != nil || latest <= trusted {
		return 0, 0, false
	}
	return trusted, latest, true
}

// beaconUpdateTrustedSlot returns the slot the first header of a beacon update
// was built on: the client's latest slot when the update was built. known is
// false when the header does not say, and then nothing is concluded from it.
// Later headers of a period-crossing update trust the one before them, so the
// first is the one the client must still be at.
func beaconUpdateTrustedSlot(payloads [][]byte) (slot uint64, known bool, err error) {
	if len(payloads) == 0 {
		return 0, false, nil
	}
	var header struct {
		TrustedSlot *uint64 `json:"trusted_slot"`
	}
	if err := json.Unmarshal(payloads[0], &header); err != nil {
		return 0, false, fmt.Errorf("cosmos dest: decode beacon update trusted slot: %w", err)
	}
	if header.TrustedSlot == nil {
		return 0, false, nil
	}
	return *header.TrustedSlot, true, nil
}
