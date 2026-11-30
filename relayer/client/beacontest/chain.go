// Package beacontest builds a stand-in Ethereum beacon chain for the tests of a
// new Ethereum light client (#599 LC-12): a checkpoint whose bootstrap is proven
// against its block root, and a light client update whose next sync committee is
// proven against its attested header and signed by the checkpoint's committee.
// Only _test.go files import it, so it is never linked into the relayer binary.
//
// The roots come from relayer/client's SSZ code, which its tests check against a
// recorded devnet update; the signing domain and the signatures are computed here.
package beacontest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"math/bits"
	"strconv"
	"testing"

	bls12381 "github.com/consensys/gnark-crypto/ecc/bls12-381"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"

	"relayer/client"
)

// blsSignatureDST is the domain separation tag of the consensus specs' BLS
// signatures (the proof-of-possession ciphersuite).
const blsSignatureDST = "BLS_SIG_BLS12381G2_XMD:SHA-256_SSWU_RO_POP_"

// Spec is the chain the stand-in follows.
type Spec struct {
	GenesisValidatorsRoot        string
	Forks                        client.ForkParameters
	SlotsPerEpoch                uint64
	EpochsPerSyncCommitteePeriod uint64
	SyncCommitteeSize            uint64
}

// ElectraSpec is a chain on Electra from genesis, with no Fulu or Gloas fork
// scheduled and a committee of eight.
func ElectraSpec() Spec {
	notScheduled := client.Fork{Epoch: ^uint64(0), Version: "0x00000000"}
	return Spec{
		GenesisValidatorsRoot: "0x4b4b4b4b4b4b4b4b4b4b4b4b4b4b4b4b4b4b4b4b4b4b4b4b4b4b4b4b4b4b4b4b",
		Forks: client.ForkParameters{
			GenesisForkVersion: "0x00000000",
			Altair:             client.Fork{Version: "0x01000000"},
			Bellatrix:          client.Fork{Version: "0x02000000"},
			Capella:            client.Fork{Version: "0x03000000"},
			Deneb:              client.Fork{Version: "0x04000000"},
			Electra:            client.Fork{Version: "0x05000000"},
			Fulu:               notScheduled,
			Gloas:              notScheduled,
		},
		SlotsPerEpoch:                32,
		EpochsPerSyncCommitteePeriod: 256,
		SyncCommitteeSize:            8,
	}
}

// GloasSpec is ElectraSpec with Fulu at genesis and Gloas at gloasEpoch.
func GloasSpec(gloasEpoch uint64) Spec {
	spec := ElectraSpec()
	spec.Forks.Fulu = client.Fork{Epoch: 0, Version: "0x06000000"}
	spec.Forks.Gloas = client.Fork{Epoch: gloasEpoch, Version: "0x07000000"}
	return spec
}

// ClientState is the part of a client state that the checks read.
func (s Spec) ClientState(latestSlot uint64) *client.EthereumClientState {
	return &client.EthereumClientState{
		EpochsPerSyncCommitteePeriod: s.EpochsPerSyncCommitteePeriod,
		ForkParameters:               s.Forks,
		GenesisValidatorsRoot:        s.GenesisValidatorsRoot,
		LatestSlot:                   latestSlot,
		SecondsPerSlot:               12,
		SlotsPerEpoch:                s.SlotsPerEpoch,
		SyncCommitteeSize:            s.SyncCommitteeSize,
	}
}

// Execution is what the client takes from the checkpoint's execution block.
type Execution struct {
	StateRoot   string
	Timestamp   uint64
	BlockNumber uint64
}

// Chain is one checkpoint of the stand-in chain and the light client update of
// its sync committee period.
type Chain struct {
	Spec           Spec
	CheckpointSlot uint64
	CheckpointRoot string
	Execution      Execution
	Bootstrap      client.BootstrapResponse
	Update         client.LightClientUpdate
	// ExecutionHeaderRLP is the execution block header of a Gloas-format
	// checkpoint, which names the block by hash only: an execution node serves it
	// by that hash. It is nil for a checkpoint that carries its payload header.
	ExecutionHeaderRLP []byte

	current, next []*big.Int
}

// Options shape a chain; NewChain fills in what is left zero.
type Options struct {
	// CheckpointSlot is the slot of the checkpoint block; default 64.
	CheckpointSlot uint64
	// AttestedSlot is the slot of the update's attested header, signed one slot
	// later; default CheckpointSlot + 32.
	AttestedSlot uint64
	// GloasFormat serves the checkpoint header in the Gloas format, which names its
	// execution block by hash only. A checkpoint from the Gloas fork on always is.
	GloasFormat bool
	// Execution is the checkpoint's execution block.
	Execution Execution
}

