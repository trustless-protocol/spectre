// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

import { Test } from "forge-std/Test.sol";

import { SignatureVerifier } from "contracts/light-clients/spectre/SignatureVerifier.sol";
import { ISignatureVerifier } from "contracts/light-clients/spectre/interfaces/ISignatureVerifier.sol";
import { Groth16Verifier_N4 } from "contracts/verifiers/Groth16Verifier_N4.sol";

/// @title Groth16OnchainProofTest
/// @notice Runs a real proof of the batch circuit through `SignatureVerifier.verifyBatchProof` and the
///         generated `Groth16Verifier_N4`, the end-to-end check that the contract side agrees with the
///         prover on the proof: Groth16 over BLS12-381, `Ar || Bs || Krs || C0 || C1 || PoK` uncompressed,
///         672 bytes, two BSB22 commitments and one folded proof of knowledge.
///
///         The proof comes from the smoke test of spectre-prover's `cmd/setup-circuits`, written by
///         `scripts/solidity/build-prover-artifacts.sh` to `.artifacts/solidity/prover/onchain_fixture_n4.json`
///         together with the verifier. Both are git-ignored and belong to one randomized setup, so the
///         fixture carries the SHA-256 of its verifier: with no fixture, or one of another verifier, the
///         tests skip instead of failing. Every tampered-input test must see `false` from a valid-shaped
///         call, not a revert: `verifyBatchProof` returns the verifier's `staticcall` result.
contract Groth16OnchainProofTest is Test {
    string internal constant FIXTURE = ".artifacts/solidity/prover/onchain_fixture_n4.json";
    string internal constant VERIFIER_SOURCE = "contracts/verifiers/Groth16Verifier_N4.sol";
    uint16 internal constant BUCKET = 4;

    /// @dev Layout of the proof. A coordinate is 48 bytes big-endian and a point is x then y; a coordinate
    ///      of the G2 point Bs is its A1 half then its A0 half.
    uint256 internal constant PROOF_LEN = 672;
    uint256 internal constant COORD = 48;
    uint256 internal constant G1 = 2 * COORD;
    uint256 internal constant AR = 0;
    uint256 internal constant BS = 96;
    uint256 internal constant KRS = 288;
    uint256 internal constant C0 = 384;
    uint256 internal constant C1 = 480;
    uint256 internal constant POK = 576;

    /// @dev BLS12-381 base field modulus p, its high 16 bytes and its low 32. `(x, p - y)` is the negation
    ///      of the point `(x, y)`: still on the curve and in the subgroup, but another point.
    uint256 internal constant P_HI = 0x1a0111ea397fe69a4b1ba7b6434bacd7;
    uint256 internal constant P_LO = 0x64774b84f38512bf6730d2a0f6b0f6241eabfffeb153ffffb9feffffffffaaab;

    /// @dev A point T of small order: on the curve, not the point at infinity, and outside the subgroup
    ///      G1 (BLS12-381's G1 has a cofactor; r * (4, sqrt(4^3 + 4)) is such a point). T pairs to 1 with
    ///      every G2 point, so `X + T` satisfies each pairing equation `X` satisfies.
    uint256 internal constant T_X_HI = 0x0ccd40884cb1834492efbd0149a41453;
    uint256 internal constant T_X_LO = 0x5890f30477f9535103082ff438ca13d7f7e36e2f1d15dd8ca30397f12170831a;
    uint256 internal constant T_Y_HI = 0x157112d2c2dfffc1f042dd01e9cc104f;
    uint256 internal constant T_Y_LO = 0x0609ada5f5fb621f5eb44c9b1b3174267681bbdea41aacc3af76740445774b94;

    /// @dev EIP-2537 precompiles: G1 addition (used here only, to build a test vector), and the two the
    ///      verifier calls.
    address internal constant BLS12_G1ADD = address(0x0b);
    address internal constant BLS12_G1MSM = address(0x0c);
    address internal constant BLS12_PAIRING_CHECK = address(0x0f);

    /// @dev A call the verifier rejects at a pairing equation costs about as much as one it accepts, a few
    ///      hundred thousand gas. A call rejected because a precompile refused a point burns all the gas it
    ///      was given, about a billion in a test. Anything under this ceiling was rejected by a pairing.
    uint256 internal constant PAIRING_REJECTION_GAS_CEILING = 2_000_000;

    SignatureVerifier internal signatureVerifier;

    bytes internal proof;
    bytes32[] internal pubkeys;
    bool[] internal active;
    ISignatureVerifier.SharedBlock internal shared;

    function setUp() public {
        string memory json;
        try vm.readFile(FIXTURE) returns (string memory contents) {
            json = contents;
        } catch {
            vm.skip(true, "no on-chain fixture: run scripts/solidity/build-prover-artifacts.sh --force");
            return;
        }
        if (vm.parseJsonBytes32(json, ".verifierSha256") != sha256(bytes(vm.readFile(VERIFIER_SOURCE)))) {
            vm.skip(true, "the fixture belongs to another Groth16Verifier_N4: regenerate the artifacts");
            return;
        }

        assertTrue(vm.keyExistsJson(json, ".curve"), "the fixture names no curve: regenerate the artifacts");
        assertEq(vm.parseJsonString(json, ".curve"), "bls12-381", "curve");
        proof = vm.parseJsonBytes(json, ".proof");
        assertEq(proof.length, PROOF_LEN, "proof length");
        pubkeys = vm.parseJsonBytes32Array(json, ".pubkeys");
        active = vm.parseJsonBoolArray(json, ".active");
        assertEq(pubkeys.length, BUCKET, "pubkeys");
        assertEq(active.length, BUCKET, "active");

        // PrefixHead = 0x08 0x02 0x11 || sfixed64(height); Round = sfixed64(round). Both little-endian.
        bytes memory prefixHead = vm.parseJsonBytes(json, ".prefixHead");
        bytes memory round = vm.parseJsonBytes(json, ".round");
        uint64 height;
        uint64 roundValue;
        for (uint256 i = 0; i < 8; i++) {
            height |= uint64(uint8(prefixHead[3 + i])) << uint64(8 * i);
            roundValue |= uint64(uint8(round[i])) << uint64(8 * i);
        }
        shared = ISignatureVerifier.SharedBlock({
            height: height, round: roundValue, blockIDHash: vm.parseJsonBytes32(json, ".blockHash")
        });

        signatureVerifier = new SignatureVerifier(address(this));
        Groth16Verifier_N4 verifier = new Groth16Verifier_N4();
        signatureVerifier.setBucket(BUCKET, address(verifier));
    }

    function _verify() internal view returns (bool) {
        return signatureVerifier.verifyBatchProof(BUCKET, proof, pubkeys, active, shared);
    }

    /// @dev Asserts the call is rejected, and by a pairing equation: see PAIRING_REJECTION_GAS_CEILING.
    function _assertRejectedByPairing(string memory what) internal view {
        uint256 gasBefore = gasleft();
        bool accepted = _verify();
        uint256 gasUsed = gasBefore - gasleft();
        assertFalse(accepted, what);
        assertLt(gasUsed, PAIRING_REJECTION_GAS_CEILING, "rejected by point validation, not by a pairing equation");
    }

    // ------------------------------------------------------------------
    // The honest proof
    // ------------------------------------------------------------------

    function test_acceptsTheSmokeProof() public view {
        assertTrue(_verify(), "the smoke proof must verify on-chain");
    }

    /// @notice What one verification costs through `SignatureVerifier`, logged for the record.
    function test_gasOfTheSmokeProof() public {
        uint256 gasBefore = gasleft();
        bool accepted = _verify();
        uint256 gasUsed = gasBefore - gasleft();
        assertTrue(accepted, "the smoke proof must verify on-chain");
        emit log_named_uint("verifyBatchProof gas", gasUsed);
        assertLt(gasUsed, PAIRING_REJECTION_GAS_CEILING, "an accepted proof costs a few hundred thousand gas");
    }

    /// @notice A proof of any other length is refused, the 448 bytes of the BN254 layout included.
    function test_rejectsAProofOfAnotherLength() public {
        bytes memory honest = proof;
        uint256[4] memory lengths = [uint256(0), 448, PROOF_LEN - 1, PROOF_LEN + 1];
        for (uint256 i = 0; i < lengths.length; i++) {
            bytes memory other = new bytes(lengths[i]);
            for (uint256 j = 0; j < other.length && j < honest.length; j++) {
                other[j] = honest[j];
            }
            proof = other;
            _assertRejectedByPairing("a proof of another length was accepted");
        }
    }

    // ------------------------------------------------------------------
    // The second commitment is checked, not ignored
    // ------------------------------------------------------------------

    function test_rejectsSwappedCommitments() public {
        bytes memory p = proof;
        for (uint256 i = 0; i < G1; i++) {
            (p[C0 + i], p[C1 + i]) = (p[C1 + i], p[C0 + i]);
        }
        proof = p;
        assertFalse(_verify(), "C0 and C1 swapped");
    }

    function test_rejectsSecondCommitmentReplacedByTheFirst() public {
        bytes memory p = proof;
        for (uint256 i = 0; i < G1; i++) {
            p[C1 + i] = p[C0 + i];
        }
        proof = p;
        assertFalse(_verify(), "C1 := C0");
    }

    // ------------------------------------------------------------------
    // Every coordinate of the proof is bound. A tampered value is usually not a curve point, and the precompile
    // then burns the gas it was given: one tampered coordinate per test keeps each call within the test's gas.
    // ------------------------------------------------------------------

    function _assertRejectsTamperedCoordinate(uint256 at) internal {
        proof[at + COORD - 1] = proof[at + COORD - 1] ^ 0x01;
        assertFalse(_verify(), "tampered coordinate accepted");
    }

    function test_rejectsTamperedArX() public {
        _assertRejectsTamperedCoordinate(AR);
    }

    function test_rejectsTamperedArY() public {
        _assertRejectsTamperedCoordinate(AR + COORD);
    }

    function test_rejectsTamperedBsXA1() public {
        _assertRejectsTamperedCoordinate(BS);
    }

    function test_rejectsTamperedBsXA0() public {
        _assertRejectsTamperedCoordinate(BS + COORD);
    }

    function test_rejectsTamperedBsYA1() public {
        _assertRejectsTamperedCoordinate(BS + 2 * COORD);
    }

    function test_rejectsTamperedBsYA0() public {
        _assertRejectsTamperedCoordinate(BS + 3 * COORD);
    }

    function test_rejectsTamperedKrsX() public {
        _assertRejectsTamperedCoordinate(KRS);
    }

    function test_rejectsTamperedKrsY() public {
        _assertRejectsTamperedCoordinate(KRS + COORD);
    }

    function test_rejectsTamperedFirstCommitmentX() public {
        _assertRejectsTamperedCoordinate(C0);
    }

    function test_rejectsTamperedFirstCommitmentY() public {
        _assertRejectsTamperedCoordinate(C0 + COORD);
    }

    function test_rejectsTamperedSecondCommitmentX() public {
        _assertRejectsTamperedCoordinate(C1);
    }

    function test_rejectsTamperedSecondCommitmentY() public {
        _assertRejectsTamperedCoordinate(C1 + COORD);
    }

    function test_rejectsTamperedCommitmentPokX() public {
        _assertRejectsTamperedCoordinate(POK);
    }

    function test_rejectsTamperedCommitmentPokY() public {
        _assertRejectsTamperedCoordinate(POK + COORD);
    }

    // ------------------------------------------------------------------
    // A valid point with the wrong value is rejected too. The tests above mostly stop at point validation.
    // Negating y keeps a point on its curve and in its subgroup, so the precompiles accept it and a pairing
    // equation has to refuse it.
    // ------------------------------------------------------------------

    function test_rejectsNegatedFirstCommitment() public {
        _negate(C0 + COORD);
        _assertRejectedByPairing("-C0 accepted");
    }

    function test_rejectsNegatedSecondCommitment() public {
        _negate(C1 + COORD);
        _assertRejectedByPairing("-C1 accepted");
    }

    function test_rejectsNegatedCommitmentPok() public {
        _negate(POK + COORD);
        _assertRejectedByPairing("-PoK accepted");
    }

    function test_rejectsNegatedAr() public {
        _negate(AR + COORD);
        _assertRejectedByPairing("-Ar accepted");
    }

    function test_rejectsNegatedBs() public {
        _negate(BS + 2 * COORD);
        _negate(BS + 3 * COORD);
        _assertRejectedByPairing("-Bs accepted");
    }

    function test_rejectsNegatedKrs() public {
        _negate(KRS + COORD);
        _assertRejectedByPairing("-Krs accepted");
    }

    // ------------------------------------------------------------------
    // What only BLS12-381 has: a second encoding of a coordinate, and curve points outside the subgroup.
    // Either would give a second valid proof of the same statement. The precompiles refuse both.
    // ------------------------------------------------------------------

    /// @notice `y + p` is the same field element as `y` and still fits in 48 bytes.
    function test_rejectsACoordinateThatIsNotReduced() public {
        (uint256 hi, uint256 lo) = _coord(AR + COORD);
        unchecked {
            uint256 sumLo = lo + P_LO;
            _setCoord(AR + COORD, hi + P_HI + (sumLo < lo ? 1 : 0), sumLo);
        }
        assertFalse(_verify(), "Ar with y + p accepted");
    }

    /// @notice `Krs + T` satisfies the Groth16 pairing equation, so only the subgroup check refuses it.
    function test_rejectsKrsMovedOutOfTheSubgroup() public {
        _addSmallOrderPoint(KRS);
        assertFalse(_verify(), "Krs + T accepted");
    }

    /// @notice The same for the proof of knowledge and its pairing equation.
    function test_rejectsCommitmentPokMovedOutOfTheSubgroup() public {
        _addSmallOrderPoint(POK);
        assertFalse(_verify(), "PoK + T accepted");
    }

    function test_rejectsSecondCommitmentMovedOutOfTheSubgroup() public {
        _addSmallOrderPoint(C1);
        assertFalse(_verify(), "C1 + T accepted");
    }

    // ------------------------------------------------------------------
    // A chain without the EIP-2537 precompiles. A call to their addresses succeeds there and returns
    // nothing, which `mockCall` with empty return data reproduces. Nothing may verify: gnark's verifier
    // used to read its own input back as the result of the pairing and accept a proof of 0x01 bytes.
    // ------------------------------------------------------------------

    function _removePrecompiles() internal {
        vm.mockCall(BLS12_G1MSM, bytes(""), bytes(""));
        vm.mockCall(BLS12_PAIRING_CHECK, bytes(""), bytes(""));
    }

    function test_withoutThePrecompilesTheSmokeProofIsRejected() public {
        _removePrecompiles();
        _assertRejectedByPairing("accepted a proof that nothing checked");
    }

    function test_withoutThePrecompilesAProofOfOnesIsRejected() public {
        bytes memory junk = new bytes(PROOF_LEN);
        for (uint256 i = 0; i < PROOF_LEN; i++) {
            junk[i] = 0x01;
        }
        proof = junk;
        _removePrecompiles();
        _assertRejectedByPairing("accepted a forged proof");
    }

    function test_withoutThePrecompilesAZeroProofIsRejected() public {
        proof = new bytes(PROOF_LEN);
        _removePrecompiles();
        _assertRejectedByPairing("accepted a forged proof");
    }

    // ------------------------------------------------------------------
    // The public input is bound
    // ------------------------------------------------------------------

    function test_rejectsFlippedActiveFlag() public {
        active[0] = !active[0];
        assertFalse(_verify(), "active flag flipped");
    }

    function test_rejectsSwappedPubkey() public {
        pubkeys[0] = pubkeys[1];
        assertFalse(_verify(), "pubkey swapped");
    }

    function test_rejectsOtherHeight() public {
        shared.height += 1;
        assertFalse(_verify(), "height changed");
    }

    function test_rejectsOtherRound() public {
        shared.round += 1;
        assertFalse(_verify(), "round changed");
    }

    function test_rejectsOtherBlockHash() public {
        shared.blockIDHash = ~shared.blockIDHash;
        assertFalse(_verify(), "block hash changed");
    }

    // ------------------------------------------------------------------
    // Coordinates
    // ------------------------------------------------------------------

    /// @dev The coordinate at byte `at` of the proof, as its high 16 bytes and its low 32.
    function _coord(uint256 at) internal view returns (uint256 hi, uint256 lo) {
        bytes memory p = proof;
        // solhint-disable-next-line no-inline-assembly
        assembly ("memory-safe") {
            hi := shr(128, mload(add(add(p, 0x20), at)))
            lo := mload(add(add(p, 0x30), at))
        }
    }

    function _setCoord(uint256 at, uint256 hi, uint256 lo) internal {
        bytes memory p = proof;
        // solhint-disable-next-line no-inline-assembly
        assembly ("memory-safe") {
            // The first store also writes 16 bytes of the low half, which the second one overwrites.
            mstore(add(add(p, 0x20), at), shl(128, hi))
            mstore(add(add(p, 0x30), at), lo)
        }
        proof = p;
    }

    /// @dev Replaces the coordinate y at byte `at` with p - y.
    function _negate(uint256 at) internal {
        (uint256 hi, uint256 lo) = _coord(at);
        unchecked {
            _setCoord(at, P_HI - hi - (lo > P_LO ? 1 : 0), P_LO - lo);
        }
    }

    /// @dev Replaces the G1 point at byte `at` with itself plus T. BLS12_G1ADD does not check the subgroup.
    function _addSmallOrderPoint(uint256 at) internal {
        (uint256 xHi, uint256 xLo) = _coord(at);
        (uint256 yHi, uint256 yLo) = _coord(at + COORD);
        (bool ok, bytes memory sum) =
            BLS12_G1ADD.staticcall(abi.encode(xHi, xLo, yHi, yLo, T_X_HI, T_X_LO, T_Y_HI, T_Y_LO));
        assertTrue(ok, "BLS12_G1ADD");
        assertEq(sum.length, 128, "BLS12_G1ADD returns a point");
        (xHi, xLo, yHi, yLo) = abi.decode(sum, (uint256, uint256, uint256, uint256));
        _setCoord(at, xHi, xLo);
        _setCoord(at + COORD, yHi, yLo);
    }
}
