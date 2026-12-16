// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

import { Test } from "forge-std/Test.sol";

import { SignatureVerifier } from "contracts/light-clients/spectre/SignatureVerifier.sol";
import { ISignatureVerifier } from "contracts/light-clients/spectre/interfaces/ISignatureVerifier.sol";

/// @title SignatureVerifierBypassTest
/// @notice Locks down the SignatureVerifier code-less-verifier bypass
///         (issue.md: `staticcall` to an EOA / self-destructed address
///         returns `success = true`, silently passing every proof).
///
///         The fix closes the bypass at two layers:
///         (1) `setBucket` rejects code-less addresses (primary defense —
///             prevents the misconfiguration from ever being recorded).
///         (2) `verifyBatchProof` re-checks `verifier.code.length`
///             immediately before the `staticcall` (defense in depth —
///             protects against storage manipulation / future code paths
///             that could plant a code-less address without going through
///             `setBucket`).
contract SignatureVerifierBypassTest is Test {
    /// Harness that exposes the OWNER-gated `setBucket` setter without
    /// requiring an extra deployer actor.
    SignatureVerifierHarness internal wrapper;

    function setUp() public {
        wrapper = new SignatureVerifierHarness(address(this));
    }

    function test_constructor_revertsWhenOwnerIsZero() public {
        vm.expectRevert(SignatureVerifier.ZeroOwner.selector);
        new SignatureVerifierHarness(address(0));
    }

    // ------------------------------------------------------------------
    // The constructor refuses a chain without the EIP-2537 precompiles. There a call to their
    // addresses succeeds and returns nothing, which `mockCall` with empty return data reproduces.
    // ------------------------------------------------------------------

    address internal constant BLS12_G1MSM = address(0x0c);
    address internal constant BLS12_PAIRING_CHECK = address(0x0f);

    /// @notice Control for the tests below: this EVM has both precompiles, and they answer what the
    ///         constructor expects.
    function test_precompilesAnswerTheProbe() public view {
        (bool ok, bytes memory out) = BLS12_G1MSM.staticcall(new bytes(160));
        assertTrue(ok, "BLS12_G1MSM");
        assertEq(out.length, 128, "BLS12_G1MSM returns a point");
        (ok, out) = BLS12_PAIRING_CHECK.staticcall(new bytes(384));
        assertTrue(ok, "BLS12_PAIRING_CHECK");
        assertEq(out, abi.encode(uint256(1)), "the pairing of two points at infinity is 1");
    }

    function test_constructor_revertsWithoutThePrecompiles() public {
        vm.mockCall(BLS12_G1MSM, bytes(""), bytes(""));
        vm.mockCall(BLS12_PAIRING_CHECK, bytes(""), bytes(""));
        vm.expectRevert(SignatureVerifier.MissingBLS12Precompiles.selector);
        new SignatureVerifierHarness(address(this));
    }

    function test_constructor_revertsWithoutTheMsmPrecompile() public {
        vm.mockCall(BLS12_G1MSM, bytes(""), bytes(""));
        vm.expectRevert(SignatureVerifier.MissingBLS12Precompiles.selector);
        new SignatureVerifierHarness(address(this));
    }

    function test_constructor_revertsWithoutThePairingPrecompile() public {
        vm.mockCall(BLS12_PAIRING_CHECK, bytes(""), bytes(""));
        vm.expectRevert(SignatureVerifier.MissingBLS12Precompiles.selector);
        new SignatureVerifierHarness(address(this));
    }

    /// @notice Something else answering at the pairing address is not the precompile either.
    function test_constructor_revertsWhenThePairingAddressAnswersSomethingElse() public {
        vm.mockCall(BLS12_PAIRING_CHECK, bytes(""), abi.encode(uint256(0)));
        vm.expectRevert(SignatureVerifier.MissingBLS12Precompiles.selector);
        new SignatureVerifierHarness(address(this));
    }

    // ------------------------------------------------------------------
    // Layer 1: `setBucket` rejects code-less addresses.
    // ------------------------------------------------------------------

    /// @notice `setBucket` must reject an EOA as the verifier address —
    ///         a `staticcall` to a code-less address would otherwise
    ///         return `success = true` with empty returndata, silently
    ///         passing every proof.
    function test_setBucket_revertsWhenVerifierHasNoCode_eoa() public {
        uint16 bucket = 4;
        address codeless = address(0xBEEF);
        assertEq(codeless.code.length, 0, "precondition: target must be code-less");

        vm.expectRevert(abi.encodeWithSelector(SignatureVerifier.NoVerifierCode.selector, codeless));
        wrapper.setBucket(bucket, codeless);
    }

    /// @notice Same as above for a self-destructed contract: the
    ///         post-mortem address has no code and would otherwise
    ///         trigger the bypass.
    function test_setBucket_revertsWhenVerifierHasNoCode_selfDestructed() public {
        uint16 bucket = 4;
        Destructor d = new Destructor();
        address codeless = address(d);
        assertEq(codeless.code.length, 0, "precondition: SELFDESTRUCT must leave address code-less");

        vm.expectRevert(abi.encodeWithSelector(SignatureVerifier.NoVerifierCode.selector, codeless));
        wrapper.setBucket(bucket, codeless);
    }

    // ------------------------------------------------------------------
    // `setBucket` rejects verifiers that accept a junk proof (#604).
    // ------------------------------------------------------------------

    /// @notice A verifier that never reverts (here: always returns true) accepts every
    ///         proof, so `setBucket` must refuse it.
    function test_setBucket_revertsWhenVerifierAcceptsJunkProof() public {
        address accepting = address(new AcceptAllVerifier());
        vm.expectRevert(abi.encodeWithSelector(SignatureVerifier.VerifierAcceptsJunkProof.selector, accepting));
        wrapper.setBucket(4, accepting);
    }

    /// @notice A contract whose fallback succeeds on any call has the same effect as
    ///         registering a non-verifying function such as `compressProof`.
    function test_setBucket_revertsWhenVerifierFallbackAcceptsAnything() public {
        address fallbackOnly = address(new FallbackOnly());
        vm.expectRevert(abi.encodeWithSelector(SignatureVerifier.VerifierAcceptsJunkProof.selector, fallbackOnly));
        wrapper.setBucket(4, fallbackOnly);
    }

    /// @notice Control: a verifier that rejects the junk proof is registered and emits `BucketSet`.
    function test_setBucket_acceptsVerifierRejectingJunkProof() public {
        address rejecting = address(new RejectAllVerifier());
        vm.expectEmit(address(wrapper));
        emit SignatureVerifier.BucketSet(4, rejecting);
        wrapper.setBucket(4, rejecting);
        assertEq(wrapper.buckets(4), rejecting);
    }

    // ------------------------------------------------------------------
    // Layer 2: `verifyBatchProof` re-checks before the staticcall.
    // ------------------------------------------------------------------

    /// @notice Defense in depth: even if a code-less address somehow ends
    ///         up in the `buckets` mapping (e.g. storage corruption, an
    ///         upgrade that bypasses `setBucket`, a future privileged
    ///         path), `verifyBatchProof` must still refuse to forward
    ///         the call. We simulate storage manipulation by writing the
    ///         address directly via `vm.store`.
    function test_verifyBatchProof_revertsWhenBucketStorageIsCodeless() public {
        uint16 bucket = 4;

        Destructor d = new Destructor();
        address codeless = address(d);
        assertEq(codeless.code.length, 0, "precondition: SELFDESTRUCT must leave address code-less");

        // Plant the code-less verifier directly into the mapping's storage
        // slot, bypassing `setBucket`.
        vm.store(address(wrapper), _bucketSlot(bucket), bytes32(uint256(uint160(codeless))));

        ISignatureVerifier.SharedBlock memory shared =
            ISignatureVerifier.SharedBlock({ height: 1, round: 0, blockIDHash: bytes32(uint256(0x3333)) });

        vm.expectRevert(abi.encodeWithSelector(SignatureVerifier.NoVerifierCode.selector, codeless));
        wrapper.verifyBatchProof(bucket, _zeroProof(), _zeroPubkeys(bucket), _zeroActive(bucket), shared);
    }

    // ------------------------------------------------------------------
    // Control: behavior of the wrapper for other failure modes is intact.
    // ------------------------------------------------------------------

    /// @notice Control: with **no bucket registered at all** the wrapper
    ///         reverts with `UnknownBucket` — guards against a regression
    ///         where the new `NoVerifierCode` check swallows every call.
    function test_verifyBatchProof_revertsWhenBucketUnregistered() public {
        uint16 bucket = 4;
        ISignatureVerifier.SharedBlock memory shared =
            ISignatureVerifier.SharedBlock({ height: 1, round: 0, blockIDHash: bytes32(uint256(0x5555)) });

        vm.expectRevert(abi.encodeWithSelector(SignatureVerifier.UnknownBucket.selector, bucket));
        wrapper.verifyBatchProof(bucket, _zeroProof(), _zeroPubkeys(bucket), _zeroActive(bucket), shared);
    }

    // ------------------------------------------------------------------
    // Helpers
    // ------------------------------------------------------------------

    /// @dev Storage slot of `buckets[bucket]`. The mapping is the first
    ///      state variable of `SignatureVerifier` (slot 0); `OWNER` is
    ///      `immutable` and lives in code, not storage.
    function _bucketSlot(uint16 bucket) private pure returns (bytes32) {
        return keccak256(abi.encode(uint16(bucket), uint256(0)));
    }

    /// @dev A proof of the length the verifiers take, all zero.
    function _zeroProof() private pure returns (bytes memory) {
        return new bytes(672);
    }

    function _zeroPubkeys(uint16 n) private pure returns (bytes32[] memory p) {
        p = new bytes32[](n);
    }

    function _zeroActive(uint16 n) private pure returns (bool[] memory a) {
        a = new bool[](n);
    }
}

contract SignatureVerifierHarness is SignatureVerifier {
    constructor(address owner) SignatureVerifier(owner) { }
}

contract AcceptAllVerifier {
    function verifyProof(bytes calldata, uint256[2] calldata) external pure returns (bool) {
        return true;
    }
}

contract RejectAllVerifier {
    function verifyProof(bytes calldata, uint256[2] calldata) external pure {
        revert("invalid proof");
    }
}

contract FallbackOnly {
    fallback() external { }
}

contract Destructor {
    constructor() {
        // EIP-6780 (Cancun): selfdestruct only deletes the code/account
        // when called in the same transaction the contract was created.
        // Doing it in the constructor guarantees `address(d).code.length == 0`
        // by the time the outer test code resumes.
        selfdestruct(payable(msg.sender));
    }
}