// NewChain builds a chain whose update every member of the current committee
// signed.
func NewChain(t testing.TB, spec Spec, opts Options) *Chain {
	t.Helper()
	if opts.CheckpointSlot == 0 {
		opts.CheckpointSlot = 64
	}
	if opts.AttestedSlot == 0 {
		opts.AttestedSlot = opts.CheckpointSlot + 32
	}
	if opts.Execution.StateRoot == "" {
		opts.Execution = Execution{StateRoot: "0x" + hex.EncodeToString(seeded("execution state root")), Timestamp: 1606824791, BlockNumber: 100}
	}
	c := &Chain{
		Spec:           spec,
		CheckpointSlot: opts.CheckpointSlot,
		Execution:      opts.Execution,
		current:        secretKeys(1, spec.SyncCommitteeSize),
		next:           secretKeys(2, spec.SyncCommitteeSize),
	}
	gloas := c.isGloasSlot(opts.CheckpointSlot)

	currentCommittee := committee(c.current)
	currentGindex := uint64(86)
	if gloas {
		currentGindex = 2945
	}
	currentBranch, checkpointStateRoot := Branch(mustRoot(t, currentCommittee.HashTreeRoot), currentGindex, "checkpoint state", 0)

	header := client.LightClientHeader{Beacon: client.BeaconBlockHeader{
		Slot:          strconv.FormatUint(opts.CheckpointSlot, 10),
		ProposerIndex: "7",
		ParentRoot:    hexRoot(seeded("checkpoint parent")),
		StateRoot:     hexRoot(checkpointStateRoot[:]),
	}}
	if gloas || opts.GloasFormat {
		blockHash, raw := ExecutionHeaderRLP(t, opts.Execution)
		c.ExecutionHeaderRLP = raw
		gindex, zeros := uint64(812), 2
		if gloas {
			gindex, zeros = 2856, 0
		}
		branch, bodyRoot := Branch(blockHash, gindex, "checkpoint body", zeros)
		header.ExecutionBlockHash = blockHash.Hex()
		header.ExecutionBranch = branch
		header.Beacon.BodyRoot = hexRoot(bodyRoot[:])
	} else {
		execution := ExecutionPayloadHeader(opts.Execution)
		branch, bodyRoot := Branch(mustRoot(t, execution.HashTreeRoot), 25, "checkpoint body", 0)
		header.Execution = execution
		header.ExecutionBranch = branch
		header.Beacon.BodyRoot = hexRoot(bodyRoot[:])
	}
	root := mustRoot(t, header.Beacon.HashTreeRoot)
	c.CheckpointRoot = hexRoot(root[:])
	c.Bootstrap.Data.Header = header
	c.Bootstrap.Data.CurrentSyncCommittee = *currentCommittee
	c.Bootstrap.Data.CurrentSyncCommitteeBranch = currentBranch

	nextCommittee := committee(c.next)
	nextGindex := uint64(87)
	if c.isGloasSlot(opts.AttestedSlot) {
		nextGindex = 2946
	}
	nextBranch, attestedStateRoot := Branch(mustRoot(t, nextCommittee.HashTreeRoot), nextGindex, "attested state", 0)
	c.Update = client.LightClientUpdate{
		AttestedHeader: client.LightClientHeader{Beacon: client.BeaconBlockHeader{
			Slot:          strconv.FormatUint(opts.AttestedSlot, 10),
			ProposerIndex: "9",
			ParentRoot:    hexRoot(seeded("attested parent")),
			StateRoot:     hexRoot(attestedStateRoot[:]),
			BodyRoot:      hexRoot(seeded("attested body")),
		}},
		NextSyncCommittee:       nextCommittee,
		NextSyncCommitteeBranch: nextBranch,
		FinalizedHeader:         copyHeader(header),
		SignatureSlot:           strconv.FormatUint(opts.AttestedSlot+1, 10),
	}
	members := make([]int, spec.SyncCommitteeSize)
	for i := range members {
		members[i] = i
	}
	c.Sign(t, spec.GenesisValidatorsRoot, members...)
	return c
}

// Sign sets the update's sync aggregate: the given members of the current
// committee sign its attested header under the signing domain of
// genesisValidatorsRoot and the fork active one slot before the signature slot.
func (c *Chain) Sign(t testing.TB, genesisValidatorsRoot string, members ...int) {
	t.Helper()
	c.signWith(t, c.current, genesisValidatorsRoot, members...)
}

// SignByNext signs like Sign, but with the next committee's keys: a signature
// that the current committee did not make.
func (c *Chain) SignByNext(t testing.TB, members ...int) {
	t.Helper()
	c.signWith(t, c.next, c.Spec.GenesisValidatorsRoot, members...)
}

