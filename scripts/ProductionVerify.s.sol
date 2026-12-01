// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

import { stdJson } from "forge-std/StdJson.sol";
import { Script } from "forge-std/Script.sol";
import { console } from "forge-std/console.sol";
import { AccessManager } from "@openzeppelin-contracts/access/manager/AccessManager.sol";
import { TimelockController } from "@openzeppelin-contracts/governance/TimelockController.sol";
import { ICS26Router } from "contracts/core/ICS26Router.sol";
import { ICS20Transfer } from "contracts/apps/ics20/ICS20Transfer.sol";
import { SignatureVerifier } from "contracts/light-clients/spectre/SignatureVerifier.sol";
import { IBCRolesLib } from "contracts/shared/access/IBCRolesLib.sol";
import { IBCIdentifiers } from "contracts/shared/access/IBCIdentifiers.sol";
import { IBCSelectorLib } from "scripts/deployments/IBCSelectorLib.sol";
import { ProductionConfigLib } from "scripts/deployments/ProductionConfigLib.sol";
import { IGroth16Verifier } from "contracts/light-clients/spectre/interfaces/IGroth16Verifier.sol";
import { IRateLimit } from "contracts/apps/ics20/interfaces/IRateLimit.sol";
import { ILightClient } from "contracts/light-clients/interfaces/ILightClient.sol";
import { ISpectreClient } from "contracts/light-clients/spectre/interfaces/ISpectreClient.sol";
import { ISpectreTendermintMsgs } from "contracts/light-clients/spectre/messages/ISpectreTendermintMsgs.sol";

