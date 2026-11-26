//! This module provides [`verify_misbehaviour`] function to check for misbehaviour

use ethereum_types::consensus::light_client_header::LightClientUpdate;
use tree_hash::TreeHash;

use crate::{
    client_state::ClientState,
    consensus_state::{ConsensusState, TrustedConsensusState},
    error::EthereumIBCError,
    header::ActiveSyncCommittee,
    verify::{validate_light_client_update, validate_light_client_update_bounds, BlsVerify},
};

/// Verifies if a consensus misbehaviour is valid by checking if the two conflicting light client updates are valid.
///
/// Two updates are evidence when no chain whose finality holds can produce both: they prove that
/// finality broke, or that a sync committee supermajority signed a state no valid chain has. Only
/// what an update can put into the client is compared, its finalized header and its next sync
/// committee, so there are two cases, whatever slots the updates are attested at:
///
/// * They finalize different beacon headers at one slot. Each would store its own consensus state
///   there.
/// * Each proves a next sync committee, all their attested and finalized slots are in one period,
///   and the committees differ. Every state of a period holds the one committee set when the
///   period began (see `conflicting_next_sync_committees`). This is evidence whether or not the
///   anchor would store the committees: an anchor that already knows its next committee keeps it,
///   yet one of the two updates proves a state no valid chain has.
///
/// Finality breaks when at least a third of the stake signs slashable votes, or when a partition
/// lasts long enough for the inactivity leak to let each side finalize alone.
///
/// The attested header is signed but never stored, so two different attested headers at one slot
/// are not evidence on their own. After a proposer signs two blocks at one slot, an honest sync
/// committee can sign both, at different signature slots, if the chain reorganizes between them.
/// Freezing on that would let a single slashable proposer stop the client.
///
/// Each update must carry the same evidence a header update needs to be accepted: it is bounded,
/// it passes [`validate_light_client_update`], and at least 2/3 of the sync committee signed it.
/// Sync committee signatures are not slashable, so evidence signed by fewer keys than that would
/// let a minority of the committee freeze the client.
///
/// The consensus state the evidence is anchored at may be any the client still holds, because an
/// update without a next sync committee has to be attested past the slot it is anchored at, and the
/// client keeps advancing. What the
/// client does not accept is evidence signed by a committee it has left: the signature period of
/// both updates must be the period of the client's latest slot or a later one. The keys of an
/// earlier committee can belong to validators that exited long ago and carry no stake. An anchor
/// from the previous period is still enough for evidence signed by the committee that took over
/// from it, which the anchor knows as its next sync committee.
///
/// * `client_state`: The current client state.
/// * `consensus_state`: The current consensus state (previously verified and stored)
/// * `full_sync_committee`: The full sync committee data. (untrusted)
/// * `update_1`: The first light client update.
/// * `update_2`: The second light client update.
/// * `current_slot`: The slot number computed based on the current timestamp.
/// * `bls_verifier`: BLS verification implementation.
///
/// # Errors
/// Returns an error if the misbehaviour cannot be verified.
#[allow(clippy::module_name_repetitions, clippy::needless_pass_by_value)]
pub fn verify_misbehaviour<V: BlsVerify>(
    client_state: &ClientState,
    consensus_state: &ConsensusState,
    full_sync_committee: &ActiveSyncCommittee,
    update_1: &LightClientUpdate,
    update_2: &LightClientUpdate,
    current_timestamp: u64,
    bls_verifier: V,
) -> Result<(), EthereumIBCError> {
    // Bounds first, as in `verify_header`: nothing below hashes or queries BLS for an oversized update.
    validate_light_client_update_bounds(update_1)?;
    validate_light_client_update_bounds(update_2)?;

    let trusted_consensus_state = TrustedConsensusState::new(
        client_state,
        consensus_state.clone(),
        full_sync_committee.clone(),
        &bls_verifier,
    )?;

    ensure_conflicting_updates(client_state, update_1, update_2)?;

    let latest_period =
        client_state.compute_sync_committee_period_at_slot(client_state.latest_slot);
    for update in [update_1, update_2] {
        let signature_period =
            client_state.compute_sync_committee_period_at_slot(update.signature_slot);
        ensure!(
            signature_period >= latest_period,
            EthereumIBCError::MisbehaviourSignedByPastCommittee {
                signature_period,
                latest_period,
            }
        );
    }

    let current_slot = client_state
        .compute_slot_at_timestamp(current_timestamp)
        .ok_or(EthereumIBCError::FailedToComputeSlotAtTimestamp {
            timestamp: current_timestamp,
            genesis: client_state.genesis_time,
            seconds_per_slot: client_state.seconds_per_slot,
            genesis_slot: client_state.genesis_slot,
        })?;

    validate_light_client_update::<V>(
        client_state,
        &trusted_consensus_state,
        update_1,
        current_slot,
        &bls_verifier,
    )?;

    validate_light_client_update::<V>(
        client_state,
        &trusted_consensus_state,
        update_2,
        current_slot,
        &bls_verifier,
    )?;

    // Checked after `validate_light_client_update`, which pins the bitvector length to the
    // committee bound to the trusted state, so the 2/3 ratio is taken over the real committee size.
    for update in [update_1, update_2] {
        ensure!(
            update.sync_aggregate.validate_signature_supermajority(),
            EthereumIBCError::NotEnoughSignatures
        );
    }

    Ok(())
}

