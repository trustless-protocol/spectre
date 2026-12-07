// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

import { Test } from "forge-std/Test.sol";

import { Membership } from "contracts/light-clients/spectre/modules/Membership.sol";
import { IMembershipMsgs } from "contracts/light-clients/spectre/messages/IMembershipMsgs.sol";

contract MembershipSpecConformanceHarness is Membership {
    function exposedCheckExistenceProof(
        IMembershipMsgs.ExistenceProof memory proof,
        IMembershipMsgs.ProofSpec memory spec
    )
        external
        view
    {
        checkExistenceProof(proof, spec);
    }

    function exposedHashData(bytes memory data, IMembershipMsgs.HashOp hashOp) external pure returns (bytes32) {
        return hashData(data, hashOp);
    }

    function exposedKeyForComparison(
        bytes memory key,
        bool prehash,
        IMembershipMsgs.HashOp prehashOp
    )
        external
        pure
        returns (bytes memory)
    {
        return keyForComparison(key, prehash, prehashOp);
    }

    function exposedEnsureRightMost(
        IMembershipMsgs.InnerSpec memory innerSpec,
        IMembershipMsgs.InnerOp[] memory path
    )
        external
        view
    {
        ensureRightMost(innerSpec, path, path.length);
    }
}

/// @notice Places where Membership.sol accepted a proof shape, or read a spec, differently from the
///         ics23 reference implementation (#599 MB-02 to MB-07). None is reachable with a valid root
///         under the two shipped specs; each test pins the reference behaviour.
contract MembershipSpecConformanceTest is Test {
    MembershipSpecConformanceHarness internal m;

    function setUp() public {
        m = new MembershipSpecConformanceHarness();
    }

    /// @dev An IAVL inner op whose child is the left one: height, size 1, version 1 (zigzag
    ///      varints), the length prefix of the child hash, and the right sibling in the suffix.
    function _iavlInnerOp(uint8 height) internal pure returns (IMembershipMsgs.InnerOp memory) {
        return IMembershipMsgs.InnerOp({
            hashOp: IMembershipMsgs.HashOp.SHA256,
            prefix: abi.encodePacked(uint8(height * 2), hex"020220"),
            suffix: abi.encodePacked(hex"20", bytes32(uint256(0xB0B)))
        });
    }

    function _iavlProof(uint8[] memory heights) internal pure returns (IMembershipMsgs.ExistenceProof memory) {
        IMembershipMsgs.InnerOp[] memory path = new IMembershipMsgs.InnerOp[](heights.length);
        for (uint256 i = 0; i < heights.length; i++) {
            path[i] = _iavlInnerOp(heights[i]);
        }
        return IMembershipMsgs.ExistenceProof({
            key: bytes("key"),
            value: bytes("value"),
            leaf: IMembershipMsgs.LeafOp({
                hashOp: IMembershipMsgs.HashOp.SHA256,
                prehashKey: IMembershipMsgs.HashOp.NO_HASH,
                prehashValue: IMembershipMsgs.HashOp.SHA256,
                prefix: hex"000202"
            }),
            path: path
        });
    }

    // ---------------------------------------------------------------------------------------------
    // MB-02: the height of an IAVL inner op is at least its distance from the leaf

    function test_iavlInnerOp_acceptsHeightEqualToItsDistanceFromTheLeaf() public view {
        uint8[] memory heights = new uint8[](3);
        (heights[0], heights[1], heights[2]) = (1, 2, 3);
        m.exposedCheckExistenceProof(_iavlProof(heights), m.iavlSpec());
    }

    function test_iavlInnerOp_acceptsHeightAboveItsDistanceFromTheLeaf() public view {
        // An unbalanced tree: the sibling subtrees are deeper than this path.
        uint8[] memory heights = new uint8[](3);
        (heights[0], heights[1], heights[2]) = (2, 3, 5);
        m.exposedCheckExistenceProof(_iavlProof(heights), m.iavlSpec());
    }

    function test_iavlInnerOp_rejectsHeightBelowItsDistanceFromTheLeaf() public {
        // The second inner op is two levels above the leaf and claims height 1.
        uint8[] memory heights = new uint8[](2);
        (heights[0], heights[1]) = (1, 1);
        IMembershipMsgs.ExistenceProof memory proof = _iavlProof(heights);
        IMembershipMsgs.ProofSpec memory spec = m.iavlSpec();

        vm.expectRevert(Membership.InvalidIavlPrefixHeight.selector);
        m.exposedCheckExistenceProof(proof, spec);
    }

    function test_iavlInnerOp_rejectsHeightZeroForTheFirstInnerOp() public {
        uint8[] memory heights = new uint8[](1);
        heights[0] = 0;
        IMembershipMsgs.ExistenceProof memory proof = _iavlProof(heights);
        IMembershipMsgs.ProofSpec memory spec = m.iavlSpec();

        vm.expectRevert(Membership.InvalidIavlPrefixHeight.selector);
        m.exposedCheckExistenceProof(proof, spec);
    }

    // ---------------------------------------------------------------------------------------------
    // MB-03: NO_HASH is not a hash

    function test_hashData_revertsOnNoHash() public {
        // 40 bytes: returning the input meant returning its first 32.
        bytes memory preimage = abi.encodePacked(bytes32(uint256(0xA11CE)), bytes8(0x0102030405060708));

        vm.expectRevert(Membership.UnsupportedHashOp.selector);
        m.exposedHashData(preimage, IMembershipMsgs.HashOp.NO_HASH);
    }

    function test_hashData_hashesWithSha256AndKeccak256() public view {
        bytes memory preimage = bytes("preimage");
        assertEq(m.exposedHashData(preimage, IMembershipMsgs.HashOp.SHA256), sha256(preimage));
        assertEq(m.exposedHashData(preimage, IMembershipMsgs.HashOp.KECCAK256), keccak256(preimage));
    }

    function test_keyForComparison_leavesTheKeyUnchangedForNoHash() public view {
        // Longer and shorter than 32 bytes: neither is cut or padded to a word.
        bytes memory long = abi.encodePacked(bytes32(uint256(0xA11CE)), bytes8(0x0102030405060708));
        bytes memory short = bytes("key");

        assertEq(m.exposedKeyForComparison(long, true, IMembershipMsgs.HashOp.NO_HASH), long);
        assertEq(m.exposedKeyForComparison(short, true, IMembershipMsgs.HashOp.NO_HASH), short);
    }

    function test_keyForComparison_hashesOnlyWhenTheSpecAsksForIt() public view {
        bytes memory key = bytes("key");

        assertEq(m.exposedKeyForComparison(key, false, IMembershipMsgs.HashOp.SHA256), key);
        assertEq(m.exposedKeyForComparison(key, true, IMembershipMsgs.HashOp.SHA256), abi.encodePacked(sha256(key)));
    }

    // ---------------------------------------------------------------------------------------------
    // MB-04: each depth bound applies on its own

    function _tendermintProof(uint256 depth) internal view returns (IMembershipMsgs.ExistenceProof memory) {
        IMembershipMsgs.ProofSpec memory spec = m.tendermintSpec();
        IMembershipMsgs.InnerOp[] memory path = new IMembershipMsgs.InnerOp[](depth);
        for (uint256 i = 0; i < depth; i++) {
            path[i] = IMembershipMsgs.InnerOp({ hashOp: IMembershipMsgs.HashOp.SHA256, prefix: hex"01", suffix: "" });
        }
        return
            IMembershipMsgs.ExistenceProof({ key: bytes("key"), value: bytes("value"), leaf: spec.leafOp, path: path });
    }

    function _tendermintSpec(
        uint32 minDepth,
        uint32 maxDepth
    )
        internal
        view
        returns (IMembershipMsgs.ProofSpec memory spec)
    {
        spec = m.tendermintSpec();
        spec.minDepth = minDepth;
        spec.maxDepth = maxDepth;
    }

    function test_depth_maxDepthAppliesWhenMinDepthIsUnset() public {
        IMembershipMsgs.ProofSpec memory spec = _tendermintSpec(0, 2);
        m.exposedCheckExistenceProof(_tendermintProof(0), spec);
        m.exposedCheckExistenceProof(_tendermintProof(2), spec);

        IMembershipMsgs.ExistenceProof memory tooDeep = _tendermintProof(3);
        vm.expectRevert(Membership.TooManyInnerOps.selector);
        m.exposedCheckExistenceProof(tooDeep, spec);
    }

    function test_depth_minDepthAppliesWhenMaxDepthIsUnset() public {
        IMembershipMsgs.ProofSpec memory spec = _tendermintSpec(2, 0);
        // An unset maximum is no maximum, not a maximum of zero.
        m.exposedCheckExistenceProof(_tendermintProof(2), spec);
        m.exposedCheckExistenceProof(_tendermintProof(5), spec);

        IMembershipMsgs.ExistenceProof memory tooShallow = _tendermintProof(1);
        vm.expectRevert(Membership.TooFewInnerOps.selector);
        m.exposedCheckExistenceProof(tooShallow, spec);
    }

    function test_depth_bothBoundsApplyTogether() public {
        IMembershipMsgs.ProofSpec memory spec = _tendermintSpec(2, 3);
        m.exposedCheckExistenceProof(_tendermintProof(2), spec);
        m.exposedCheckExistenceProof(_tendermintProof(3), spec);

        IMembershipMsgs.ExistenceProof memory tooShallow = _tendermintProof(1);
        vm.expectRevert(Membership.TooFewInnerOps.selector);
        m.exposedCheckExistenceProof(tooShallow, spec);

        IMembershipMsgs.ExistenceProof memory tooDeep = _tendermintProof(4);
        vm.expectRevert(Membership.TooManyInnerOps.selector);
        m.exposedCheckExistenceProof(tooDeep, spec);
    }

    function test_depth_unsetBoundsAcceptAnyDepthUnderTheHardCap() public view {
        IMembershipMsgs.ProofSpec memory spec = _tendermintSpec(0, 0);
        m.exposedCheckExistenceProof(_tendermintProof(0), spec);
        m.exposedCheckExistenceProof(_tendermintProof(64), spec);
    }

    // ---------------------------------------------------------------------------------------------
    // MB-07: the suffix of a right-most step holds every branch to its right

    bytes32 internal constant EMPTY_CHILD = bytes32(uint256(0xE));

    /// @dev A tree with `children` branches per node and a placeholder for an empty branch.
    function _innerSpec(uint32 children) internal pure returns (IMembershipMsgs.InnerSpec memory) {
        uint32[] memory childOrder = new uint32[](children);
        for (uint32 i = 0; i < children; i++) {
            childOrder[i] = i;
        }
        return IMembershipMsgs.InnerSpec({
            childOrder: childOrder,
            minPrefixLength: 1,
            maxPrefixLength: 1,
            childSize: 32,
            emptyChild: abi.encodePacked(EMPTY_CHILD),
            hashOp: IMembershipMsgs.HashOp.SHA256
        });
    }

    /// @dev One step whose child is the first branch, with `siblings` to its right.
    function _firstBranchStep(bytes32[] memory siblings) internal pure returns (IMembershipMsgs.InnerOp[] memory path) {
        path = new IMembershipMsgs.InnerOp[](1);
        path[0] = IMembershipMsgs.InnerOp({
            hashOp: IMembershipMsgs.HashOp.SHA256, prefix: hex"01", suffix: abi.encodePacked(siblings)
        });
    }

    function test_ensureRightMost_acceptsEmptyBranchesToTheRightInATernaryTree() public view {
        bytes32[] memory siblings = new bytes32[](2);
        (siblings[0], siblings[1]) = (EMPTY_CHILD, EMPTY_CHILD);

        m.exposedEnsureRightMost(_innerSpec(3), _firstBranchStep(siblings));
    }

    function test_ensureRightMost_rejectsAnOccupiedBranchToTheRightInATernaryTree() public {
        IMembershipMsgs.InnerSpec memory spec = _innerSpec(3);
        bytes32[] memory siblings = new bytes32[](2);

        (siblings[0], siblings[1]) = (EMPTY_CHILD, bytes32(uint256(0xB0B)));
        IMembershipMsgs.InnerOp[] memory path = _firstBranchStep(siblings);
        vm.expectRevert(Membership.RightPaddingMismatch.selector);
        m.exposedEnsureRightMost(spec, path);

        (siblings[0], siblings[1]) = (bytes32(uint256(0xB0B)), EMPTY_CHILD);
        path = _firstBranchStep(siblings);
        vm.expectRevert(Membership.RightPaddingMismatch.selector);
        m.exposedEnsureRightMost(spec, path);
    }

    function test_ensureRightMost_binaryTreeIsUnchanged() public {
        IMembershipMsgs.InnerSpec memory spec = _innerSpec(2);
        bytes32[] memory siblings = new bytes32[](1);

        siblings[0] = EMPTY_CHILD;
        m.exposedEnsureRightMost(spec, _firstBranchStep(siblings));

        siblings[0] = bytes32(uint256(0xB0B));
        IMembershipMsgs.InnerOp[] memory path = _firstBranchStep(siblings);
        vm.expectRevert(Membership.RightPaddingMismatch.selector);
        m.exposedEnsureRightMost(spec, path);
    }
}
