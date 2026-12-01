// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

// solhint-disable custom-errors,max-line-length,ordering

import { Test } from "forge-std/Test.sol";

import { Membership } from "contracts/light-clients/spectre/modules/Membership.sol";
import { IMembershipMsgs } from "contracts/light-clients/spectre/messages/IMembershipMsgs.sol";

/// @notice Membership.sol against ICS-23 proofs that a running Cosmos SDK chain produced (#599 MB-01).
///
/// Membership.sol decides every receive, acknowledgement and timeout proof from Cosmos, and its other tests build
/// their proofs by hand. The fixture holds an IBC v2 packet commitment and the absence of that packet's receipt, each
/// proven by a gaia node (IAVL store under the ibc prefix, then the multistore), fetched the way the relayer fetches
/// them and checked by ibc-go's own verifier before it was written. scripts/local/capture_membership_fixture.sh
/// regenerates it.
contract MembershipRealChainProofTest is Test {
    string internal constant FIXTURE = "test/fixtures/membership/gaia_ibc_v2_packet.json";

    Membership internal _membership;
    string internal _json;
    bytes32 internal _appHash;

    function setUp() public {
        _membership = new Membership();
        _json = vm.readFile(FIXTURE);
        _appHash = vm.parseJsonBytes32(_json, ".app_hash");
    }

    // ---------------------------------------------------------------------------------------------------------------
    // The proofs the chain produced verify

    function test_realChain_packetCommitmentVerifies() public view {
        (IMembershipMsgs.KVPair memory kv, IMembershipMsgs.MerkleProof memory proof) = _case("membership");
        _verify(_appHash, kv, proof);
    }

    function test_realChain_receiptAbsenceVerifies() public view {
        (IMembershipMsgs.KVPair memory kv, IMembershipMsgs.MerkleProof memory proof) = _case("non_membership");
        _verify(_appHash, kv, proof);
    }

    /// @dev The fixture is what it claims to be: the ibc store, the client's v2 commitment and receipt keys, a
    /// 32-byte commitment, one IAVL level and one multistore level.
    function test_realChain_fixtureIsAnIbcV2PacketCommitmentAndReceipt() public view {
        (IMembershipMsgs.KVPair memory kv, IMembershipMsgs.MerkleProof memory proof) = _case("membership");
        (IMembershipMsgs.KVPair memory absent, IMembershipMsgs.MerkleProof memory absence) = _case("non_membership");
        bytes memory client = bytes(vm.parseJsonString(_json, ".client_id"));
        bytes8 sequence = bytes8(uint64(vm.parseJsonUint(_json, ".sequence")));

        assertEq(kv.path.length, 2, "membership path is store, key");
        assertEq(kv.path[0], bytes("ibc"), "membership store");
        assertEq(kv.path[1], abi.encodePacked(client, bytes1(0x01), sequence), "commitment key");
        assertEq(kv.value.length, 32, "a v2 commitment is 32 bytes");
        assertEq(absent.path[0], bytes("ibc"), "non-membership store");
        assertEq(absent.path[1], abi.encodePacked(client, bytes1(0x02), sequence), "receipt key");
        assertEq(absent.value.length, 0, "an absence has no value");

        assertEq(proof.proofs.length, 2, "membership: IAVL level and multistore level");
        assertTrue(proof.proofs[0].proofType == IMembershipMsgs.ProofType.EXIST, "membership IAVL level exists");
        assertEq(proof.proofs[0].existenceProof.key, kv.path[1], "IAVL level proves the commitment key");
        assertEq(proof.proofs[1].existenceProof.key, bytes("ibc"), "multistore level proves the ibc store");
        assertTrue(absence.proofs[0].proofType == IMembershipMsgs.ProofType.NON_EXIST, "absence IAVL level");
        assertEq(absence.proofs[0].nonExistenceProof.key, absent.path[1], "IAVL level proves the receipt key absent");
    }

    // ---------------------------------------------------------------------------------------------------------------
    // Membership: anything but what the chain committed is refused

    function test_realChain_membership_wrongRoot() public {
        (IMembershipMsgs.KVPair memory kv, IMembershipMsgs.MerkleProof memory proof) = _case("membership");
        vm.expectRevert(Membership.FailedToVerifyMembership.selector);
        this.verify(_flipLastByte(_appHash), kv, proof);
    }

    function test_realChain_membership_flippedValue() public {
        (IMembershipMsgs.KVPair memory kv, IMembershipMsgs.MerkleProof memory proof) = _case("membership");
        kv.value[31] ^= 0x01;
        vm.expectRevert(Membership.ProvidedKeyValueMismatch.selector);
        this.verify(_appHash, kv, proof);
    }

    function test_realChain_membership_wrongKey() public {
        (IMembershipMsgs.KVPair memory kv, IMembershipMsgs.MerkleProof memory proof) = _case("membership");
        kv.path[1][kv.path[1].length - 1] ^= 0x01; // another sequence
        vm.expectRevert(Membership.ProvidedKeyValueMismatch.selector);
        this.verify(_appHash, kv, proof);
    }

    function test_realChain_membership_wrongStore() public {
        (IMembershipMsgs.KVPair memory kv, IMembershipMsgs.MerkleProof memory proof) = _case("membership");
        kv.path[0] = bytes("acc");
        vm.expectRevert(Membership.ProvidedKeyValueMismatch.selector);
        this.verify(_appHash, kv, proof);
    }

    /// @dev A commitment the chain never wrote, with the IAVL leaf rewritten to match it: the leaf hashes to another
    /// store root, which the multistore level does not commit.
    function test_realChain_membership_forgedValueWithMatchingLeaf() public {
        (IMembershipMsgs.KVPair memory kv, IMembershipMsgs.MerkleProof memory proof) = _case("membership");
        kv.value[0] ^= 0x01;
        proof.proofs[0].existenceProof.value[0] ^= 0x01;
        vm.expectRevert(Membership.ProvidedKeyValueMismatch.selector);
        this.verify(_appHash, kv, proof);
    }

    function test_realChain_membership_tamperedIavlSibling() public {
        (IMembershipMsgs.KVPair memory kv, IMembershipMsgs.MerkleProof memory proof) = _case("membership");
        _flipSibling(proof.proofs[0].existenceProof.path[0]);
        vm.expectRevert(Membership.ProvidedKeyValueMismatch.selector);
        this.verify(_appHash, kv, proof);
    }

    function test_realChain_membership_tamperedMultistoreSibling() public {
        (IMembershipMsgs.KVPair memory kv, IMembershipMsgs.MerkleProof memory proof) = _case("membership");
        _flipSibling(proof.proofs[1].existenceProof.path[0]);
        vm.expectRevert(Membership.FailedToVerifyMembership.selector);
        this.verify(_appHash, kv, proof);
    }

    function test_realChain_membership_absenceProofForAValue() public {
        (IMembershipMsgs.KVPair memory kv,) = _case("membership");
        (, IMembershipMsgs.MerkleProof memory absence) = _case("non_membership");
        vm.expectRevert(Membership.InvalidMerkleProof.selector);
        this.verify(_appHash, kv, absence);
    }

    // ---------------------------------------------------------------------------------------------------------------
    // Non-membership: the absence holds for the receipt, and for nothing that exists

    function test_realChain_nonMembership_wrongRoot() public {
        (IMembershipMsgs.KVPair memory kv, IMembershipMsgs.MerkleProof memory proof) = _case("non_membership");
        vm.expectRevert(Membership.FailedToVerifyMembership.selector);
        this.verify(_flipLastByte(_appHash), kv, proof);
    }

    /// @dev The packet's own commitment exists, so no absence proof may cover it.
    function test_realChain_nonMembership_existingKey() public {
        (IMembershipMsgs.KVPair memory present,) = _case("membership");
        (IMembershipMsgs.KVPair memory kv, IMembershipMsgs.MerkleProof memory proof) = _case("non_membership");
        kv.path[1] = present.path[1];
        vm.expectRevert(Membership.LeftKeyNotBeforeKey.selector);
        this.verify(_appHash, kv, proof);
    }

    function test_realChain_nonMembership_tamperedNeighbour() public {
        (IMembershipMsgs.KVPair memory kv, IMembershipMsgs.MerkleProof memory proof) = _case("non_membership");
        IMembershipMsgs.NonExistenceProof memory absence = proof.proofs[0].nonExistenceProof;
        assertTrue(absence.hasLeft, "the receipt key has a left neighbour (the commitments sort before it)");
        assertTrue(absence.hasRight, "the receipt key has a right neighbour (other ibc keys sort after it)");
        absence.left.value[0] ^= 0x01;
        // The neighbours no longer hash to one subtree root
        vm.expectPartialRevert(Membership.NonExistenceRootMismatch.selector);
        this.verify(_appHash, kv, proof);
    }

    /// @dev An absence proof of the kind a forged timeout needs, built from real proofs only. The fixture holds no
    /// receipt, so the key claimed absent is a commitment the chain holds; both neighbours are real proofs under the
    /// receipt proof's root and sort around it, so the order and root checks pass and only the check that the
    /// neighbours are adjacent can refuse them. Here the right neighbour, the highest commitment, is not the first key
    /// after the left one, the packet's commitment.
    function test_realChain_nonMembership_rightNeighbourSkipsKeys() public {
        (, IMembershipMsgs.MerkleProof memory present) = _case("membership");
        (IMembershipMsgs.KVPair memory kv, IMembershipMsgs.MerkleProof memory proof) = _absenceOfTheNextCommitment();
        IMembershipMsgs.NonExistenceProof memory absence = proof.proofs[0].nonExistenceProof;
        absence.right = absence.left;
        absence.left = present.proofs[0].existenceProof;
        // ensureLeftMost: the right neighbour is not the leftmost leaf below where the two paths part
        vm.expectRevert(Membership.LeftPaddingMismatch.selector);
        this.verify(_appHash, kv, proof);
    }

    /// @dev As above, keeping the receipt's real right neighbour: now the left neighbour, the packet's commitment, is
    /// not the last key before it.
    function test_realChain_nonMembership_leftNeighbourSkipsKeys() public {
        (, IMembershipMsgs.MerkleProof memory present) = _case("membership");
        (IMembershipMsgs.KVPair memory kv, IMembershipMsgs.MerkleProof memory proof) = _absenceOfTheNextCommitment();
        proof.proofs[0].nonExistenceProof.left = present.proofs[0].existenceProof;
        // ensureRightMost: the left neighbour is not the rightmost leaf below where the two paths part
        vm.expectRevert(Membership.RightPaddingMismatch.selector);
        this.verify(_appHash, kv, proof);
    }

    function test_realChain_nonMembership_valueProofForAnAbsence() public {
        (IMembershipMsgs.KVPair memory kv,) = _case("non_membership");
        (, IMembershipMsgs.MerkleProof memory present) = _case("membership");
        vm.expectRevert(Membership.InvalidMerkleProof.selector);
        this.verify(_appHash, kv, present);
    }

    // ---------------------------------------------------------------------------------------------------------------

    /// @dev External, so expectRevert applies to it alone; it is Membership.verifyMembership with one pair.
    function verify(
        bytes32 appHash,
        IMembershipMsgs.KVPair memory kv,
        IMembershipMsgs.MerkleProof memory proof
    )
        external
        view
    {
        _verify(appHash, kv, proof);
    }

    function _verify(
        bytes32 appHash,
        IMembershipMsgs.KVPair memory kv,
        IMembershipMsgs.MerkleProof memory proof
    )
        internal
        view
    {
        IMembershipMsgs.KVPair[] memory kvPairs = new IMembershipMsgs.KVPair[](1);
        kvPairs[0] = kv;
        IMembershipMsgs.MerkleProof[] memory proofs = new IMembershipMsgs.MerkleProof[](1);
        proofs[0] = proof;
        _membership.verifyMembership(appHash, kvPairs, proofs);
    }

    function _case(string memory name)
        internal
        view
        returns (IMembershipMsgs.KVPair memory kv, IMembershipMsgs.MerkleProof memory proof)
    {
        string memory field = string.concat(".", name);
        kv.path = vm.parseJsonBytesArray(_json, string.concat(field, ".path"));
        kv.value = vm.parseJsonBytes(_json, string.concat(field, ".value"));
        proof = abi.decode(vm.parseJsonBytes(_json, string.concat(field, ".proof")), (IMembershipMsgs.MerkleProof));
    }

    /// @dev The receipt's absence proof, claimed for the commitment of the next sequence: one the chain holds, as the
    /// receipt's left neighbour, the highest commitment, comes after it.
    function _absenceOfTheNextCommitment()
        internal
        view
        returns (IMembershipMsgs.KVPair memory kv, IMembershipMsgs.MerkleProof memory proof)
    {
        (kv, proof) = _case("non_membership");
        bytes memory client = bytes(vm.parseJsonString(_json, ".client_id"));
        uint64 next = uint64(vm.parseJsonUint(_json, ".sequence")) + 1;
        bytes memory highest = proof.proofs[0].nonExistenceProof.left.key;
        uint64 highestSequence = _sequenceOf(highest);
        assertEq(
            highest, abi.encodePacked(client, bytes1(0x01), bytes8(highestSequence)), "left neighbour: a commitment"
        );
        assertGt(highestSequence, next, "the next sequence's commitment sorts before the highest");

        kv.path[1] = abi.encodePacked(client, bytes1(0x01), bytes8(next));
        proof.proofs[0].nonExistenceProof.key = kv.path[1];
    }

    /// @dev The sequence an IBC v2 commitment key ends with, big-endian.
    function _sequenceOf(bytes memory commitmentKey) internal pure returns (uint64 sequence) {
        for (uint256 i = commitmentKey.length - 8; i < commitmentKey.length; i++) {
            sequence = (sequence << 8) | uint8(commitmentKey[i]);
        }
    }

    function _flipLastByte(bytes32 value) internal pure returns (bytes32) {
        return value ^ bytes32(uint256(1));
    }

    /// @dev Changes the sibling hash an inner op carries. ICS-23 puts the child being proven between prefix and
    /// suffix: a sibling on the right is the suffix's last 32 bytes, one on the left ends the prefix (IAVL then
    /// appends the 0x20 length of the child, so the byte flipped is the second last).
    function _flipSibling(IMembershipMsgs.InnerOp memory op) internal pure {
        if (op.suffix.length >= 32) {
            op.suffix[op.suffix.length - 1] ^= 0x01;
        } else {
            require(op.prefix.length >= 33, "inner op carries no sibling hash");
            op.prefix[op.prefix.length - 2] ^= 0x01;
        }
    }
}