/// @notice Read-only post-deployment checks for ProductionDeploy.
/// @dev Governance must be a timelock whose minimum delay covers the
///      AccessManager security delay; ADMIN_ROLE is intentionally immediate.
contract ProductionVerify is Script {
    struct LaunchConfig {
        string[] clientIds;
        address[] tokens;
        uint256[] limits;
    }

    /// @dev One PRODUCTION_LIGHT_CLIENTS entry: the client a launch id must resolve to, and the trust root it was
    ///      created from, as `relayer genesis` and `create-clients-eth` print it (TrustRoot).
    struct LaunchLightClient {
        address client;
        string chainId;
        uint256 trustedHeight;
        bytes32 consensusStateHash;
        uint256 trustingPeriod;
        uint256 unbondingPeriod;
    }

    using stdJson for string;

    uint32 internal constant DEFAULT_DELAY = 2 days;

    function run() external view returns (bool) {
        AccessManager manager = AccessManager(vm.envAddress("ACCESS_MANAGER"));
        SignatureVerifier verifier = SignatureVerifier(vm.envAddress("SIGNATURE_VERIFIER"));
        address router = vm.envAddress("ICS26_ROUTER");
        address transfer = vm.envAddress("ICS20_TRANSFER");
        address governance = vm.envAddress("GOVERNANCE_ADMIN");
        address upgrader = vm.envAddress("UPGRADER_ACCOUNT");
        address bootstrap = vm.envAddress("BOOTSTRAP_ACCOUNT");
        address relayer = vm.envAddress("RELAYER_ACCOUNT");
        address relayer2 = ProductionConfigLib.optionalAddressEnv("RELAYER_ACCOUNT_2");
        address pauser1 = vm.envAddress("PAUSER_1");
        address pauser2 = vm.envAddress("PAUSER_2");
        address unpauser = vm.envAddress("UNPAUSER_ACCOUNT");
        address watcher = vm.envAddress("MISBEHAVIOUR_WATCHER");
        address rateLimiter = vm.envAddress("RATE_LIMITER_ACCOUNT");
        address upgradeGuardian = ProductionConfigLib.optionalAddressEnv("UPGRADE_GUARDIAN_ACCOUNT");
        uint256 configuredDelay = vm.envOr("SECURITY_DELAY", uint256(DEFAULT_DELAY));
        LaunchConfig memory launch = _loadLaunchConfig();

        require(configuredDelay >= DEFAULT_DELAY && configuredDelay <= type(uint32).max, "invalid security delay");
        uint32 delay = uint32(configuredDelay);

        require(address(manager).code.length != 0, "access manager has no code");
        require(router.code.length != 0 && transfer.code.length != 0, "IBC proxy has no code");
        require(governance.code.length != 0, "governance admin has no code");
        require(upgrader.code.length != 0, "upgrader must be a contract");
        require(
            TimelockController(payable(governance)).getMinDelay() >= configuredDelay,
            "governance timelock delay too short"
        );
        require(verifier.OWNER() == address(manager), "signature verifier owner mismatch");
        require(ICS26Router(router).authority() == address(manager), "router authority mismatch");
        require(ICS20Transfer(transfer).authority() == address(manager), "transfer authority mismatch");

        address[] memory principals = ProductionConfigLib.principalList(
            bootstrap,
            governance,
            upgrader,
            relayer,
            relayer2,
            pauser1,
            pauser2,
            unpauser,
            watcher,
            rateLimiter,
            upgradeGuardian
        );
        ProductionConfigLib.requireDistinct(principals, "role separation failure");

        address[] memory verifiers = ProductionConfigLib.verifierList(
            vm.envAddress("VERIFIER_N4"),
            vm.envAddress("VERIFIER_N8"),
            vm.envAddress("VERIFIER_N16"),
            vm.envAddress("VERIFIER_N32"),
            vm.envAddress("VERIFIER_N64"),
            vm.envAddress("VERIFIER_N128")
        );
        // Re-checked here, not only at deploy time: a deployment made before this precondition
        // existed must not pass verification. See ProductionConfigLib.verifierList.
        ProductionConfigLib.requireDistinct(verifiers, "verifier buckets must be distinct contracts");

        uint16[6] memory buckets = [uint16(4), 8, 16, 32, 64, 128];
        for (uint256 i = 0; i < buckets.length; ++i) {
            _checkBucket(verifier, buckets[i], verifiers[i]);
        }

        _checkRoleAbsent(manager, IBCRolesLib.ADMIN_ROLE, bootstrap, "bootstrap admin role still active");
        _checkRole(manager, IBCRolesLib.ADMIN_ROLE, governance, "governance admin role missing");
        _checkRoleAbsent(manager, IBCRolesLib.RATE_LIMITER_ROLE, bootstrap, "bootstrap rate limiter role still active");
        _checkRoleDelay(manager, IBCRolesLib.UPGRADER_ROLE, upgrader, delay, "upgrader role delay is too short");
        _checkUpgradeGuardian(manager, upgradeGuardian);
        _checkRoleExactDelay(manager, IBCRolesLib.RELAYER_ROLE, relayer, 0, "relayer role delay mismatch");
        if (relayer2 != address(0)) {
            _checkRoleExactDelay(manager, IBCRolesLib.RELAYER_ROLE, relayer2, 0, "relayer 2 role delay mismatch");
        } else {
            console.log("RELAYER_ACCOUNT_2 not set: a second relayer is not verified");
        }
        _checkRoleExactDelay(manager, IBCRolesLib.PAUSER_ROLE, pauser1, 0, "pauser 1 role delay mismatch");
        _checkRoleExactDelay(manager, IBCRolesLib.PAUSER_ROLE, pauser2, 0, "pauser 2 role delay mismatch");
        _checkRoleDelay(manager, IBCRolesLib.UNPAUSER_ROLE, unpauser, delay, "unpauser role delay is too short");
        _checkRoleExactDelay(
            manager, IBCRolesLib.MISBEHAVIOUR_SUBMITTER_ROLE, watcher, 0, "watcher role delay mismatch"
        );
        _checkRoleDelay(
            manager, IBCRolesLib.ID_CUSTOMIZER_ROLE, governance, delay, "ID customizer role delay is too short"
        );
        _checkRoleExactDelay(manager, IBCRolesLib.RATE_LIMITER_ROLE, rateLimiter, 0, "rate limiter role delay mismatch");

        _checkSelectors(manager, router, IBCSelectorLib.ics26RelayerSelectors(), IBCRolesLib.RELAYER_ROLE);
        _checkSelectors(manager, router, IBCSelectorLib.ics26IdCustomizerSelectors(), IBCRolesLib.ID_CUSTOMIZER_ROLE);
        _checkSelectors(manager, router, IBCSelectorLib.pauserSelectors(), IBCRolesLib.PAUSER_ROLE);
        _checkSelectors(manager, router, IBCSelectorLib.unpauserSelectors(), IBCRolesLib.UNPAUSER_ROLE);
        _checkSelectors(
            manager, router, IBCSelectorLib.ics26MisbehaviourSelectors(), IBCRolesLib.MISBEHAVIOUR_SUBMITTER_ROLE
        );
        _checkSelectors(manager, router, IBCSelectorLib.uupsUpgradeSelectors(), IBCRolesLib.UPGRADER_ROLE);
        _checkSelectors(manager, transfer, IBCSelectorLib.pauserSelectors(), IBCRolesLib.PAUSER_ROLE);
        _checkSelectors(manager, transfer, IBCSelectorLib.unpauserSelectors(), IBCRolesLib.UNPAUSER_ROLE);
        _checkSelectors(manager, transfer, IBCSelectorLib.upgraderSelectors(), IBCRolesLib.UPGRADER_ROLE);

        bytes4[] memory setBucketSelector = new bytes4[](1);
        setBucketSelector[0] = SignatureVerifier.setBucket.selector;
        _checkSelectors(manager, address(verifier), setBucketSelector, IBCRolesLib.UPGRADER_ROLE);

        _validateLaunchConfig(launch);
        require(ICS20Transfer(transfer).requiresPrecreatedEscrows(), "production escrow gate disabled");
        for (uint256 i = 0; i < launch.clientIds.length; ++i) {
            address escrow = ICS20Transfer(transfer).getEscrow(launch.clientIds[i]);
            require(escrow.code.length != 0, "production escrow missing");
            require(ICS20Transfer(transfer).isEscrowActive(launch.clientIds[i]), "production escrow inactive");
            for (uint256 j = 0; j < launch.tokens.length; ++j) {
                require(IRateLimit(escrow).getRateLimit(launch.tokens[j]) == launch.limits[j], "rate limit mismatch");
            }
        }
        _checkLaunchLightClients(router, launch);
        return true;
    }

    /// @dev #599 GOV-01. UPGRADE_GUARDIAN_ACCOUNT is optional and must describe the deployment as it is. Set, the
    ///      guardian of UPGRADER_ROLE must be UPGRADE_GUARDIAN_ROLE and the account must hold it. Unset, the
    ///      guardian must still be ADMIN_ROLE: governance, which cancels a scheduled upgrade only through its own
    ///      timelock, at least as long as the upgrade delay, so too late to stop it.
    function _checkUpgradeGuardian(AccessManager manager, address upgradeGuardian) private view {
        uint64 guardian = manager.getRoleGuardian(IBCRolesLib.UPGRADER_ROLE);
        if (upgradeGuardian == address(0)) {
            require(guardian == IBCRolesLib.ADMIN_ROLE, "upgrader guardian set: set UPGRADE_GUARDIAN_ACCOUNT");
            console.log("UPGRADE_GUARDIAN_ACCOUNT not set: only governance can cancel a scheduled upgrade");
            return;
        }
        require(guardian == IBCRolesLib.UPGRADE_GUARDIAN_ROLE, "upgrader guardian mismatch");
        _checkRole(manager, IBCRolesLib.UPGRADE_GUARDIAN_ROLE, upgradeGuardian, "upgrade guardian role missing");
    }

    /// @dev Optional, because the launch clients are registered through governance after the bootstrap and so do
    ///      not exist when this script first runs. Once they do, set PRODUCTION_LIGHT_CLIENTS to
    ///      `{"lightClients":[{"address":"0x..","chainId":"..","trustedHeight":N,"consensusStateHash":"0x..",
    ///      "trustingPeriod":N,"unbondingPeriod":N}, ..]}`, one entry per launch client id, in the same order as
    ///      PRODUCTION_ESCROW_CONFIG `.clients`. It proves each launch id resolves to the light client you deployed,
    ///      and that this client starts from the trust root recorded when it was created (#599 LC-12).
    function _checkLaunchLightClients(address router, LaunchConfig memory launch) private view {
        string memory encoded = vm.envOr("PRODUCTION_LIGHT_CLIENTS", string(""));
        if (bytes(encoded).length == 0) {
            console.log("PRODUCTION_LIGHT_CLIENTS not set: launch client registration not verified");
            return;
        }

        require(!encoded.keyExists(_lightClientKey(launch.clientIds.length, "")), "light client count mismatch");
        for (uint256 i = 0; i < launch.clientIds.length; ++i) {
            LaunchLightClient memory expected = _readLaunchLightClient(encoded, i);
            require(
                expected.client != address(0) && expected.client.code.length != 0, "expected light client has no code"
            );
            try ICS26Router(router).getClient(launch.clientIds[i]) returns (ILightClient registered) {
                require(address(registered) == expected.client, "launch client address mismatch");
            } catch {
                revert("launch client not registered");
            }
            _checkTrustRoot(expected);
        }
    }

    function _lightClientKey(uint256 index, string memory field) private pure returns (string memory) {
        return string.concat(".lightClients[", vm.toString(index), "]", field);
    }

    function _readLaunchLightClient(
        string memory encoded,
        uint256 index
    )
        private
        view
        returns (LaunchLightClient memory expected)
    {
        require(encoded.keyExists(_lightClientKey(index, "")), "light client count mismatch");
        // An entry without a trust root is the address-only format from before #599 LC-12.
        require(encoded.keyExists(_lightClientKey(index, ".consensusStateHash")), "light client trust root missing");
        expected.client = encoded.readAddress(_lightClientKey(index, ".address"));
        expected.chainId = encoded.readString(_lightClientKey(index, ".chainId"));
        expected.trustedHeight = encoded.readUint(_lightClientKey(index, ".trustedHeight"));
        expected.consensusStateHash = encoded.readBytes32(_lightClientKey(index, ".consensusStateHash"));
        expected.trustingPeriod = encoded.readUint(_lightClientKey(index, ".trustingPeriod"));
        expected.unbondingPeriod = encoded.readUint(_lightClientKey(index, ".unbondingPeriod"));
    }

    /// @dev #599 LC-12. The consensus state a SpectreClient stores at its trusted height covers that header's app
    ///      hash, time and next validators hash, and the constructor binds the initial pinned validator set to the
    ///      latter, so a match proves the client starts from the recorded block. Consensus states are never deleted,
    ///      so this still holds once the relayer has moved the client on. The pinned set rotates and is not compared.
    function _checkTrustRoot(LaunchLightClient memory expected) private view {
        require(expected.consensusStateHash != bytes32(0), "expected trust root is empty");
        require(expected.trustedHeight <= type(uint64).max, "expected trusted height out of range");
        ISpectreTendermintMsgs.ClientState memory state =
            abi.decode(ILightClient(expected.client).getClientState(), (ISpectreTendermintMsgs.ClientState));
        require(
            keccak256(bytes(state.chainId)) == keccak256(bytes(expected.chainId)), "launch client chain id mismatch"
        );
        require(state.trustingPeriod == expected.trustingPeriod, "launch client trusting period mismatch");
        require(state.unbondingPeriod == expected.unbondingPeriod, "launch client unbonding period mismatch");
        require(!state.isFrozen, "launch client is frozen");
        // A SpectreClient reverts (ConsensusStateNotFound) for a height it holds no consensus state at.
        bytes32 stored;
        try ISpectreClient(expected.client).getConsensusStateHash(uint64(expected.trustedHeight)) returns (
            bytes32 hash
        ) {
            stored = hash;
        } catch {
            revert("launch client has no consensus state at the trusted height");
        }
        require(stored == expected.consensusStateHash, "launch client trust root mismatch");
    }

    function _loadLaunchConfig() internal view returns (LaunchConfig memory config) {
        string memory encoded = vm.envString("PRODUCTION_ESCROW_CONFIG");
        config.clientIds = encoded.readStringArray(".clients");
        config.tokens = encoded.readAddressArray(".tokens");
        config.limits = encoded.readUintArray(".limits");
    }

    function _validateLaunchConfig(LaunchConfig memory launch) private view {
        require(launch.clientIds.length != 0, "no production client escrows configured");
        require(launch.tokens.length != 0 && launch.tokens.length == launch.limits.length, "invalid rate-limit config");

        for (uint256 i = 0; i < launch.clientIds.length; ++i) {
            require(bytes(launch.clientIds[i]).length != 0, "empty production client id");
            // The default-ID `addClient` is permissionless and hands out `client-<seq>`, so a launch id in
            // that namespace can be taken by the first caller, who then inherits the pre-activated escrow.
            // Custom ids are disjoint from it and only the ID_CUSTOMIZER_ROLE can register one.
            require(
                IBCIdentifiers.validateCustomIBCIdentifier(bytes(launch.clientIds[i])),
                "production client id must be a custom id"
            );
            for (uint256 j = 0; j < i; ++j) {
                require(
                    keccak256(bytes(launch.clientIds[i])) != keccak256(bytes(launch.clientIds[j])),
                    "duplicate production client id"
                );
            }
        }

        for (uint256 i = 0; i < launch.tokens.length; ++i) {
            require(launch.tokens[i] != address(0) && launch.limits[i] != 0, "invalid rate-limit entry");
            require(launch.tokens[i].code.length != 0, "rate-limit token has no code");
            for (uint256 j = 0; j < i; ++j) {
                require(launch.tokens[i] != launch.tokens[j], "duplicate rate-limit token");
            }
        }
    }

    function _checkBucket(SignatureVerifier verifier, uint16 bucket, address expected) private view {
        address implementation = verifier.buckets(bucket);
        require(implementation == expected, "bucket verifier address mismatch");
        require(implementation.code.length != 0, "bucket verifier has no code");
        // Same junk proof SignatureVerifier.setBucket refuses (#604): a verifier accepting it checks nothing.
        uint256[2] memory zeroInputs;
        (bool accepted,) =
            implementation.staticcall(abi.encodeCall(IGroth16Verifier.verifyProof, (new bytes(448), zeroInputs)));
        require(!accepted, "bucket verifier accepts a junk proof");
    }

    function _checkRole(AccessManager manager, uint64 role, address account, string memory message) private view {
        (bool member,) = manager.hasRole(role, account);
        require(member, message);
    }

    function _checkRoleDelay(
        AccessManager manager,
        uint64 role,
        address account,
        uint32 minimumDelay,
        string memory message
    )
        private
        view
    {
        (bool member, uint32 delay) = manager.hasRole(role, account);
        require(member && delay >= minimumDelay, message);
    }

    function _checkRoleExactDelay(
        AccessManager manager,
        uint64 role,
        address account,
        uint32 expectedDelay,
        string memory message
    )
        private
        view
    {
        (bool member, uint32 delay) = manager.hasRole(role, account);
        require(member && delay == expectedDelay, message);
    }

    function _checkRoleAbsent(AccessManager manager, uint64 role, address account, string memory message) private view {
        (bool member,) = manager.hasRole(role, account);
        require(!member, message);
    }

    function _checkSelectors(
        AccessManager manager,
        address target,
        bytes4[] memory selectors,
        uint64 role
    )
        private
        view
    {
        for (uint256 i = 0; i < selectors.length; ++i) {
            require(manager.getTargetFunctionRole(target, selectors[i]) == role, "target role mismatch");
        }
    }
}