/// Checks that no chain whose finality holds can produce both updates, see
/// [`verify_misbehaviour`].
fn ensure_conflicting_updates(
    client_state: &ClientState,
    update_1: &LightClientUpdate,
    update_2: &LightClientUpdate,
) -> Result<(), EthereumIBCError> {
    if conflicting_next_sync_committees(client_state, update_1, update_2) {
        return Ok(());
    }

    let (finalized_1, finalized_2) = (
        &update_1.finalized_header.beacon,
        &update_2.finalized_header.beacon,
    );
    ensure!(
        finalized_1.slot == finalized_2.slot,
        EthereumIBCError::MisbehaviourFinalizedSlotMismatch(finalized_1.slot, finalized_2.slot)
    );
    let finalized_root = finalized_1.tree_hash_root();
    ensure!(
        finalized_root != finalized_2.tree_hash_root(),
        EthereumIBCError::MisbehaviourFinalizedHeadersMatch(finalized_root)
    );
    Ok(())
}

/// Whether both updates prove a next sync committee, all four of their attested and finalized
/// slots are in one period, and the committees differ.
///
/// Every beacon state of a period holds the next committee set when the period began, and a
/// finalized header in that period means its start is finalized. Two such updates of one period
/// can therefore carry different committees only if finality broke or the sync committee signed a
/// state that no valid chain has. The rule does not look at the anchor: whether the client would
/// store either committee does not change that. It is also where the client takes its committees
/// from, since after [`crate::verify::verify_header`] `update_consensus_state` stores an update's
/// next committee only when its attested and finalized slots are in one period.
///
/// An update attested in a later period than it finalizes proves a committee from past a period
/// start that is not finalized, where two forks can hold different ones: that is not evidence,
/// and neither is a pair from two periods.
fn conflicting_next_sync_committees(
    client_state: &ClientState,
    update_1: &LightClientUpdate,
    update_2: &LightClientUpdate,
) -> bool {
    let (Some(committee_1), Some(committee_2)) =
        (&update_1.next_sync_committee, &update_2.next_sync_committee)
    else {
        return false;
    };
    let periods = [
        update_1.attested_header.beacon.slot,
        update_1.finalized_header.beacon.slot,
        update_2.attested_header.beacon.slot,
        update_2.finalized_header.beacon.slot,
    ]
    .map(|slot| client_state.compute_sync_committee_period_at_slot(slot));
    periods.iter().all(|period| *period == periods[0]) && committee_1 != committee_2
}

#[cfg(test)]
#[allow(clippy::pedantic)]
mod test {
    use alloy_primitives::B256;
    use ethereum_types::consensus::{
        bls::{BlsPublicKey, BlsSignature},
        light_client_header::LightClientUpdate,
        sync_committee::SyncCommittee,
    };

