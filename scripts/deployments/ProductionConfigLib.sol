// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

import { Vm } from "forge-std/Vm.sol";

/// @title Production Config Library
/// @notice Shared preconditions for the production deployment and verification scripts.
/// @dev Lives in one place so `ProductionDeploy` and `ProductionVerify` cannot drift apart: a
///      config the deploy script rejects must also be one the verify script rejects, or a
///      deployment made before the check existed would still pass verification.
library ProductionConfigLib {
    Vm private constant VM = Vm(address(uint160(uint256(keccak256("hevm cheat code")))));

    /// @notice Reads an optional address variable: unset or empty means address(0).
    /// @dev A value that is set must parse as an address, so a typo stops the script instead of reading as unset.
    /// @param name The environment variable.
    function optionalAddressEnv(string memory name) internal view returns (address) {
        string memory raw = VM.envOr(name, string(""));
        return bytes(raw).length == 0 ? address(0) : VM.parseAddress(raw);
    }

    /// @notice Reverts unless every address in the list is distinct.
    /// @dev O(n^2), but the lists are small and this runs once per deployment.
    /// @param addrs The addresses that must not collide.
    /// @param message The revert reason, naming which set collided.
    function requireDistinct(address[] memory addrs, string memory message) internal pure {
        for (uint256 i = 0; i < addrs.length; ++i) {
            for (uint256 j = 0; j < i; ++j) {
                require(addrs[i] != addrs[j], message);
            }
        }
    }

    /// @notice Collects the six production bucket verifier addresses in bucket order.
    /// @dev They must be six different contracts: each is generated from its own bucket's
    ///      verifying key, so pointing two buckets at one address is a wrong configuration,
    ///      not a harmless duplicate: every proof for the misconfigured bucket becomes
    ///      unverifiable. Nothing else catches this plausible copy-paste error because each
    ///      address can still be well-formed, contain code, and expose the expected selector.
    function verifierList(
        address n4,
        address n8,
        address n16,
        address n32,
        address n64,
        address n128
    )
        internal
        pure
        returns (address[] memory verifiers)
    {
        verifiers = new address[](6);
        verifiers[0] = n4;
        verifiers[1] = n8;
        verifiers[2] = n16;
        verifiers[3] = n32;
        verifiers[4] = n64;
        verifiers[5] = n128;
    }

    /// @notice Collects every privileged production principal in one canonical order.
    /// @dev The second relayer is optional (#613 9.3): unset (zero), it is left out. Set, it is a second operator's
    ///      key and must differ from every other principal, the first relayer included: two relayers on one key hand
    ///      out the same nonce, and revoking or losing that key would stop both.
    ///      The upgrade guardian is optional (#599 GOV-01): unset (zero), it is left out, and governance is the only
    ///      account that can cancel a scheduled upgrade. It may also be one of the two pausers, and is then left out
    ///      too: a pauser can stop the bridge but never reopen it, so one key that both pauses and cancels upgrades
    ///      can delay a fix but opens no window to drain funds. Every other principal must stay distinct from it.
    ///      The unpauser most of all: holding both roles, one key could reopen a bridge paused for an exploit and
    ///      cancel the upgrade that fixes it.
    function principalList(
        address bootstrap,
        address governance,
        address upgrader,
        address relayer,
        address relayer2,
        address pauser1,
        address pauser2,
        address unpauser,
        address watcher,
        address rateLimiter,
        address upgradeGuardian
    )
        internal
        pure
        returns (address[] memory principals)
    {
        bool secondRelayer = relayer2 != address(0);
        bool separateGuardian =
            upgradeGuardian != address(0) && upgradeGuardian != pauser1 && upgradeGuardian != pauser2;
        principals = new address[](9 + (secondRelayer ? 1 : 0) + (separateGuardian ? 1 : 0));
        principals[0] = bootstrap;
        principals[1] = governance;
        principals[2] = upgrader;
        principals[3] = relayer;
        principals[4] = pauser1;
        principals[5] = pauser2;
        principals[6] = unpauser;
        principals[7] = watcher;
        principals[8] = rateLimiter;
        uint256 next = 9;
        if (secondRelayer) {
            principals[next++] = relayer2;
        }
        if (separateGuardian) {
            principals[next] = upgradeGuardian;
        }
    }
}
