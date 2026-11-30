// Checking what a beacon node serves for a new Ethereum light client against the
// root of the block it is served for (#599 LC-12). create-clients-cosmos stores
// the bootstrap's current sync committee and a light client update's next one in
// the 08-wasm client, which from then on accepts what they sign, and takes the
// client's first execution state root, timestamp and block number from the
// bootstrap's execution header. The checks are those a light client makes before
// it trusts a bootstrap (initialize_light_client_store) and a next sync committee
// (validate_light_client_update), in the consensus specs' altair, electra and
// gloas light-client/sync-protocol.md. Generalized indices, fork rules and
// branch normalization follow packages/ethereum/light-client
// (sync_protocol_helpers.rs, trie.rs, verify.rs).
package client

import (
	"fmt"
	"math/bits"
	"strconv"
)

// domainSyncCommittee is DOMAIN_SYNC_COMMITTEE.
var domainSyncCommittee = [4]byte{0x07, 0x00, 0x00, 0x00}

// floorLog2 is the depth of a generalized index.
func floorLog2(gindex uint64) int {
	return bits.Len64(gindex) - 1
}

// versionAt is compute_fork_version: the version of the fork active at epoch.
func (p *ForkParameters) versionAt(epoch uint64) string {
	switch {
	case epoch >= p.Gloas.Epoch:
		return p.Gloas.Version
	case epoch >= p.Fulu.Epoch:
		return p.Fulu.Version
	case epoch >= p.Electra.Epoch:
		return p.Electra.Version
	case epoch >= p.Deneb.Epoch:
		return p.Deneb.Version
	case epoch >= p.Capella.Epoch:
		return p.Capella.Version
	case epoch >= p.Bellatrix.Epoch:
		return p.Bellatrix.Version
	case epoch >= p.Altair.Epoch:
		return p.Altair.Version
	default:
		return p.GenesisForkVersion
	}
}

// epochAtSlot is compute_epoch_at_slot.
func (cs *EthereumClientState) epochAtSlot(slot uint64) uint64 {
	return slot / cs.SlotsPerEpoch
}

// isGloasEpoch reports whether epoch is at or after the Gloas fork.
func (cs *EthereumClientState) isGloasEpoch(epoch uint64) bool {
	return epoch >= cs.ForkParameters.Gloas.Epoch
}

// supportedEpochAtSlot returns the epoch of slot, refusing one before Electra,
// which the light client does not support (verify_supported_fork_at_epoch).
func (cs *EthereumClientState) supportedEpochAtSlot(slot uint64) (uint64, error) {
	epoch := cs.epochAtSlot(slot)
	if epoch < cs.ForkParameters.Electra.Epoch {
		return 0, fmt.Errorf("slot %d is in epoch %d, before the Electra fork at epoch %d, which the light client does not support",
			slot, epoch, cs.ForkParameters.Electra.Epoch)
	}
	return epoch, nil
}