    use super::*;
    use crate::{
        header::{ActiveSyncCommittee, Header},
        test_utils::{
            bls_verifier::{BlsError, TestBlsVerifier},
            synthetic::{
                SyntheticChain, ANCHOR_SLOT, ATTESTED_SLOT_STEP, COMMITTEE_SIZE,
                FINALIZED_SLOT_STEP, PERIOD_END_SLOT,
            },
        },
        update::update_consensus_state,
        verify::{verify_header, BlsVerify},
    };

    struct UnreachableBlsVerifier;

    impl BlsVerify for UnreachableBlsVerifier {
        type Error = BlsError;

        fn fast_aggregate_verify(
            &self,
            _public_keys: &[BlsPublicKey],
            _msg: B256,
            _signature: BlsSignature,
        ) -> Result<(), BlsError> {
            panic!("resource bounds must run before BLS verification")
        }

        fn aggregate(&self, _public_keys: &[BlsPublicKey]) -> Result<BlsPublicKey, BlsError> {
            panic!("resource bounds must run before BLS aggregation")
        }
    }

    /// The client evidence is checked against: its client state, the consensus state the evidence
    /// is anchored at, and the full committee that signed the evidence.
    struct Anchor {
        client_state: ClientState,
        consensus_state: ConsensusState,
        committee: ActiveSyncCommittee,
        current_timestamp: u64,
    }

    impl Anchor {
        /// The chain's consensus state at [`ANCHOR_SLOT`], for updates its committee signs in
        /// period 0.
        fn new(chain: &SyntheticChain) -> Self {
            Self {
                client_state: chain.client_state(),
                consensus_state: chain.consensus_state(),
                committee: ActiveSyncCommittee::Current(chain.committee().clone()),
                current_timestamp: chain.current_timestamp(),
            }
        }

        /// Like [`Self::new`], for updates signed in period 1 by the committee the consensus
        /// state knows as its next one.
        fn for_period_1(chain: &SyntheticChain) -> Self {
            Self {
                committee: ActiveSyncCommittee::Next(chain.next_committee().clone()),
                ..Self::new(chain)
            }
        }

        fn verify<V: BlsVerify>(
            &self,
            update_1: &LightClientUpdate,
            update_2: &LightClientUpdate,
            bls_verifier: V,
        ) -> Result<(), EthereumIBCError> {
            verify_misbehaviour(
                &self.client_state,
                &self.consensus_state,
                &self.committee,
                update_1,
                update_2,
                self.current_timestamp,
                bls_verifier,
            )
        }

        /// Verifies `update` as a header on top of the anchor, and returns the slot and the
        /// consensus state it would store.
        fn stored(&self, update: &LightClientUpdate) -> (u64, ConsensusState) {
            let header = Header {
                active_sync_committee: self.committee.clone(),
                consensus_update: update.clone(),
                trusted_slot: self.consensus_state.slot,
                execution_header_rlp: None,
            };
            verify_header(
                &self.consensus_state,
                &self.client_state,
                self.current_timestamp,
                &header,
                TestBlsVerifier,
            )
            .unwrap();
            let (slot, consensus_state, _) = update_consensus_state(
                self.consensus_state.clone(),
                self.client_state.clone(),
                header,
            )
            .unwrap();
            (slot, consensus_state)
        }
    }

    /// [`Anchor::verify`] against [`Anchor::new`].
    fn verify<V: BlsVerify>(
        chain: &SyntheticChain,
        update_1: &LightClientUpdate,
        update_2: &LightClientUpdate,
        bls_verifier: V,
    ) -> Result<(), EthereumIBCError> {
        Anchor::new(chain).verify(update_1, update_2, bls_verifier)
    }

    /// Two updates that finalize conflicting headers at one slot, each signed by the first
    /// `signers` members of the synthetic committee.
    fn conflicting_updates(
        chain: &SyntheticChain,
        signers: usize,
    ) -> (LightClientUpdate, LightClientUpdate) {
        (
            chain.update(B256::repeat_byte(0x11), signers),
            chain.update(B256::repeat_byte(0x22), signers),
        )
    }

    /// An update at `slots` (finalized, attested) that proves `next_sync_committee`. Every update
    /// built here finalizes the same header when the finalized slots match.
    fn with_committee(
        chain: &SyntheticChain,
        slots: [u64; 2],
        next_sync_committee: &SyncCommittee,
        signers: usize,
    ) -> LightClientUpdate {
        chain.update_at(
            slots,
            [B256::repeat_byte(0xaa), B256::repeat_byte(0x11)],
            Some(next_sync_committee),
            signers,
        )
    }