// signWith signs like Sign with the given secret keys.
func (c *Chain) signWith(t testing.TB, keys []*big.Int, genesisValidatorsRoot string, members ...int) {
	t.Helper()
	signatureSlot, err := strconv.ParseUint(c.Update.SignatureSlot, 10, 64)
	if err != nil {
		t.Fatalf("signature slot: %v", err)
	}
	forkSlot := max(signatureSlot, 1) - 1
	version := versionAt(c.Spec.Forks, forkSlot/c.Spec.SlotsPerEpoch)
	headerRoot := mustRoot(t, c.Update.AttestedHeader.Beacon.HashTreeRoot)
	signingRoot := sha256.Sum256(append(headerRoot[:], domain(t, version, genesisValidatorsRoot)...))

	bitfield := make([]byte, (c.Spec.SyncCommitteeSize+7)/8)
	sum := new(big.Int)
	for _, member := range members {
		bitfield[member/8] |= 1 << (member % 8)
		sum.Add(sum, keys[member])
	}
	message, err := bls12381.HashToG2(signingRoot[:], []byte(blsSignatureDST))
	if err != nil {
		t.Fatalf("hash to G2: %v", err)
	}
	var signature bls12381.G2Affine
	signature.ScalarMultiplication(&message, sum)
	encoded := signature.Bytes()
	c.Update.SyncAggregate = client.SyncAggregate{
		SyncCommitteeBits:      "0x" + hex.EncodeToString(bitfield),
		SyncCommitteeSignature: "0x" + hex.EncodeToString(encoded[:]),
	}
}

// BootstrapJSON is the chain's answer to light_client/bootstrap/{CheckpointRoot}.
func (c *Chain) BootstrapJSON(t testing.TB) string {
	t.Helper()
	return mustJSON(t, c.Bootstrap)
}

// UpdatesJSON is the chain's answer to light_client/updates for the checkpoint's
// period.
func (c *Chain) UpdatesJSON(t testing.TB) string {
	t.Helper()
	return "[" + mustJSON(t, client.LightClientUpdateResponse{Data: c.Update}) + "]"
}

// Branch builds a Merkle branch proving leaf at gindex, with zeros zero nodes
// first, and returns it with the root it leads to. seed names the tree, so two
// trees built from the same leaf differ.
func Branch(leaf [32]byte, gindex uint64, seed string, zeros int) ([]string, [32]byte) {
	depth := bits.Len64(gindex) - 1
	index := gindex - 1<<depth
	branch := make([]string, 0, zeros+depth)
	for range zeros {
		branch = append(branch, hexRoot(make([]byte, 32)))
	}
	value := leaf
	for i := range depth {
		sibling := [32]byte(seeded(fmt.Sprintf("%s/%d", seed, i)))
		branch = append(branch, hexRoot(sibling[:]))
		if index>>i&1 == 1 {
			value = sha256.Sum256(append(sibling[:], value[:]...))
		} else {
			value = sha256.Sum256(append(value[:], sibling[:]...))
		}
	}
	return branch, value
}

// ExecutionHeaderRLP is the RLP encoding of an execution block header carrying e,
// with the fields of a block from Prague on, and its hash.
func ExecutionHeaderRLP(t testing.TB, e Execution) (common.Hash, []byte) {
	t.Helper()
	withdrawalsHash := common.Hash(seeded("withdrawals"))
	parentBeaconRoot := common.Hash(seeded("parent beacon root"))
	requestsHash := common.Hash(seeded("requests"))
	var blobGasUsed, excessBlobGas uint64
	raw, err := rlp.EncodeToBytes(&types.Header{
		ParentHash:       common.Hash(seeded("execution parent")),
		UncleHash:        types.EmptyUncleHash,
		Coinbase:         common.HexToAddress("0x8943545177806ed17b9f23f0a21ee5948ecaa776"),
		Root:             common.HexToHash(e.StateRoot),
		TxHash:           types.EmptyTxsHash,
		ReceiptHash:      types.EmptyReceiptsHash,
		Difficulty:       new(big.Int),
		Number:           new(big.Int).SetUint64(e.BlockNumber),
		GasLimit:         30_000_000,
		Time:             e.Timestamp,
		MixDigest:        common.Hash(seeded("randao")),
		BaseFee:          big.NewInt(7),
		WithdrawalsHash:  &withdrawalsHash,
		BlobGasUsed:      &blobGasUsed,
		ExcessBlobGas:    &excessBlobGas,
		ParentBeaconRoot: &parentBeaconRoot,
		RequestsHash:     &requestsHash,
	})
	if err != nil {
		t.Fatalf("encode execution header: %v", err)
	}
	return crypto.Keccak256Hash(raw), raw
}

