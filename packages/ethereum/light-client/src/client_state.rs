//! This module defines [`ClientState`].

use alloy_primitives::{Address, B256, U256};
use ethereum_types::consensus::fork::ForkParameters;
use schemars::JsonSchema;
use serde::{Deserialize, Serialize};

use crate::error::EthereumIBCError;

/// The ethereum client state
#[derive(Serialize, Deserialize, JsonSchema, PartialEq, Eq, Clone, Debug, Default)]
pub struct ClientState {
    /// The chain ID
    pub chain_id: u64,
    /// The genesis validators root
    #[schemars(with = "String")]
    pub genesis_validators_root: B256,
    /// The minimum number of participants in the sync committee
    pub min_sync_committee_participants: u64,
    /// The size of the sync committee, maximum possible number of participants
    pub sync_committee_size: u64,
    /// The time of genesis (unix timestamp)
    pub genesis_time: u64,
    /// The genesis slot
    pub genesis_slot: u64,
    /// The fork parameters
    pub fork_parameters: ForkParameters,
    /// The slot duration in seconds
    pub seconds_per_slot: u64,
    /// The number of slots per epoch
    pub slots_per_epoch: u64,
    /// The number of epochs per sync committee period
    pub epochs_per_sync_committee_period: u64,
    /// The latest slot of this client
    pub latest_slot: u64,
    /// The latest execution block number, used for relayer convenience only
    pub latest_execution_block_number: u64,
    /// Whether the client is frozen
    pub is_frozen: bool,
    /// The address of the IBC contract being tracked on Ethereum
    #[schemars(with = "String")]
    pub ibc_contract_address: Address,
    /// The storage slot of the IBC commitment in the Ethereum contract
    #[schemars(with = "String")]
    pub ibc_commitment_slot: U256,
}

impl ClientState {
    /// Verifies that an epoch is within a supported fork for the light client.
    /// # Errors
    /// Returns an error if the slot is not supported.
    pub const fn verify_supported_fork_at_epoch(&self, epoch: u64) -> Result<(), EthereumIBCError> {
        if epoch < self.fork_parameters.electra.epoch {
            return Err(EthereumIBCError::MustBeElectraOrLater);
        }

        Ok(())
    }

    /// Returns whether `epoch` is at or after the Gloas fork.
    #[must_use]
    pub const fn is_gloas_epoch(&self, epoch: u64) -> bool {
        epoch >= self.fork_parameters.gloas.epoch
    }

    /// Returns the computed slot at a given `timestamp_seconds`.
    #[must_use]
    pub fn compute_slot_at_timestamp(&self, timestamp_seconds: u64) -> Option<u64> {
        timestamp_seconds
            .checked_sub(self.genesis_time)?
            .checked_div(self.seconds_per_slot)?
            .checked_add(self.genesis_slot)
    }

    /// Returns the epoch at a given `slot`.
    ///
    /// [See in consensus-spec](https://github.com/ethereum/consensus-specs/blob/dev/specs/phase0/beacon-chain.md#compute_epoch_at_slot)
    #[allow(clippy::module_name_repetitions)]
    #[must_use]
    pub const fn compute_epoch_at_slot(&self, slot: u64) -> u64 {
        slot / self.slots_per_epoch
    }

    /// Returns the timestamp at a `slot`, respect to `genesis_time`.
    ///
    /// [See in consensus-spec](https://github.com/ethereum/consensus-specs/blob/dev/specs/bellatrix/beacon-chain.md#compute_timestamp_at_slot)
    #[allow(clippy::module_name_repetitions)]
    #[must_use]
    pub const fn compute_timestamp_at_slot(&self, slot: u64) -> u64 {
        let slots_since_genesis = slot - self.genesis_slot;
        self.genesis_time + (slots_since_genesis * self.seconds_per_slot)
    }

    /// Returns the sync committee period at a given `epoch`.
    ///
    /// [See in consensus-spec](https://github.com/ethereum/consensus-specs/blob/dev/specs/altair/validator.md#sync-committee)
    #[must_use]
    pub const fn compute_sync_committee_period(&self, epoch: u64) -> u64 {
        epoch / self.epochs_per_sync_committee_period
    }

    /// Returns the sync committee period at a given `slot`.
    ///
    /// [See in consensus-spec](https://github.com/ethereum/consensus-specs/blob/dev/specs/altair/light-client/sync-protocol.md#compute_sync_committee_period_at_slot)
    #[must_use]
    pub const fn compute_sync_committee_period_at_slot(&self, slot: u64) -> u64 {
        self.compute_sync_committee_period(self.compute_epoch_at_slot(slot))
    }

    /// Whether a consensus state at `trusted_slot` is too old, at `current_slot`, to verify an
    /// update with.
    ///
    /// A consensus state knows two sync committees: the one of its own period and the next. Those
    /// are the only keys an update can be verified with, and a committee is only on duty during
    /// its own period. Once the wall clock is past both periods, every key the consensus state
    /// could accept belongs to a committee that has left, possibly to validators that have since
    /// exited and withdrawn. The latest consensus state reaching this point is what the client
    /// status reports as expired.
    #[must_use]
    pub const fn sync_committees_expired_at(&self, trusted_slot: u64, current_slot: u64) -> bool {
        let trusted_period = self.compute_sync_committee_period_at_slot(trusted_slot);
        let current_period = self.compute_sync_committee_period_at_slot(current_slot);
        current_period > trusted_period.saturating_add(1)
    }
}

#[cfg(test)]
mod tests {
    use super::ClientState;

    /// 64 slots to a sync committee period.
    fn client_state() -> ClientState {
        ClientState {
            slots_per_epoch: 8,
            epochs_per_sync_committee_period: 8,
            ..Default::default()
        }
    }

    #[test]
    fn a_consensus_state_expires_once_the_clock_is_past_the_period_after_its_own() {
        let client_state = client_state();
        // (trusted slot, current slot, expired)
        let cases = [
            // The same period, and the last slot of the next one: both known committees are, or
            // were just, on duty.
            (70, 70, false),
            (70, 127, false),
            (70, 191, false),
            // The first slot of the period after that.
            (70, 192, true),
            (70, 6400, true),
            // The age is counted in periods, not slots: the last slot of a period expires as
            // early as its first.
            (64, 191, false),
            (127, 191, false),
            (127, 192, true),
            // Period 0.
            (0, 127, false),
            (0, 128, true),
            // A clock behind the consensus state is not an expiry.
            (700, 70, false),
        ];
        for (trusted_slot, current_slot, expired) in cases {
            assert_eq!(
                client_state.sync_committees_expired_at(trusted_slot, current_slot),
                expired,
                "trusted slot {trusted_slot}, current slot {current_slot}"
            );
        }
    }

    #[test]
    fn the_expiry_check_does_not_overflow_at_the_last_period() {
        let client_state = client_state();
        assert!(!client_state.sync_committees_expired_at(u64::MAX, u64::MAX));
        assert!(!client_state.sync_committees_expired_at(u64::MAX - 64, u64::MAX));
        assert!(client_state.sync_committees_expired_at(u64::MAX - 128, u64::MAX));
    }
}
