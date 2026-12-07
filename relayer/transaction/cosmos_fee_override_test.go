package transaction

import (
	"testing"
)

// #598 item 2: the fee was clamped to the block gas limit, a comparison of a fee
// in denom units with a gas count. On a chain whose block gas limit is below the
// operator's COSMOS_FEE_AMOUNT, the fee was lowered without a log line and
// CheckTx then refused it as insufficient.
func TestCosmosFee_NotClampedToTheBlockGasLimit(t *testing.T) {
	const blockMaxGas = 20_000_000

	t.Run("an operator-set fee above the block gas limit is paid as set", func(t *testing.T) {
		configureCosmosOOGTest(t)
		setCosmosCaps(t, 0, 0)
		t.Setenv("COSMOS_FEE_AMOUNT", "30000000")
		mock := &cosmosOOGRPC{t: t, simulateGasPerMsg: 100_000, blockMaxGas: blockMaxGas}

		if _, _, err := sendOne(t, mock); err != nil {
			t.Fatalf("send: %v", err)
		}
		if len(mock.feeAmounts) != 1 || mock.feeAmounts[0] != 30_000_000 {
			t.Fatalf("fees = %v, want the operator's 30000000", mock.feeAmounts)
		}
	})

	// The control: the default fee follows the gas limit, and the gas ceiling is
	// what keeps it at or under the block gas limit. Removing the fee clamp must
	// not let it through.
	t.Run("the default fee still stops at the block gas limit", func(t *testing.T) {
		configureCosmosOOGTest(t)
		setCosmosCaps(t, 0, 0)
		// Simulated 18M with headroom is above the 20M block limit, so the gas
		// limit is signed at the limit.
		mock := &cosmosOOGRPC{t: t, simulateGasPerMsg: 18_000_000, blockMaxGas: blockMaxGas}

		if _, _, err := sendOne(t, mock); err != nil {
			t.Fatalf("send: %v", err)
		}
		if len(mock.gasLimits) != 1 || mock.gasLimits[0] != blockMaxGas {
			t.Fatalf("gas limits = %v, want one transaction at the block limit %d", mock.gasLimits, blockMaxGas)
		}
		if len(mock.feeAmounts) != 1 || mock.feeAmounts[0] != blockMaxGas {
			t.Fatalf("fees = %v, want %d: the default fee equals the gas limit", mock.feeAmounts, blockMaxGas)
		}
	})

	t.Run("an operator-set fee below the block gas limit is unchanged", func(t *testing.T) {
		configureCosmosOOGTest(t)
		setCosmosCaps(t, 0, 0)
		t.Setenv("COSMOS_FEE_AMOUNT", "5000")
		mock := &cosmosOOGRPC{t: t, simulateGasPerMsg: 100_000, blockMaxGas: blockMaxGas}

		if _, _, err := sendOne(t, mock); err != nil {
			t.Fatalf("send: %v", err)
		}
		if len(mock.feeAmounts) != 1 || mock.feeAmounts[0] != 5000 {
			t.Fatalf("fees = %v, want 5000", mock.feeAmounts)
		}
	})
}