    #[test]
    fn supermajority_evidence_is_accepted() {
        let chain = SyntheticChain::new();
        // 6 of 8 is the smallest signer count with 3 * signers >= 2 * committee.
        let (update_1, update_2) = conflicting_updates(&chain, 6);

        verify(&chain, &update_1, &update_2, TestBlsVerifier).unwrap();
    }

    #[test]
    fn minority_signed_evidence_is_rejected() {
        let chain = SyntheticChain::new();
        let min_participants = chain.client_state().min_sync_committee_participants as usize;

        // 3 of 8 meets min_sync_committee_participants, which is all `validate_light_client_update`
        // asks for, and every count below 6 is short of the 2/3 a header update needs.
        assert_eq!(min_participants, 3);
        for signers in min_participants..6 {
            let (update_1, update_2) = conflicting_updates(&chain, signers);

            assert!(
                matches!(
                    verify(&chain, &update_1, &update_2, TestBlsVerifier),
                    Err(EthereumIBCError::NotEnoughSignatures)
                ),
                "{signers}/{COMMITTEE_SIZE} signers must not freeze the client"
            );
        }
    }

    #[test]
    fn evidence_needs_a_supermajority_on_each_update() {
        let chain = SyntheticChain::new();

        // One honest-looking update is not enough: the other one is the minority-signed forgery.
        let update_1 = chain.update(B256::repeat_byte(0x11), 6);
        let update_2 = chain.update(B256::repeat_byte(0x22), 3);

        assert!(matches!(
            verify(&chain, &update_1, &update_2, TestBlsVerifier),
            Err(EthereumIBCError::NotEnoughSignatures)
        ));
        assert!(matches!(
            verify(&chain, &update_2, &update_1, TestBlsVerifier),
            Err(EthereumIBCError::NotEnoughSignatures)
        ));
    }

    #[test]
    fn identical_updates_are_not_misbehaviour() {
        let chain = SyntheticChain::new();
        let update = chain.update(B256::repeat_byte(0x11), COMMITTEE_SIZE);
        // The same update signed again one slot later is not a conflict either.
        let signed_later = LightClientUpdate {
            signature_slot: update.signature_slot + 1,
            ..update.clone()
        };
        let finalized_root = update.finalized_header.beacon.tree_hash_root();

        for other in [&update, &signed_later] {
            assert_eq!(
                verify(&chain, &update, other, TestBlsVerifier),
                Err(EthereumIBCError::MisbehaviourFinalizedHeadersMatch(
                    finalized_root
                ))
            );
        }
    }

    #[test]
    fn conflicting_finalized_headers_under_one_attested_payload_are_misbehaviour() {
        let chain = SyntheticChain::new();
        let anchor = Anchor::new(&chain);
        // Both updates attest the same execution payload at one slot, but their attested beacon
        // headers prove different finalized headers.
        let update_1 = chain.update(B256::repeat_byte(0xaa), 6);
        let update_2 = chain.update(B256::repeat_byte(0xbb), 6);
        assert_eq!(
            update_1.attested_header.execution,
            update_2.attested_header.execution
        );

        // Each one would store a different consensus state at the same slot.
        assert_ne!(anchor.stored(&update_1), anchor.stored(&update_2));

        anchor
            .verify(&update_1, &update_2, TestBlsVerifier)
            .unwrap();
    }

