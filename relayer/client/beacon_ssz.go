// SSZ hash tree roots of what a new Ethereum light client trusts, and the Merkle
// branch check that ties each one to a block root (#599 LC-12). They follow the
// consensus specs (ssz/simple-serialize.md) and give the roots that
// packages/ethereum/types computes with tree_hash.
package client

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math/big"
	"math/bits"
	"strconv"
	"strings"
)

// Generalized indices of the light client's Merkle branches, as in
// packages/ethereum/types/src/consensus/merkle.rs.
const (
	// get_generalized_index(BeaconBlockBody, 'execution_payload'), Capella on.
	executionPayloadGindex uint64 = 25
	// get_generalized_index(BeaconState, 'current_sync_committee') and
	// 'next_sync_committee', Electra and Fulu.
	currentSyncCommitteeGindexElectra uint64 = 86
	nextSyncCommitteeGindexElectra    uint64 = 87
	// The same from Gloas.
	currentSyncCommitteeGindexGloas uint64 = 2945
	nextSyncCommitteeGindexGloas    uint64 = 2946
	// The execution block hash of a Gloas-format light client header: the
	// payload's block_hash in a Deneb body, the payload bid's parent_block_hash in
	// a Gloas body.
	executionBlockHashGindexDeneb uint64 = 812
	executionBlockHashGindexGloas uint64 = 2856
)

// maxExtraDataBytes is MAX_EXTRA_DATA_BYTES, the limit of an execution payload
// header's extra_data.
const maxExtraDataBytes = 32

// hashPair is the SSZ hash of two sibling chunks.
func hashPair(left, right [32]byte) [32]byte {
	var pair [64]byte
	copy(pair[:32], left[:])
	copy(pair[32:], right[:])
	return sha256.Sum256(pair[:])
}

// parseFixedHex decodes value, which must hold exactly size bytes of 0x-prefixed
// hex. name says which value failed.
func parseFixedHex(name, value string, size int) ([]byte, error) {
	if !strings.HasPrefix(value, "0x") {
		return nil, fmt.Errorf("%s %q is not 0x-prefixed hex", name, value)
	}
	raw, err := hex.DecodeString(value[2:])
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if len(raw) != size {
		return nil, fmt.Errorf("%s is %d bytes, not %d", name, len(raw), size)
	}
	return raw, nil
}

// parseRoot decodes a 32-byte root or hash.
func parseRoot(name, value string) ([32]byte, error) {
	var root [32]byte
	raw, err := parseFixedHex(name, value, 32)
	if err != nil {
		return root, err
	}
	copy(root[:], raw)
	return root, nil
}

// uint64Chunk is the SSZ chunk of a uint64 given in decimal, as beacon APIs give
// one.
func uint64Chunk(name, value string) ([32]byte, error) {
	var chunk [32]byte
	n, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return chunk, fmt.Errorf("%s: %w", name, err)
	}
	binary.LittleEndian.PutUint64(chunk[:8], n)
	return chunk, nil
}

// uint256Chunk is the SSZ chunk of a uint256 given in decimal, as beacon APIs give
// one, or in 0x-prefixed hex.
func uint256Chunk(name, value string) ([32]byte, error) {
	var chunk [32]byte
	n, ok := new(big.Int), false
	if strings.HasPrefix(value, "0x") {
		n, ok = n.SetString(value[2:], 16)
	} else {
		n, ok = n.SetString(value, 10)
	}
	if !ok || n.Sign() < 0 || n.BitLen() > 256 {
		return chunk, fmt.Errorf("%s %q is not a uint256", name, value)
	}
	n.FillBytes(chunk[:])
	// FillBytes writes big-endian; SSZ is little-endian.
	for i, j := 0, len(chunk)-1; i < j; i, j = i+1, j-1 {
		chunk[i], chunk[j] = chunk[j], chunk[i]
	}
	return chunk, nil
}

// blsPubkeyRoot is hash_tree_root(BLSPubkey): the two chunks of the 48-byte key.
func blsPubkeyRoot(pubkey []byte) [32]byte {
	var chunk0, chunk1 [32]byte
	copy(chunk0[:], pubkey[:32])
	copy(chunk1[:], pubkey[32:]) // 16 bytes of key + 16 implicit zeros
	return hashPair(chunk0, chunk1)
}

// HashTreeRoot is hash_tree_root(BeaconBlockHeader), the root of the block.
func (h BeaconBlockHeader) HashTreeRoot() ([32]byte, error) {
	var leaves [5][32]byte
	var err error
	if leaves[0], err = uint64Chunk("slot", h.Slot); err != nil {
		return [32]byte{}, err
	}
	if leaves[1], err = uint64Chunk("proposer index", h.ProposerIndex); err != nil {
		return [32]byte{}, err
	}
	if leaves[2], err = parseRoot("parent root", h.ParentRoot); err != nil {
		return [32]byte{}, err
	}
	if leaves[3], err = parseRoot("state root", h.StateRoot); err != nil {
		return [32]byte{}, err
	}
	if leaves[4], err = parseRoot("body root", h.BodyRoot); err != nil {
		return [32]byte{}, err
	}
	return sszMerkleize(leaves[:]), nil
}

// blsPubkeys decodes the committee's member keys.
func (sc *SyncCommittee) blsPubkeys() ([][]byte, error) {
	pubkeys := make([][]byte, len(sc.Pubkeys))
	for i, pubkey := range sc.Pubkeys {
		raw, err := parseFixedHex(fmt.Sprintf("pubkey %d", i), pubkey, 48)
		if err != nil {
			return nil, err
		}
		pubkeys[i] = raw
	}
	return pubkeys, nil
}

