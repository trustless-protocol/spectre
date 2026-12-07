package subscriber

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// startupLookbackAll is the value of COSMOS_STARTUP_LOOKBACK_BLOCKS and
// ETH_STARTUP_LOOKBACK_BLOCKS that asks for the whole history.
const startupLookbackAll = "all"

// errStartupLookbackZero marks a value of 0, which is refused at startup.
var errStartupLookbackZero = errors.New("a lookback of 0 is refused")

// parseStartupLookback reads a startup lookback: how far below the head the first
// recovery scan starts when there is no persisted cursor to resume from.
//
//	unset     the default
//	"all"     0: the whole history, which is how both start functions read 0
//	N >= 1    N blocks
//	"0"       errStartupLookbackZero, with 0 (the whole history) as the count
//	other     the default, as an unreadable value has always been read
//
// 0 is refused because it had opposite meanings on the two sides (#599 RLY-03):
// the whole history on Cosmos, and no lookback at all on Ethereum, where an
// operator who set it to rescan everything rescanned nothing, and the packets sent
// while the relayer was down were never relayed or timed out. It now means the
// whole history on both. `start` still refuses it (ValidateStartupLookbackEnv), so
// a deployment that relied on the old Ethereum meaning is told, instead of being
// handed a scan from the first block.
//
// A caller that did not run that check gets the count returned beside the error:
// the wider scan, never the narrower one.
func parseStartupLookback(raw string, def uint64) (uint64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def, nil
	}
	if strings.EqualFold(raw, startupLookbackAll) {
		return 0, nil
	}
	lookback, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return def, nil
	}
	if lookback == 0 {
		return 0, errStartupLookbackZero
	}
	return lookback, nil
}

// ValidateStartupLookbackEnv refuses a startup lookback of 0 on either side, and
// names every variable that has one.
func ValidateStartupLookbackEnv() error {
	var errs []error
	for _, env := range []string{cosmosStartupRecoveryLookbackEnv, ethStartupRecoveryLookbackEnv} {
		raw := os.Getenv(env)
		if _, err := parseStartupLookback(raw, 0); err != nil {
			errs = append(errs, fmt.Errorf(
				"%s=%q: %w. It used to mean the whole history for %s and no lookback for %s. "+
					"Set %q to scan the whole history, or a block count of 1 or more",
				env, raw, err, cosmosStartupRecoveryLookbackEnv, ethStartupRecoveryLookbackEnv, startupLookbackAll))
		}
	}
	return errors.Join(errs...)
}