    #[test]
    fn conflicting_attested_headers_that_store_one_state_are_not_misbehaviour() {
        let chain = SyntheticChain::new();
        let anchor = Anchor::new(&chain);
        // Two blocks at one slot, as when a proposer signs two, with the same finality: the
        // attested execution payloads differ, the finalized header does not.
        let finalized_slot = ANCHOR_SLOT + FINALIZED_SLOT_STEP;
        let slots = [finalized_slot, finalized_slot + ATTESTED_SLOT_STEP];
        let attesting = |execution_state_root| {
            chain.update_at(
                slots,
                [B256::repeat_byte(0xaa), execution_state_root],
                None,
                COMMITTEE_SIZE,
            )
        };
        let update_1 = attesting(B256::repeat_byte(0x11));
        // Signed one slot later, as when the chain reorganizes from one block to the other.
        let update_2 = LightClientUpdate {
            signature_slot: update_1.signature_slot + 1,
            ..attesting(B256::repeat_byte(0x22))
        };
        assert_ne!(
            update_1.attested_header.beacon.tree_hash_root(),
            update_2.attested_header.beacon.tree_hash_root()
        );

        // An honest sync committee can sign both after a reorganization, and the client would
        // store the same state from either.
        assert_eq!(anchor.stored(&update_1), anchor.stored(&update_2));
        assert_eq!(
            anchor.verify(&update_1, &update_2, TestBlsVerifier),
            Err(EthereumIBCError::MisbehaviourFinalizedHeadersMatch(
                update_1.finalized_header.beacon.tree_hash_root()
            ))
        );
    }

    #[test]
    fn conflicting_finalized_headers_attested_at_different_slots_are_misbehaviour() {
        let chain = SyntheticChain::new();
        let anchor = Anchor::new(&chain);
        // Attested one slot apart, both finalizing a header at one slot, with different headers.
        let finalized_slot = ANCHOR_SLOT + FINALIZED_SLOT_STEP;
        let attested_slot = finalized_slot + ATTESTED_SLOT_STEP;
        let finalizing = |attested_slot, execution_state_root, signers| {
            chain.update_at(
                [finalized_slot, attested_slot],
                [execution_state_root, B256::repeat_byte(0x11)],
                None,
                signers,
            )
        };
        let update_1 = finalizing(attested_slot, B256::repeat_byte(0xaa), 6);
        let update_2 = finalizing(attested_slot + 1, B256::repeat_byte(0xbb), 6);

        // Each one passes header verification and would store its own consensus state at the
        // same finalized slot.
        let (stored_1, stored_2) = (anchor.stored(&update_1), anchor.stored(&update_2));
        assert_eq!(stored_1.0, stored_2.0);
        assert_ne!(stored_1.1, stored_2.1);

        anchor
            .verify(&update_1, &update_2, TestBlsVerifier)
            .unwrap();
        anchor
            .verify(&update_2, &update_1, TestBlsVerifier)
            .unwrap();

        // The rule asks for the same supermajority on each update as every other.
        let minority = finalizing(attested_slot + 1, B256::repeat_byte(0xbb), 5);
        assert_eq!(
            anchor.verify(&update_1, &minority, TestBlsVerifier),
            Err(EthereumIBCError::NotEnoughSignatures)
        );
    }

    #[test]
    fn one_finalized_header_attested_at_different_slots_is_not_misbehaviour() {
        let chain = SyntheticChain::new();
        // Two consecutive updates of an honest chain: attested one slot apart, same finality.
        let finalized_slot = ANCHOR_SLOT + FINALIZED_SLOT_STEP;
        let attested_at = |attested_slot| {
            chain.update_at(
                [finalized_slot, attested_slot],
                [B256::repeat_byte(0xaa), B256::repeat_byte(0x11)],
                None,
                COMMITTEE_SIZE,
            )
        };
        let update_1 = attested_at(finalized_slot + ATTESTED_SLOT_STEP);
        let update_2 = attested_at(finalized_slot + ATTESTED_SLOT_STEP + 1);
        let finalized_root = update_1.finalized_header.beacon.tree_hash_root();

        assert_eq!(
            verify(&chain, &update_1, &update_2, TestBlsVerifier),
            Err(EthereumIBCError::MisbehaviourFinalizedHeadersMatch(
                finalized_root
            ))
        );
    }

    #[test]
    fn updates_finalizing_different_slots_are_not_misbehaviour() {
        let chain = SyntheticChain::new();
        let update_1 = chain.update(B256::repeat_byte(0x11), COMMITTEE_SIZE);
        let update_2 = chain.update_after(ANCHOR_SLOT + 1, B256::repeat_byte(0x22), COMMITTEE_SIZE);

        assert_eq!(
            verify(&chain, &update_1, &update_2, TestBlsVerifier),
            Err(EthereumIBCError::MisbehaviourFinalizedSlotMismatch(
                update_1.finalized_header.beacon.slot,
                update_2.finalized_header.beacon.slot,
            ))
        );
    }

