// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

import { Test } from "forge-std/Test.sol";

import { ValidatorSetLib } from "contracts/light-clients/spectre/libraries/ValidatorSetLib.sol";
import { ISpectreTendermintMsgs } from "contracts/light-clients/spectre/messages/ISpectreTendermintMsgs.sol";
import { ISpectreClientErrors } from "contracts/light-clients/spectre/errors/ISpectreClientErrors.sol";
import { Header } from "contracts/light-clients/spectre/libraries/Header.sol";

contract ValidatorSetLibHarness {
    function buildCache(
        bytes32 validatorsHash,
        ISpectreTendermintMsgs.ValidatorSet memory validatorSet
    )
        external
        pure
        returns (bytes memory)
    {
        return ValidatorSetLib.buildCache(validatorsHash, validatorSet);
    }

    function readValidatorCacheHeader(
        bytes32 validatorsHash,
        bytes memory cacheData
    )
        external
        pure
        returns (ValidatorSetLib.ValidatorCacheHeader memory)
    {
        return ValidatorSetLib.readValidatorCacheHeader(validatorsHash, cacheData);
    }

    function isWeakEd25519Key(bytes32 pubKey) external pure returns (bool) {
        return ValidatorSetLib.isWeakEd25519Key(pubKey);
    }
}

contract ValidatorSetLibTest is Test {
    ValidatorSetLibHarness internal h;

    function setUp() public {
        h = new ValidatorSetLibHarness();
    }

    function test_readValidatorCacheHeader_rejectsMismatchedValidatorsHash() public {
        ISpectreTendermintMsgs.ValidatorSet memory validatorSet = _validatorSet();
        bytes32 validatorsHash = Header.hashValSet(validatorSet);
        bytes memory cacheData = h.buildCache(validatorsHash, validatorSet);
        bytes32 wrongHash = bytes32(uint256(validatorsHash) ^ uint256(1));

        vm.expectRevert(abi.encodeWithSelector(ISpectreClientErrors.CachedValidatorSetCorrupted.selector, wrongHash));
        h.readValidatorCacheHeader(wrongHash, cacheData);
    }

    function test_readValidatorCacheHeader_acceptsMatchingValidatorsHash() public view {
        ISpectreTendermintMsgs.ValidatorSet memory validatorSet = _validatorSet();
        bytes32 validatorsHash = Header.hashValSet(validatorSet);
        bytes memory cacheData = h.buildCache(validatorsHash, validatorSet);

        ValidatorSetLib.ValidatorCacheHeader memory header = h.readValidatorCacheHeader(validatorsHash, cacheData);
        assertEq(header.entryCount, 1, "entry count");
        assertEq(header.totalVotingPower, 100, "total voting power");
    }

    /// @dev The vectors are shared with relayer/services/weak_keys_test.go, which also derives the 14 encodings
    ///      of the small-order points from the curve and checks that the fixture lists them, so the Solidity
    ///      rule, its Go mirror and the curve cannot drift apart unnoticed.
    function test_isWeakEd25519Key_matchesSharedVectors() public view {
        string memory raw = vm.readFile("test/fixtures/weak_ed25519_keys.json");
        bytes32[] memory weak = vm.parseJsonBytes32Array(raw, ".weak");
        bytes32[] memory notWeak = vm.parseJsonBytes32Array(raw, ".notWeak");
        assertGe(weak.length, 14, "every small-order encoding is listed");
        assertGt(notWeak.length, 0, "no notWeak vectors");

        for (uint256 i = 0; i < weak.length; i++) {
            assertTrue(h.isWeakEd25519Key(weak[i]), vm.toString(weak[i]));
        }
        for (uint256 i = 0; i < notWeak.length; i++) {
            assertFalse(h.isWeakEd25519Key(notWeak[i]), vm.toString(notWeak[i]));
        }
    }

    /// @dev The pubkeys the Spectre test suites pin, `bytes32(uint256(0xA0000000 + i))`, stay countable.
    function test_isWeakEd25519Key_ignoresTestSuiteKeys() public view {
        for (uint256 i = 0; i < 256; i++) {
            assertFalse(h.isWeakEd25519Key(bytes32(uint256(0xA0000000 + i))), vm.toString(i));
        }
    }

    function _validatorSet() internal pure returns (ISpectreTendermintMsgs.ValidatorSet memory vs) {
        ISpectreTendermintMsgs.ValidatorInfo[] memory vals = new ISpectreTendermintMsgs.ValidatorInfo[](1);
        vals[0] = ISpectreTendermintMsgs.ValidatorInfo({
            valAddress: bytes("validator"), pubKey: bytes32(uint256(1)), votingPower: 100, proposerPriority: 0
        });
        vs = ISpectreTendermintMsgs.ValidatorSet({
            validators: vals, hasProposer: false, proposer: vals[0], totalVotingPower: 100
        });
    }
}