// ExecutionPayloadHeader is a Deneb-layout execution payload header carrying e.
func ExecutionPayloadHeader(e Execution) *client.ExecutionPayloadHeader {
	return &client.ExecutionPayloadHeader{
		ParentHash:       hexRoot(seeded("execution parent")),
		FeeRecipient:     "0x8943545177806ed17b9f23f0a21ee5948ecaa776",
		StateRoot:        e.StateRoot,
		ReceiptsRoot:     hexRoot(seeded("receipts")),
		LogsBloom:        "0x" + hex.EncodeToString(make([]byte, 256)),
		PrevRandao:       hexRoot(seeded("randao")),
		BlockNumber:      strconv.FormatUint(e.BlockNumber, 10),
		GasLimit:         "30000000",
		GasUsed:          "21000",
		Timestamp:        strconv.FormatUint(e.Timestamp, 10),
		ExtraData:        "0x6265616d",
		BaseFeePerGas:    "7",
		BlockHash:        hexRoot(seeded("execution block")),
		TransactionsRoot: hexRoot(seeded("transactions")),
		WithdrawalsRoot:  hexRoot(seeded("withdrawals")),
		BlobGasUsed:      "0",
		ExcessBlobGas:    "0",
	}
}

// copyHeader is a copy of h that shares no memory with it.
func copyHeader(h client.LightClientHeader) client.LightClientHeader {
	c := h
	if h.Execution != nil {
		execution := *h.Execution
		c.Execution = &execution
	}
	c.ExecutionBranch = append([]string(nil), h.ExecutionBranch...)
	return c
}

func (c *Chain) isGloasSlot(slot uint64) bool {
	return slot/c.Spec.SlotsPerEpoch >= c.Spec.Forks.Gloas.Epoch
}

// secretKeys are n deterministic, distinct BLS secret keys.
func secretKeys(seed, n uint64) []*big.Int {
	keys := make([]*big.Int, n)
	for i := range keys {
		keys[i] = new(big.Int).SetBytes(seeded(fmt.Sprintf("secret key %d/%d", seed, i))[:16])
	}
	return keys
}

// committee is the sync committee of the public keys of keys.
func committee(keys []*big.Int) *client.SyncCommittee {
	var aggregate bls12381.G1Jac
	pubkeys := make([]string, len(keys))
	for i, key := range keys {
		var pubkey bls12381.G1Affine
		pubkey.ScalarMultiplicationBase(key)
		encoded := pubkey.Bytes()
		pubkeys[i] = "0x" + hex.EncodeToString(encoded[:])
		aggregate.AddMixed(&pubkey)
	}
	var aggregateKey bls12381.G1Affine
	aggregateKey.FromJacobian(&aggregate)
	encoded := aggregateKey.Bytes()
	return &client.SyncCommittee{Pubkeys: pubkeys, AggregatePubkey: "0x" + hex.EncodeToString(encoded[:])}
}

// domain is compute_domain(DOMAIN_SYNC_COMMITTEE, version, genesisValidatorsRoot).
func domain(t testing.TB, version, genesisValidatorsRoot string) []byte {
	t.Helper()
	versionBytes, err := hex.DecodeString(version[2:])
	if err != nil || len(versionBytes) != 4 {
		t.Fatalf("fork version %q", version)
	}
	root, err := hex.DecodeString(genesisValidatorsRoot[2:])
	if err != nil || len(root) != 32 {
		t.Fatalf("genesis validators root %q", genesisValidatorsRoot)
	}
	forkData := make([]byte, 64)
	copy(forkData, versionBytes)
	copy(forkData[32:], root)
	forkDataRoot := sha256.Sum256(forkData)
	return append([]byte{0x07, 0x00, 0x00, 0x00}, forkDataRoot[:28]...)
}

// versionAt is compute_fork_version.
func versionAt(p client.ForkParameters, epoch uint64) string {
	for _, fork := range []client.Fork{p.Gloas, p.Fulu, p.Electra, p.Deneb, p.Capella, p.Bellatrix, p.Altair} {
		if epoch >= fork.Epoch {
			return fork.Version
		}
	}
	return p.GenesisForkVersion
}

func seeded(label string) []byte {
	sum := sha256.Sum256([]byte("beacontest/" + label))
	return sum[:]
}

func hexRoot(root []byte) string {
	return "0x" + hex.EncodeToString(root)
}

func mustRoot(t testing.TB, hashTreeRoot func() ([32]byte, error)) [32]byte {
	t.Helper()
	root, err := hashTreeRoot()
	if err != nil {
		t.Fatalf("hash tree root: %v", err)
	}
	return root
}

func mustJSON(t testing.TB, v any) string {
	t.Helper()
	encoded, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	return string(encoded)
}