    #[test]
    fn conflicting_next_sync_committees_under_one_finalized_header_are_misbehaviour() {
        let chain = SyntheticChain::new();
        let anchor = Anchor::new(&chain);
        // Attested one slot apart, one finalized header, two different next committees.
        let finalized_slot = ANCHOR_SLOT + FINALIZED_SLOT_STEP;
        let attested_slot = finalized_slot + ATTESTED_SLOT_STEP;
        let update_1 = with_committee(
            &chain,
            [finalized_slot, attested_slot],
            chain.next_committee(),
            6,
        );
        let update_2 = with_committee(
            &chain,
            [finalized_slot, attested_slot + 1],
            chain.committee(),
            6,
        );
        assert_eq!(update_1.finalized_header, update_2.finalized_header);

        // Each one passes header verification. The anchor already knows its next committee, so
        // both keep it and store the same state, yet one of them proves a period 0 state that no
        // valid chain has.
        let (stored_1, stored_2) = (anchor.stored(&update_1), anchor.stored(&update_2));
        assert_eq!(stored_1, stored_2);
        assert_eq!(
            stored_1.1.next_sync_committee,
            anchor.consensus_state.next_sync_committee
        );

        anchor
            .verify(&update_1, &update_2, TestBlsVerifier)
            .unwrap();
        anchor
            .verify(&update_2, &update_1, TestBlsVerifier)
            .unwrap();

        // The rule asks for the same supermajority on each update as every other.
        let minority = with_committee(
            &chain,
            [finalized_slot, attested_slot + 1],
            chain.committee(),
            5,
        );
        assert_eq!(
            anchor.verify(&update_1, &minority, TestBlsVerifier),
            Err(EthereumIBCError::NotEnoughSignatures)
        );
    }

    #[test]
    fn conflicting_next_sync_committees_at_a_rotation_are_misbehaviour() {
        let chain = SyntheticChain::new();
        // The anchor is in period 0 and knows the committee of period 1, which signs. Each update
        // finalizes the same header in period 1, so the client would rotate to it, and each
        // carries a different committee for period 2.
        let anchor = Anchor::for_period_1(&chain);
        let finalized_slot = PERIOD_END_SLOT + FINALIZED_SLOT_STEP;
        let attested_slot = finalized_slot + ATTESTED_SLOT_STEP;
        let update_1 = with_committee(
            &chain,
            [finalized_slot, attested_slot],
            chain.committee(),
            COMMITTEE_SIZE,
        );
        let update_2 = with_committee(
            &chain,
            [finalized_slot, attested_slot + 1],
            chain.next_committee(),
            COMMITTEE_SIZE,
        );

        let (stored_1, stored_2) = (anchor.stored(&update_1), anchor.stored(&update_2));
        assert_eq!(stored_1.0, stored_2.0);
        assert_ne!(stored_1.1, stored_2.1);

        anchor
            .verify(&update_1, &update_2, TestBlsVerifier)
            .unwrap();
        anchor
            .verify(&update_2, &update_1, TestBlsVerifier)
            .unwrap();
    }

    #[test]
    fn conflicting_next_sync_committees_at_different_finalized_slots_are_misbehaviour() {
        let chain = SyntheticChain::new();
        let anchor = Anchor::new(&chain);
        // Everything is in period 0, where one chain has one next committee.
        let finalized_slot = ANCHOR_SLOT + FINALIZED_SLOT_STEP;
        let attested_slot = finalized_slot + ATTESTED_SLOT_STEP;
        let update_1 = with_committee(
            &chain,
            [finalized_slot, attested_slot],
            chain.next_committee(),
            6,
        );
        let update_2 = with_committee(
            &chain,
            [finalized_slot + 1, attested_slot + 1],
            chain.committee(),
            6,
        );

        // Each one passes header verification on its own.
        anchor.stored(&update_1);
        anchor.stored(&update_2);

        anchor
            .verify(&update_1, &update_2, TestBlsVerifier)
            .unwrap();
        anchor
            .verify(&update_2, &update_1, TestBlsVerifier)
            .unwrap();
    }

