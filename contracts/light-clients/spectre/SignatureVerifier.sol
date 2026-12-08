// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

import { ISignatureVerifier } from "contracts/light-clients/spectre/interfaces/ISignatureVerifier.sol";
import { Encode } from "contracts/light-clients/spectre/libraries/Encode.sol";
import { IGroth16Verifier } from "contracts/light-clients/spectre/interfaces/IGroth16Verifier.sol";

/// @title SignatureVerifier
/// @notice Hashes the batch witness with SHA-256 and forwards the 32-byte digest
///         packed into two 128-bit public field elements to the per-bucket gnark
///         Groth16 verifier. One verifier must be registered per
///         supported bucket via `setBucket` before `verifyBatchProof` can succeed
///         for that size.
///
///         The proofs are Groth16 over BLS12-381 and the verifiers check them with the
///         EIP-2537 precompiles, so this contract only deploys on a chain that has them
///         (see the constructor).
///
///         As of #199 the witness commitment binds only the common-prefix fields
///         (Type|Height), the vote round, the 32-byte block hash, and the
///         per-slot pubkey + active flag — instead of rebuilding
///         every validator's full canonical vote. The in-circuit Ed25519 verify
///         binds the full signed bytes (timestamp, chainID, part-set header), so
///         dropping them from the on-chain hash costs no security while shrinking
///         both the witness commitment (fewer circuit constraints) and calldata
///         (no per-slot timestamps).
///
///         The in-circuit hash (see relayer/prover/witness/witness.go) reproduces the same
///         byte layout; any drift between this file, witness.go, and
///         BatchCircuit.Define() fails the proof's public-input assertion.
contract SignatureVerifier is ISignatureVerifier {
    /// Witness byte layout (must match relayer/prover/witness/witness.go::encodeWitnessBytes
    /// and BatchCircuit.Define exactly):
    ///   PrefixHead(11) || Round(8) || BlockHash(32)
    ///   || per slot: active(1) || A(32)
    /// PrefixHead = Type(0x08 0x02) || Height(0x11 || sfixed64) — the first 11
    /// bytes of every signer's canonical-vote body. Round = sfixed64 LE, zero
    /// when the round field is absent.
    uint256 internal constant PREFIX_HEAD_LEN = 11;
    uint256 internal constant ROUND_LEN = 8;
    uint256 internal constant WITNESS_HEAD_LEN = PREFIX_HEAD_LEN + ROUND_LEN + 32; // + round + blockHash = 51
    uint256 internal constant WITNESS_SLOT_LEN = 1 + 32; // active + pubkey

    /// Length of the proof `IGroth16Verifier.verifyProof` takes, BLS12-381 uncompressed:
    /// Ar(96) || Bs(192) || Krs(96) || commitments(2 * 96) || commitmentPok(96). The circuit
    /// has two BSB22 commitments, one for the ECIP challenge and one for gnark's emulated
    /// arithmetic, and a single folded proof of knowledge.
    uint256 internal constant PROOF_BYTES_LEN = 672;

    /// EIP-2537 precompiles the generated verifiers call.
    address private constant BLS12_G1MSM = address(0x0c);
    address private constant BLS12_PAIRING_CHECK = address(0x0f);

    address public immutable OWNER;
    /// @notice Per-bucket gnark-generated Groth16 verifier, always called through
    ///         `IGroth16Verifier.verifyProof`. A caller-chosen selector is not stored: one
    ///         naming a non-verifying function (e.g. `compressProof`) accepted any proof (#604).
    mapping(uint16 => address) public buckets;

    /// @notice Emitted when a per-bucket verifier is registered or replaced.
    // solhint-disable-next-line gas-indexed-events
    event BucketSet(uint16 indexed bucket, address verifier);

    error UnknownBucket(uint16 bucket);
    error LengthMismatch();
    error NotOwner();
    error NoVerifierCode(address verifier);
    error VerifierAcceptsJunkProof(address verifier);
    error ZeroOwner();
    error MissingBLS12Precompiles();

    /// @dev Refuses to deploy on a chain without the EIP-2537 precompiles: no proof can be checked
    ///      there. A call to an address with no code succeeds and returns nothing, and a verifier
    ///      that does not check how much came back reads its own input as the result and accepts
    ///      forged proofs. These precompiles arrived with Pectra, so a chain may not have them.
    constructor(address owner) {
        if (owner == address(0)) revert ZeroOwner();
        if (!_hasBLS12Precompiles()) revert MissingBLS12Precompiles();
        OWNER = owner;
    }

    /// @notice Registers the verifier contract for a bucket size.
    /// @dev Registered verifiers MUST revert on invalid proofs. `verifyBatchProof`
    ///      treats a non-reverting staticcall as success, matching gnark-generated
    ///      Solidity verifiers. A verifier that accepts an all-zero proof for inputs
    ///      `[0, 0]` is refused: it does not check proofs.
    function setBucket(uint16 bucket, address verifier) external {
        if (msg.sender != OWNER) revert NotOwner();
        if (verifier.code.length == 0) revert NoVerifierCode(verifier);
        uint256[2] memory zeroInputs = [uint256(0), 0];
        if (_callVerifier(verifier, new bytes(PROOF_BYTES_LEN), zeroInputs)) revert VerifierAcceptsJunkProof(verifier);
        buckets[bucket] = verifier;
        emit BucketSet(bucket, verifier);
    }

    /// @inheritdoc ISignatureVerifier
    function verifyBatchProof(
        uint16 bucket,
        bytes calldata proof,
        bytes32[] calldata pubkeys,
        bool[] calldata active,
        ISignatureVerifier.SharedBlock calldata shared
    )
        external
        view
        override
        returns (bool)
    {
        if (pubkeys.length != bucket || active.length != bucket) revert LengthMismatch();

        address verifier = buckets[bucket];
        if (verifier == address(0)) revert UnknownBucket(bucket);
        if (verifier.code.length == 0) revert NoVerifierCode(verifier);

        bytes32 h = _hashWitness(pubkeys, active, shared);

        uint256[2] memory publicInputs = _digestPublicInputs(h);

        return _callVerifier(verifier, proof, publicInputs);
    }

    /// @dev True iff both precompiles answer as EIP-2537 specifies on the cheapest inputs: zero times
    ///      the point at infinity is a point (128 bytes), and the pairing of two points at infinity is 1.
    function _hasBLS12Precompiles() private view returns (bool) {
        (bool ok, bytes memory out) = BLS12_G1MSM.staticcall(new bytes(160));
        if (!ok || out.length != 128) return false;
        (ok, out) = BLS12_PAIRING_CHECK.staticcall(new bytes(384));
        return ok && out.length == 32 && uint256(bytes32(out)) == 1;
    }

    /// @dev True iff `verifier.verifyProof(proofBytes, inputs)` does not revert.
    function _callVerifier(
        address verifier,
        bytes memory proofBytes,
        uint256[2] memory inputs
    )
        private
        view
        returns (bool ok)
    {
        (ok,) = verifier.staticcall(abi.encodeCall(IGroth16Verifier.verifyProof, (proofBytes, inputs)));
    }

    /// @dev Canonical witness byte layout — must match Go's
    ///      witness.ComputeWitnessHash and BatchCircuit.Define exactly:
    ///        PrefixHead(11) || Round(8) || BlockHash(32)
    ///        || per slot: active(1) || A(32)
    ///      PrefixHead = Type(0x08 0x02) || Height(0x11 || sfixed64(height)) — the
    ///      first 11 bytes of every signer's canonical-vote body. Round is
    ///      sfixed64(round) (LE, all zero when round == 0, where proto omits the
    ///      field); the circuit asserts it equal in every active slot — so one
    ///      proof cannot mix precommits from different rounds — and derives
    ///      round-presence from it to select the block-hash offset (the round
    ///      field shifts BlockID by 9 bytes). BlockHash is the 32-byte BlockID hash. A is hashed so calldata
    ///      pubkey swaps can't misattribute voting power; R/S are bound by the
    ///      in-circuit Ed25519 verify, not here.
    function _hashWitness(
        bytes32[] calldata pubkeys,
        bool[] calldata active,
        ISignatureVerifier.SharedBlock calldata shared
    )
        internal
        pure
        returns (bytes32)
    {
        bytes memory buf = new bytes(WITNESS_HEAD_LEN + pubkeys.length * WITNESS_SLOT_LEN);

        // PrefixHead: Type(0x08 0x02) || Height(0x11 || sfixed64(height)).
        _storeByte(buf, 0, 0x08);
        _storeByte(buf, 1, 0x02);
        _storeByte(buf, 2, 0x11);
        _copyBytes(buf, 3, Encode.encodeSfixed64(int64(shared.height)));

        // Round (8) || BlockHash (32).
        // forge-lint: disable-next-line(unsafe-typecast)
        _copyBytes(buf, PREFIX_HEAD_LEN, Encode.encodeSfixed64(int64(shared.round)));
        _storeBytes32(buf, PREFIX_HEAD_LEN + ROUND_LEN, shared.blockIDHash);

        uint256 offset = WITNESS_HEAD_LEN;
        for (uint256 i = 0; i < pubkeys.length; i++) {
            _storeByte(buf, offset, active[i] ? 1 : 0);
            _storeBytes32(buf, offset + 1, pubkeys[i]);
            offset += WITNESS_SLOT_LEN;
        }
        return sha256(buf);
    }

    function _digestPublicInputs(bytes32 h) internal pure returns (uint256[2] memory publicInputs) {
        uint256 digest = uint256(h);
        publicInputs[0] = digest >> 128;
        publicInputs[1] = digest & type(uint128).max;
    }

    function _storeByte(bytes memory dst, uint256 offset, uint256 value) private pure {
        // solhint-disable-next-line no-inline-assembly
        assembly ("memory-safe") {
            mstore8(add(add(dst, 0x20), offset), value)
        }
    }

    function _storeBytes32(bytes memory dst, uint256 offset, bytes32 value) private pure {
        // solhint-disable-next-line no-inline-assembly
        assembly ("memory-safe") {
            mstore(add(add(dst, 0x20), offset), value)
        }
    }

    function _copyBytes(bytes memory dst, uint256 dstOffset, bytes memory src) private pure returns (uint256) {
        uint256 len;
        // solhint-disable-next-line no-inline-assembly
        assembly ("memory-safe") {
            len := mload(src)
            mcopy(add(add(dst, 0x20), dstOffset), add(src, 0x20), len)
        }
        return dstOffset + len;
    }
}