// HashTreeRoot is hash_tree_root(SyncCommittee) for a committee of
// len(sc.Pubkeys) members, the leaf a Merkle branch proves against a beacon state
// root. It equals the real root only when that is the chain's
// SYNC_COMMITTEE_SIZE, a power of two.
func (sc *SyncCommittee) HashTreeRoot() ([32]byte, error) {
	pubkeys, err := sc.blsPubkeys()
	if err != nil {
		return [32]byte{}, err
	}
	aggregate, err := parseFixedHex("aggregate pubkey", sc.AggregatePubkey, 48)
	if err != nil {
		return [32]byte{}, err
	}
	return hashPair(sszTreeHashBLSPubkeys(pubkeys), blsPubkeyRoot(aggregate)), nil
}

// HashTreeRoot is hash_tree_root(ExecutionPayloadHeader) in the layout of Deneb,
// which Electra and Fulu keep: the leaf that the execution branch of a
// pre-Gloas-format light client header proves against its body root
// (get_lc_execution_root). RequestsHash is not part of it.
func (e *ExecutionPayloadHeader) HashTreeRoot() ([32]byte, error) {
	var leaves [17][32]byte
	var err error
	roots := []struct {
		index int
		name  string
		value string
	}{
		{0, "parent hash", e.ParentHash},
		{2, "state root", e.StateRoot},
		{3, "receipts root", e.ReceiptsRoot},
		{5, "prev randao", e.PrevRandao},
		{12, "block hash", e.BlockHash},
		{13, "transactions root", e.TransactionsRoot},
		{14, "withdrawals root", e.WithdrawalsRoot},
	}
	for _, root := range roots {
		if leaves[root.index], err = parseRoot(root.name, root.value); err != nil {
			return [32]byte{}, err
		}
	}
	numbers := []struct {
		index int
		name  string
		value string
	}{
		{6, "block number", e.BlockNumber},
		{7, "gas limit", e.GasLimit},
		{8, "gas used", e.GasUsed},
		{9, "timestamp", e.Timestamp},
		{15, "blob gas used", e.BlobGasUsed},
		{16, "excess blob gas", e.ExcessBlobGas},
	}
	for _, number := range numbers {
		if leaves[number.index], err = uint64Chunk(number.name, number.value); err != nil {
			return [32]byte{}, err
		}
	}

	feeRecipient, err := parseFixedHex("fee recipient", e.FeeRecipient, 20)
	if err != nil {
		return [32]byte{}, err
	}
	copy(leaves[1][:], feeRecipient)

	// ByteVector[BYTES_PER_LOGS_BLOOM]: eight chunks.
	bloom, err := parseFixedHex("logs bloom", e.LogsBloom, 256)
	if err != nil {
		return [32]byte{}, err
	}
	bloomChunks := make([][32]byte, 8)
	for i := range bloomChunks {
		copy(bloomChunks[i][:], bloom[32*i:])
	}
	leaves[4] = sszMerkleize(bloomChunks)

	// ByteList[MAX_EXTRA_DATA_BYTES]: at most one chunk, mixed in with its length.
	if !strings.HasPrefix(e.ExtraData, "0x") {
		return [32]byte{}, fmt.Errorf("extra data %q is not 0x-prefixed hex", e.ExtraData)
	}
	extraData, err := hex.DecodeString(e.ExtraData[2:])
	if err != nil {
		return [32]byte{}, fmt.Errorf("extra data: %w", err)
	}
	if len(extraData) > maxExtraDataBytes {
		return [32]byte{}, fmt.Errorf("extra data is %d bytes, more than %d", len(extraData), maxExtraDataBytes)
	}
	var extraDataChunk, extraDataLength [32]byte
	copy(extraDataChunk[:], extraData)
	binary.LittleEndian.PutUint64(extraDataLength[:8], uint64(len(extraData)))
	leaves[10] = hashPair(extraDataChunk, extraDataLength)

	if leaves[11], err = uint256Chunk("base fee per gas", e.BaseFeePerGas); err != nil {
		return [32]byte{}, err
	}
	return sszMerkleize(leaves[:]), nil
}

// isValidNormalizedMerkleBranch is is_valid_normalized_merkle_branch: branch
// proves leaf at gindex below root. A branch longer than the depth of gindex
// starts with zero nodes, as one of an earlier fork does once normalized to a
// later fork's depth.
func isValidNormalizedMerkleBranch(leaf [32]byte, branch []string, gindex uint64, root [32]byte) error {
	depth := bits.Len64(gindex) - 1
	index := gindex - 1<<depth
	if len(branch) < depth {
		return fmt.Errorf("the branch has %d nodes, fewer than the %d of generalized index %d", len(branch), depth, gindex)
	}
	extra := len(branch) - depth
	value := leaf
	for i, node := range branch {
		hash, err := parseRoot(fmt.Sprintf("branch node %d", i), node)
		if err != nil {
			return err
		}
		if i < extra {
			if hash != [32]byte{} {
				return fmt.Errorf("branch node %d is not zero, but the branch has %d nodes more than its depth %d", i, extra, depth)
			}
			continue
		}
		if index>>(i-extra)&1 == 1 {
			value = hashPair(hash, value)
		} else {
			value = hashPair(value, hash)
		}
	}
	if value != root {
		return fmt.Errorf("the branch leads to root 0x%x, not 0x%x", value, root)
	}
	return nil
}