    #[test]
    fn one_next_sync_committee_under_one_finalized_header_is_not_misbehaviour() {
        let chain = SyntheticChain::new();
        let anchor = Anchor::new(&chain);
        let finalized_slot = ANCHOR_SLOT + FINALIZED_SLOT_STEP;
        let attested_slot = finalized_slot + ATTESTED_SLOT_STEP;
        let committee = with_committee(
            &chain,
            [finalized_slot, attested_slot],
            chain.next_committee(),
            COMMITTEE_SIZE,
        );
        let finalized_root = committee.finalized_header.beacon.tree_hash_root();

        // The same committee again, and an update that carries none: neither is a conflict.
        let same_committee = with_committee(
            &chain,
            [finalized_slot, attested_slot + 1],
            chain.next_committee(),
            COMMITTEE_SIZE,
        );
        let no_committee = chain.update_at(
            [finalized_slot, attested_slot + 1],
            [B256::repeat_byte(0xaa), B256::repeat_byte(0x11)],
            None,
            COMMITTEE_SIZE,
        );
        assert_eq!(committee.finalized_header, no_committee.finalized_header);

        for other in [&same_committee, &no_committee] {
            assert_eq!(
                anchor.verify(&committee, other, TestBlsVerifier),
                Err(EthereumIBCError::MisbehaviourFinalizedHeadersMatch(
                    finalized_root
                ))
            );
        }
    }

    #[test]
    fn next_sync_committees_attested_past_the_finalized_period_are_not_misbehaviour() {
        let chain = SyntheticChain::new();
        let anchor = Anchor::for_period_1(&chain);
        // Finalized in period 0, attested in period 1. The committees for period 2 come from
        // states past a period start that is not finalized, where two forks can hold different
        // ones, and the client does not store them.
        let finalized_slot = PERIOD_END_SLOT - 50;
        let attested_slot = PERIOD_END_SLOT + 10;
        let update_1 = with_committee(
            &chain,
            [finalized_slot, attested_slot],
            chain.committee(),
            COMMITTEE_SIZE,
        );
        let update_2 = with_committee(
            &chain,
            [finalized_slot, attested_slot + 1],
            chain.next_committee(),
            COMMITTEE_SIZE,
        );
        assert_eq!(anchor.stored(&update_1), anchor.stored(&update_2));

        assert_eq!(
            anchor.verify(&update_1, &update_2, TestBlsVerifier),
            Err(EthereumIBCError::MisbehaviourFinalizedHeadersMatch(
                update_1.finalized_header.beacon.tree_hash_root()
            ))
        );
    }

    #[test]
    fn conflicting_finalized_headers_are_misbehaviour_when_the_committee_rule_does_not_apply() {
        let chain = SyntheticChain::new();
        let anchor = Anchor::for_period_1(&chain);
        // Different committees attested past the finalized period, which the committee rule
        // leaves out, but also different finalized headers at one slot: that is still evidence.
        let finalized_slot = PERIOD_END_SLOT - 50;
        let attested_slot = PERIOD_END_SLOT + 10;
        let update_1 = chain.update_at(
            [finalized_slot, attested_slot],
            [B256::repeat_byte(0xaa), B256::repeat_byte(0x11)],
            Some(chain.committee()),
            COMMITTEE_SIZE,
        );
        let update_2 = chain.update_at(
            [finalized_slot, attested_slot + 1],
            [B256::repeat_byte(0xbb), B256::repeat_byte(0x11)],
            Some(chain.next_committee()),
            COMMITTEE_SIZE,
        );

        // Each one passes header verification and would store its own state at that slot.
        assert_ne!(anchor.stored(&update_1), anchor.stored(&update_2));

        anchor
            .verify(&update_1, &update_2, TestBlsVerifier)
            .unwrap();
        anchor
            .verify(&update_2, &update_1, TestBlsVerifier)
            .unwrap();
    }

