package cosmos

import (
	"errors"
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
// (ensure_trusted_slot_is_latest, programs/cw-ics08-wasm-eth/src/state.rs). On a
// path two relayers serve, the slower one's update was built on the slot the
// faster one's has just replaced, so it is refused. That is the Cosmos side of
// services.ErrClientAdvanced: the next pass rebuilds from the client's new slot.
// A latest slot below the trusted one is not that race, and keeps its error.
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