// verifyLightClientHeader is is_valid_light_client_header: the header's execution
// payload header (pre-Gloas format) or execution block hash (Gloas format) is
// proven against its body root, so the execution state root, timestamp and block
// number the client takes from it belong to the block.
func (cs *EthereumClientState) verifyLightClientHeader(header LightClientHeader) error {
	slot, err := strconv.ParseUint(header.Beacon.Slot, 10, 64)
	if err != nil {
		return fmt.Errorf("slot: %w", err)
	}
	epoch, err := cs.supportedEpochAtSlot(slot)
	if err != nil {
		return err
	}
	bodyRoot, err := parseRoot("body root", header.Beacon.BodyRoot)
	if err != nil {
		return err
	}
	switch {
	case header.Execution != nil && header.ExecutionBlockHash == "":
		if cs.isGloasEpoch(epoch) {
			return fmt.Errorf("the header at slot %d carries a full execution payload header, which a block from the Gloas fork on does not have", slot)
		}
		if depth := floorLog2(executionPayloadGindex); len(header.ExecutionBranch) != depth {
			return fmt.Errorf("the execution branch has %d nodes, not %d", len(header.ExecutionBranch), depth)
		}
		leaf, err := header.Execution.HashTreeRoot()
		if err != nil {
			return fmt.Errorf("execution payload header: %w", err)
		}
		if err := isValidNormalizedMerkleBranch(leaf, header.ExecutionBranch, executionPayloadGindex, bodyRoot); err != nil {
			return fmt.Errorf("the execution payload header is not proven against the body root: %w", err)
		}
		return nil
	case header.IsGloasFormat():
		// Every Gloas-format header carries the Gloas-length branch; one from before
		// Gloas starts with zero nodes.
		if depth := floorLog2(executionBlockHashGindexGloas); len(header.ExecutionBranch) != depth {
			return fmt.Errorf("the execution branch has %d nodes, not %d", len(header.ExecutionBranch), depth)
		}
		gindex := executionBlockHashGindexDeneb
		if cs.isGloasEpoch(epoch) {
			gindex = executionBlockHashGindexGloas
		}
		leaf, err := parseRoot("execution block hash", header.ExecutionBlockHash)
		if err != nil {
			return err
		}
		if err := isValidNormalizedMerkleBranch(leaf, header.ExecutionBranch, gindex, bodyRoot); err != nil {
			return fmt.Errorf("the execution block hash is not proven against the body root: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("light client header must set exactly one of execution and execution_block_hash")
	}
}

// verifyCommitteeSize refuses a committee without cs.SyncCommitteeSize members:
// its root would not be the one the branch proves, and the client could not
// match it with a sync aggregate.
func (cs *EthereumClientState) verifyCommitteeSize(name string, committee *SyncCommittee) error {
	if uint64(len(committee.Pubkeys)) != cs.SyncCommitteeSize {
		return fmt.Errorf("the %s sync committee has %d members, not the chain's %d", name, len(committee.Pubkeys), cs.SyncCommitteeSize)
	}
	return nil
}

// VerifyBootstrap checks a light client bootstrap against blockRoot, the root of
// the block it was served for, as initialize_light_client_store does: the
// bootstrap header hashes to blockRoot, its execution header or block hash is
// proven against its body root, and the current sync committee, with
// cs.SyncCommitteeSize members, against its state root. cs supplies the fork
// schedule and the slots per epoch.
func VerifyBootstrap(cs *EthereumClientState, bootstrap *BootstrapResponse, blockRoot string) error {
	header := bootstrap.Data.Header
	want, err := parseRoot("block root", blockRoot)
	if err != nil {
		return err
	}
	got, err := header.Beacon.HashTreeRoot()
	if err != nil {
		return fmt.Errorf("bootstrap header: %w", err)
	}
	if got != want {
		return fmt.Errorf("the bootstrap header hashes to 0x%x, not to the block root %s", got, blockRoot)
	}
	if err := cs.verifyLightClientHeader(header); err != nil {
		return fmt.Errorf("bootstrap header: %w", err)
	}

	slot, err := strconv.ParseUint(header.Beacon.Slot, 10, 64)
	if err != nil {
		return fmt.Errorf("bootstrap header slot: %w", err)
	}
	epoch, err := cs.supportedEpochAtSlot(slot)
	if err != nil {
		return err
	}
	gindex := currentSyncCommitteeGindexElectra
	if cs.isGloasEpoch(epoch) {
		gindex = currentSyncCommitteeGindexGloas
	}
	committee := &bootstrap.Data.CurrentSyncCommittee
	if err := cs.verifyCommitteeSize("current", committee); err != nil {
		return err
	}
	leaf, err := committee.HashTreeRoot()
	if err != nil {
		return fmt.Errorf("current sync committee: %w", err)
	}
	stateRoot, err := parseRoot("bootstrap header state root", header.Beacon.StateRoot)
	if err != nil {
		return err
	}
	if err := isValidNormalizedMerkleBranch(leaf, bootstrap.Data.CurrentSyncCommitteeBranch, gindex, stateRoot); err != nil {
		return fmt.Errorf("the current sync committee is not proven against the bootstrap header's state root: %w", err)
	}
	return nil
}