    #[test]
    fn next_sync_committees_from_two_periods_are_not_misbehaviour() {
        let chain = SyntheticChain::new();
        let anchor = Anchor::for_period_1(&chain);
        // Each pair is honest evidence with different committees: one update finalizes or is
        // attested in a period the other three slots are not in. Both orders are checked, so each
        // of the four slots is the odd one out once.
        let pairs = [
            // A fork that finalized past the period 1 start, and one that split before it and
            // finalized in period 0, both attested in period 1.
            (
                with_committee(
                    &chain,
                    [PERIOD_END_SLOT + 100, PERIOD_END_SLOT + 164],
                    chain.committee(),
                    COMMITTEE_SIZE,
                ),
                with_committee(
                    &chain,
                    [PERIOD_END_SLOT - 50, PERIOD_END_SLOT + 10],
                    chain.next_committee(),
                    COMMITTEE_SIZE,
                ),
            ),
            // Both finalized in period 0, one attested in period 1 and proving the committee of
            // period 2, one attested at the last slot of period 0 and proving that of period 1.
            (
                with_committee(
                    &chain,
                    [PERIOD_END_SLOT - 50, PERIOD_END_SLOT + 10],
                    chain.committee(),
                    COMMITTEE_SIZE,
                ),
                with_committee(
                    &chain,
                    [PERIOD_END_SLOT - 92, PERIOD_END_SLOT - 1],
                    chain.next_committee(),
                    COMMITTEE_SIZE,
                ),
            ),
        ];

        for (update_1, update_2) in &pairs {
            // Each one passes header verification on its own.
            anchor.stored(update_1);
            anchor.stored(update_2);

            for (first, second) in [(update_1, update_2), (update_2, update_1)] {
                assert_eq!(
                    anchor.verify(first, second, TestBlsVerifier),
                    Err(EthereumIBCError::MisbehaviourFinalizedSlotMismatch(
                        first.finalized_header.beacon.slot,
                        second.finalized_header.beacon.slot,
                    ))
                );
            }
        }
    }

    #[test]
    fn oversized_update_fields_fail_before_bls_host_queries() {
        let chain = SyntheticChain::new();
        let (update_1, mut update_2) = conflicting_updates(&chain, COMMITTEE_SIZE);
        update_2
            .attested_header
            .execution
            .as_mut()
            .unwrap()
            .extra_data = vec![0; 33].into();

        assert!(matches!(
            verify(&chain, &update_1, &update_2, UnreachableBlsVerifier),
            Err(EthereumIBCError::ResourceLimit {
                resource: "execution payload extra_data",
                maximum: 32,
                found: 33,
            })
        ));
    }

    /// A client state whose latest slot has moved into period 1, as after a rotation.
    fn client_in_period_1(chain: &SyntheticChain) -> ClientState {
        ClientState {
            latest_slot: PERIOD_END_SLOT + 400,
            ..chain.client_state()
        }
    }

    #[test]
    fn a_previous_period_anchor_authenticates_the_committee_that_took_over() {
        let chain = SyntheticChain::new();
        let (update_1, update_2) = (
            chain.next_period_update(B256::repeat_byte(0x11), COMMITTEE_SIZE),
            chain.next_period_update(B256::repeat_byte(0x22), COMMITTEE_SIZE),
        );

        // The client is in period 1 and the anchor is in period 0. The evidence is signed in
        // period 1 by the committee the anchor knows as its next one.
        let anchor = Anchor {
            client_state: client_in_period_1(&chain),
            ..Anchor::for_period_1(&chain)
        };
        anchor
            .verify(&update_1, &update_2, TestBlsVerifier)
            .unwrap();
    }

    #[test]
    fn evidence_signed_before_the_latest_period_is_rejected() {
        let chain = SyntheticChain::new();
        let (update_1, update_2) = conflicting_updates(&chain, COMMITTEE_SIZE);

        // Valid against the anchor, signed by the committee of period 0, which the client has left.
        let anchor = Anchor {
            client_state: client_in_period_1(&chain),
            ..Anchor::new(&chain)
        };
        assert_eq!(
            anchor.verify(&update_1, &update_2, TestBlsVerifier),
            Err(EthereumIBCError::MisbehaviourSignedByPastCommittee {
                signature_period: 0,
                latest_period: 1,
            })
        );
        // The same evidence is accepted while the client is still in period 0.
        verify(&chain, &update_1, &update_2, TestBlsVerifier).unwrap();
    }
}
