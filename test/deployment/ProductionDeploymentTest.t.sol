// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

import { Test } from "forge-std/Test.sol";
import { stdJson } from "forge-std/StdJson.sol";
import { TimelockController } from "@openzeppelin-contracts/governance/TimelockController.sol";
import { AccessManager } from "@openzeppelin-contracts/access/manager/AccessManager.sol";
import { IAccessManager } from "@openzeppelin-contracts/access/manager/IAccessManager.sol";
import { UUPSUpgradeable } from "@openzeppelin-contracts/proxy/utils/UUPSUpgradeable.sol";
import { ProductionDeploy } from "scripts/ProductionDeploy.s.sol";
import { ProductionVerify } from "scripts/ProductionVerify.s.sol";
import { ICS20Transfer } from "contracts/apps/ics20/ICS20Transfer.sol";
import { IICS02Client } from "contracts/core/interfaces/IICS02Client.sol";
import { SignatureVerifier } from "contracts/light-clients/spectre/SignatureVerifier.sol";
import { IGroth16Verifier } from "contracts/light-clients/spectre/interfaces/IGroth16Verifier.sol";
import { IBCRolesLib } from "contracts/shared/access/IBCRolesLib.sol";
import { IBCSelectorLib } from "scripts/deployments/IBCSelectorLib.sol";
import { ILightClient } from "contracts/light-clients/interfaces/ILightClient.sol";
import { ISpectreClient } from "contracts/light-clients/spectre/interfaces/ISpectreClient.sol";
import { ISpectreTendermintMsgs } from "contracts/light-clients/spectre/messages/ISpectreTendermintMsgs.sol";
import { ISpectreClientErrors } from "contracts/light-clients/spectre/errors/ISpectreClientErrors.sol";
import { IICS02ClientMsgs } from "contracts/core/messages/IICS02ClientMsgs.sol";
import { TestERC20 } from "test/mocks/TestERC20.sol";

contract ProductionVerifierMock {
    function verifyProof(bytes calldata, uint256[2] calldata input) external pure {
        // Fail only the junk-proof probe (inputs [0, 0]) of setBucket and ProductionVerify.
        require(input[0] | input[1] != 0, "junk proof");
    }
}

contract ProductionUpgraderMock { }

/// @notice Exercises the production deployment and verification scripts together.
contract ProductionDeploymentTest is Test {
    using stdJson for string;

    /// @dev One PRODUCTION_LIGHT_CLIENTS entry.
    struct LaunchTrustRoot {
        address client;
        string chainId;
        uint256 trustedHeight;
        bytes32 consensusStateHash;
        uint256 trustingPeriod;
        uint256 unbondingPeriod;
    }

    uint256 internal constant SECURITY_DELAY = 2 days;

    function _setValidEnv() internal {
        address[] memory proposers = new address[](1);
        address[] memory executors = new address[](1);
        proposers[0] = address(this);
        executors[0] = address(this);
        address governance = address(new TimelockController(SECURITY_DELAY, proposers, executors, address(this)));

        _setAddressEnv("BOOTSTRAP_ACCOUNT", address(0xB001));
        _setAddressEnv("GOVERNANCE_ADMIN", governance);
        _setAddressEnv("UPGRADER_ACCOUNT", address(new ProductionUpgraderMock()));
        _setAddressEnv("RELAYER_ACCOUNT", address(0xB002));
        _setAddressEnv("RELAYER_ACCOUNT_2", address(0xB00A));
        _setAddressEnv("PAUSER_1", address(0xB003));
        _setAddressEnv("PAUSER_2", address(0xB004));
        _setAddressEnv("UNPAUSER_ACCOUNT", address(0xB005));
        _setAddressEnv("MISBEHAVIOUR_WATCHER", address(0xB006));
        _setAddressEnv("RATE_LIMITER_ACCOUNT", address(0xB007));
        _setAddressEnv("UPGRADE_GUARDIAN_ACCOUNT", address(0xB008));

        _setAddressEnv("VERIFIER_N4", address(new ProductionVerifierMock()));
        _setAddressEnv("VERIFIER_N8", address(new ProductionVerifierMock()));
        _setAddressEnv("VERIFIER_N16", address(new ProductionVerifierMock()));
        _setAddressEnv("VERIFIER_N32", address(new ProductionVerifierMock()));
        _setAddressEnv("VERIFIER_N64", address(new ProductionVerifierMock()));
        _setAddressEnv("VERIFIER_N128", address(new ProductionVerifierMock()));

        vm.setEnv("SECURITY_DELAY", vm.toString(SECURITY_DELAY));
        // Optional input: an operator's exported value must not leak into the first verification.
        vm.setEnv("PRODUCTION_LIGHT_CLIENTS", "");
        address launchToken = address(new TestERC20());
        vm.setEnv(
            "PRODUCTION_ESCROW_CONFIG",
            string.concat('{"clients":["eth-main"],"tokens":["', vm.toString(launchToken), '"],"limits":["1000000"]}')
        );
    }

    /// @notice Deploy, verify, and the two preconditions that cannot be checked after the fact.
    ///
    /// All of it lives in ONE test function on purpose. `vm.setEnv` writes the PROCESS
    /// environment, which is shared across test functions while each function gets its own EVM
    /// state — so a second function reads the first function's addresses and finds no code at
    /// them. Forge also runs functions in parallel, which makes the clobbering nondeterministic.
    /// Splitting these apart is what made this file fail intermittently.
    function testProductionDeployVerifyAndRejectBrokenConfigs() public {
        _setValidEnv();

        string memory deployment = new ProductionDeploy().run();
        _setAddressEnv("ACCESS_MANAGER", deployment.readAddress(".accessManager"));
        _setAddressEnv("SIGNATURE_VERIFIER", deployment.readAddress(".signatureVerifier"));
        _setAddressEnv("ICS26_ROUTER", deployment.readAddress(".ics26Router"));
        _setAddressEnv("ICS20_TRANSFER", deployment.readAddress(".ics20Transfer"));

        assertTrue(ICS20Transfer(deployment.readAddress(".ics20Transfer")).requiresPrecreatedEscrows());
        assertTrue(ICS20Transfer(deployment.readAddress(".ics20Transfer")).isEscrowActive("eth-main"));
        assertTrue(new ProductionVerify().run());

        _checkUpgradeGuardianCancels(deployment);
        _checkRelayers(deployment);

        ProductionVerify verifier = new ProductionVerify();
        address configuredUpgrader = vm.envAddress("UPGRADER_ACCOUNT");
        address configuredUnpauser = vm.envAddress("UNPAUSER_ACCOUNT");
        address configuredRateLimiter = vm.envAddress("RATE_LIMITER_ACCOUNT");
        address configuredGuardian = vm.envAddress("UPGRADE_GUARDIAN_ACCOUNT");
        address configuredRelayer2 = vm.envAddress("RELAYER_ACCOUNT_2");

        // #613 9.3: a second relayer named here must hold the role, and be a key of its own.
        _setAddressEnv("RELAYER_ACCOUNT_2", address(0xB00B));
        vm.expectRevert("relayer 2 role delay mismatch");
        verifier.run();
        _setAddressEnv("RELAYER_ACCOUNT_2", vm.envAddress("RELAYER_ACCOUNT"));
        vm.expectRevert("role separation failure");
        verifier.run();
        _setAddressEnv("RELAYER_ACCOUNT_2", configuredRelayer2);

        // Verification must reject a deployment where nobody can cancel a scheduled upgrade in time: the guardian
        // account does not hold the role, or UPGRADER_ROLE is back on its default guardian, governance.
        _setAddressEnv("UPGRADE_GUARDIAN_ACCOUNT", address(0xB009));
        vm.expectRevert("upgrade guardian role missing");
        verifier.run();
        _setAddressEnv("UPGRADE_GUARDIAN_ACCOUNT", configuredGuardian);

        AccessManager manager = AccessManager(vm.envAddress("ACCESS_MANAGER"));
        vm.prank(vm.envAddress("GOVERNANCE_ADMIN"));
        manager.setRoleGuardian(IBCRolesLib.UPGRADER_ROLE, IBCRolesLib.ADMIN_ROLE);
        vm.expectRevert("upgrader guardian mismatch");
        verifier.run();
        vm.prank(vm.envAddress("GOVERNANCE_ADMIN"));
        manager.setRoleGuardian(IBCRolesLib.UPGRADER_ROLE, IBCRolesLib.UPGRADE_GUARDIAN_ROLE);
        assertTrue(verifier.run());

        // Verification must reject old deployments that predate deploy-time role separation.
        _setAddressEnv("UNPAUSER_ACCOUNT", vm.envAddress("PAUSER_1"));
        vm.expectRevert("role separation failure");
        verifier.run();
        _setAddressEnv("UNPAUSER_ACCOUNT", configuredUnpauser);

        // The upgrade role must remain contract-owned after deployment, not only at bootstrap.
        _setAddressEnv("UPGRADER_ACCOUNT", address(0xB007));
        vm.expectRevert("upgrader must be a contract");
        verifier.run();
        _setAddressEnv("UPGRADER_ACCOUNT", configuredUpgrader);

        // The launch-gate role is part of the same separation invariant as the
        // original eight privileged principals.
        _setAddressEnv("RATE_LIMITER_ACCOUNT", vm.envAddress("RELAYER_ACCOUNT"));
        vm.expectRevert("role separation failure");
        verifier.run();
        _setAddressEnv("RATE_LIMITER_ACCOUNT", configuredRateLimiter);

        // A registered bucket verifier that accepts a junk proof checks nothing (#604).
        vm.mockCall(vm.envAddress("VERIFIER_N8"), abi.encodePacked(IGroth16Verifier.verifyProof.selector), "");
        vm.expectRevert("bucket verifier accepts a junk proof");
        verifier.run();
        vm.clearMockedCalls();

        // Verification must reject a launch id in the permissionless `client-` namespace, including
        // deployments that predate the deploy-time check.
        string memory launchConfig = vm.envString("PRODUCTION_ESCROW_CONFIG");
        vm.setEnv(
            "PRODUCTION_ESCROW_CONFIG",
            string.concat(
                '{"clients":["client-0"],"tokens":["',
                vm.toString(launchConfig.readAddressArray(".tokens")[0]),
                '"],"limits":["1000000"]}'
            )
        );
        vm.expectRevert("production client id must be a custom id");
        verifier.run();
        vm.setEnv("PRODUCTION_ESCROW_CONFIG", launchConfig);

        // Optional launch-client registration check: the launch clients are registered through governance after
        // the bootstrap, so it only runs once PRODUCTION_LIGHT_CLIENTS is set. The governed addClient round trip
        // (two timelocks) is not replayed here; getClient is mocked to stand in for its result, and the client's
        // getters for a deployed SpectreClient.
        address router = vm.envAddress("ICS26_ROUTER");
        address lightClient = address(new ProductionVerifierMock());
        LaunchTrustRoot memory root = _baseTrustRoot(lightClient);
        _mockSpectreClient(root, false);
        vm.setEnv("PRODUCTION_LIGHT_CLIENTS", _lightClientsJson(root, 1));

        vm.expectRevert("launch client not registered");
        verifier.run();

        vm.mockCall(router, abi.encodeCall(IICS02Client.getClient, ("eth-main")), abi.encode(lightClient));
        assertTrue(verifier.run());

        // #599 LC-12: the registered client must start from the trust root recorded when it was created.
        LaunchTrustRoot memory wrong = _baseTrustRoot(lightClient);
        wrong.chainId = "other-1";
        _expectLightClientsRejected(verifier, wrong, "launch client chain id mismatch");

        wrong = _baseTrustRoot(lightClient);
        wrong.consensusStateHash = keccak256("another block");
        _expectLightClientsRejected(verifier, wrong, "launch client trust root mismatch");

        // The client holds no consensus state at a height it was not created from, and reverts there.
        wrong = _baseTrustRoot(lightClient);
        wrong.trustedHeight += 1;
        _expectLightClientsRejected(verifier, wrong, "launch client has no consensus state at the trusted height");

        wrong = _baseTrustRoot(lightClient);
        wrong.trustingPeriod = 1;
        _expectLightClientsRejected(verifier, wrong, "launch client trusting period mismatch");

        wrong = _baseTrustRoot(lightClient);
        wrong.unbondingPeriod = 1;
        _expectLightClientsRejected(verifier, wrong, "launch client unbonding period mismatch");

        wrong = _baseTrustRoot(lightClient);
        wrong.consensusStateHash = bytes32(0);
        _expectLightClientsRejected(verifier, wrong, "expected trust root is empty");

        _mockSpectreClient(root, true);
        _expectLightClientsRejected(verifier, root, "launch client is frozen");
        _mockSpectreClient(root, false);

        // An address-only entry, the format from before LC-12, says nothing about the trust root.
        vm.setEnv("PRODUCTION_LIGHT_CLIENTS", string.concat('{"lightClients":["', vm.toString(lightClient), '"]}'));
        vm.expectRevert("light client trust root missing");
        verifier.run();

        vm.mockCall(router, abi.encodeCall(IICS02Client.getClient, ("eth-main")), abi.encode(address(0xBAD)));
        _expectLightClientsRejected(verifier, root, "launch client address mismatch");
        vm.clearMockedCalls();

        _expectLightClientsRejected(verifier, _baseTrustRoot(address(0xBAD)), "expected light client has no code");

        vm.setEnv("PRODUCTION_LIGHT_CLIENTS", _lightClientsJson(root, 2));
        vm.expectRevert("light client count mismatch");
        verifier.run();

        vm.setEnv("PRODUCTION_LIGHT_CLIENTS", "");
        assertTrue(verifier.run());

        ProductionDeploy deployer = new ProductionDeploy();

        _setValidEnv();
        _setAddressEnv("VERIFIER_N4", address(0xBEEF));
        vm.expectRevert("all verifier buckets require deployed code");
        deployer.run();

        _setValidEnv();
        _setAddressEnv("VERIFIER_N8", vm.envAddress("VERIFIER_N4"));
        vm.expectRevert("verifier buckets must be distinct contracts");
        deployer.run();

        _setValidEnv();
        _setAddressEnv("UNPAUSER_ACCOUNT", vm.envAddress("PAUSER_1"));
        vm.expectRevert("role separation failure");
        deployer.run();

        // The guardian may be a pauser (_checkPauserAsUpgradeGuardian), but no other principal: as the unpauser, one
        // key could reopen a bridge paused for an exploit and cancel the fix; as the upgrader, it would guard itself.
        _setValidEnv();
        _setAddressEnv("UPGRADE_GUARDIAN_ACCOUNT", vm.envAddress("UNPAUSER_ACCOUNT"));
        vm.expectRevert("role separation failure");
        deployer.run();

        _setValidEnv();
        _setAddressEnv("UPGRADE_GUARDIAN_ACCOUNT", vm.envAddress("UPGRADER_ACCOUNT"));
        vm.expectRevert("role separation failure");
        deployer.run();

        // The guardian is optional, but a value that is set must be an address: a typo is not read as "none".
        _setValidEnv();
        vm.setEnv("UPGRADE_GUARDIAN_ACCOUNT", "0xnot-an-address");
        vm.expectRevert();
        deployer.run();

        // #613 9.3: the second relayer is another operator's key, so it is never the first relayer's key, nor any
        // other principal's. Like the guardian, a value that is set must be an address.
        _setValidEnv();
        _setAddressEnv("RELAYER_ACCOUNT_2", vm.envAddress("RELAYER_ACCOUNT"));
        vm.expectRevert("role separation failure");
        deployer.run();

        _setValidEnv();
        _setAddressEnv("RELAYER_ACCOUNT_2", vm.envAddress("PAUSER_1"));
        vm.expectRevert("role separation failure");
        deployer.run();

        _setValidEnv();
        vm.setEnv("RELAYER_ACCOUNT_2", "0xnot-an-address");
        vm.expectRevert();
        deployer.run();

        // Last, because each replaces the deployment the environment points at.
        _checkPauserAsUpgradeGuardian();
        _checkOptionalUpgradeGuardian();
        _checkOptionalSecondRelayer();
    }

    /// @dev #613 9.3: both operators' keys can call every relayer function on the router at once; any other key can
    ///      call none of them, so nobody else can finish an acknowledgement or a timeout.
    function _checkRelayers(string memory deployment) internal view {
        AccessManager manager = AccessManager(deployment.readAddress(".accessManager"));
        address router = deployment.readAddress(".ics26Router");
        bytes4[] memory selectors = IBCSelectorLib.ics26RelayerSelectors();
        address[3] memory callers =
            [vm.envAddress("RELAYER_ACCOUNT"), vm.envAddress("RELAYER_ACCOUNT_2"), address(0xB00B)];

        for (uint256 i = 0; i < selectors.length; ++i) {
            for (uint256 j = 0; j < callers.length; ++j) {
                (bool immediate, uint32 delay) = manager.canCall(callers[j], router, selectors[i]);
                assertEq(immediate, j < 2);
                assertEq(delay, 0);
            }
        }
    }

    /// @dev #613 9.3: the second relayer is optional. Deployed without one, only RELAYER_ACCOUNT relays, and
    ///      verification follows the variable. Governance then adds the second operator with the call the runbook
    ///      names.
    function _checkOptionalSecondRelayer() internal {
        _setValidEnv();
        address relayer2 = vm.envAddress("RELAYER_ACCOUNT_2");
        vm.setEnv("RELAYER_ACCOUNT_2", "");
        string memory deployment = _deployWithoutGasMetering();
        AccessManager manager = AccessManager(deployment.readAddress(".accessManager"));
        ProductionVerify verifier = new ProductionVerify();

        (bool member,) = manager.hasRole(IBCRolesLib.RELAYER_ROLE, relayer2);
        assertFalse(member);
        assertTrue(verifier.run());

        // Naming a second relayer the deployment does not have is refused.
        _setAddressEnv("RELAYER_ACCOUNT_2", relayer2);
        vm.expectRevert("relayer 2 role delay mismatch");
        verifier.run();

        vm.prank(vm.envAddress("GOVERNANCE_ADMIN"));
        manager.grantRole(IBCRolesLib.RELAYER_ROLE, relayer2, 0);
        assertTrue(verifier.run());
        _checkRelayers(deployment);
    }

    /// @dev #599 GOV-01: the upgrade guardian may be one of the pausers. The deployment and its verification accept
    ///      it, the account keeps its zero-delay PAUSER_ROLE, and it cancels a scheduled upgrade like any guardian.
    function _checkPauserAsUpgradeGuardian() internal {
        _setValidEnv();
        address pauser = vm.envAddress("PAUSER_2");
        _setAddressEnv("UPGRADE_GUARDIAN_ACCOUNT", pauser);
        string memory deployment = _deployWithoutGasMetering();
        AccessManager manager = AccessManager(deployment.readAddress(".accessManager"));

        assertTrue(new ProductionVerify().run());
        assertEq(manager.getRoleGuardian(IBCRolesLib.UPGRADER_ROLE), IBCRolesLib.UPGRADE_GUARDIAN_ROLE);
        (bool guardian,) = manager.hasRole(IBCRolesLib.UPGRADE_GUARDIAN_ROLE, pauser);
        (bool isPauser, uint32 pauserDelay) = manager.hasRole(IBCRolesLib.PAUSER_ROLE, pauser);
        assertTrue(guardian);
        assertTrue(isPauser);
        assertEq(pauserDelay, 0);
        _checkUpgradeGuardianCancels(deployment);
    }

    /// @dev Deploys from the current environment and points the verification variables at the result. Each extra
    ///      full deployment would take this test past forge's gas limit (gas_limit = 2^30); its gas is not what is
    ///      under test.
    function _deployWithoutGasMetering() internal returns (string memory deployment) {
        vm.pauseGasMetering();
        deployment = new ProductionDeploy().run();
        vm.resumeGasMetering();
        _setAddressEnv("ACCESS_MANAGER", deployment.readAddress(".accessManager"));
        _setAddressEnv("SIGNATURE_VERIFIER", deployment.readAddress(".signatureVerifier"));
        _setAddressEnv("ICS26_ROUTER", deployment.readAddress(".ics26Router"));
        _setAddressEnv("ICS20_TRANSFER", deployment.readAddress(".ics20Transfer"));
    }

    /// @dev #599 GOV-01: the upgrade guardian is optional. Deployed without one, governance stays the only account
    ///      that can cancel a scheduled upgrade, and verification follows the variable. Governance then adds a
    ///      guardian to the running deployment with the two calls the runbook names.
    function _checkOptionalUpgradeGuardian() internal {
        _setValidEnv();
        address guardian = vm.envAddress("UPGRADE_GUARDIAN_ACCOUNT");
        vm.setEnv("UPGRADE_GUARDIAN_ACCOUNT", "");
        string memory deployment = _deployWithoutGasMetering();
        AccessManager manager = AccessManager(deployment.readAddress(".accessManager"));
        ProductionVerify verifier = new ProductionVerify();

        assertEq(manager.getRoleGuardian(IBCRolesLib.UPGRADER_ROLE), IBCRolesLib.ADMIN_ROLE);
        (bool member,) = manager.hasRole(IBCRolesLib.UPGRADE_GUARDIAN_ROLE, guardian);
        assertFalse(member);
        assertTrue(verifier.run());

        // Naming a guardian the deployment does not have is refused.
        _setAddressEnv("UPGRADE_GUARDIAN_ACCOUNT", guardian);
        vm.expectRevert("upgrader guardian mismatch");
        verifier.run();

        vm.startPrank(vm.envAddress("GOVERNANCE_ADMIN"));
        manager.setRoleGuardian(IBCRolesLib.UPGRADER_ROLE, IBCRolesLib.UPGRADE_GUARDIAN_ROLE);
        manager.grantRole(IBCRolesLib.UPGRADE_GUARDIAN_ROLE, guardian, 0);
        vm.stopPrank();
        assertTrue(verifier.run());
        _checkUpgradeGuardianCancels(deployment);

        // Once there is one, leaving the variable empty is refused: it would claim there is none.
        vm.setEnv("UPGRADE_GUARDIAN_ACCOUNT", "");
        vm.expectRevert("upgrader guardian set: set UPGRADE_GUARDIAN_ACCOUNT");
        verifier.run();
    }

    /// @dev GOV-01: everything UPGRADER_ROLE schedules, a router upgrade and a bucket change alike, can be cancelled
    ///      by the guardian before it matures. Governance could not do this in time: its own timelock is at least
    ///      as long as the upgrade delay. The guardian cannot schedule anything itself.
    function _checkUpgradeGuardianCancels(string memory deployment) internal {
        AccessManager manager = AccessManager(deployment.readAddress(".accessManager"));
        address upgrader = vm.envAddress("UPGRADER_ACCOUNT");
        address guardian = vm.envAddress("UPGRADE_GUARDIAN_ACCOUNT");

        address[2] memory targets =
            [deployment.readAddress(".ics26Router"), deployment.readAddress(".signatureVerifier")];
        bytes4[2] memory selectors = [UUPSUpgradeable.upgradeToAndCall.selector, SignatureVerifier.setBucket.selector];
        bytes[2] memory calls = [
            abi.encodeCall(UUPSUpgradeable.upgradeToAndCall, (address(0xDEAD), "")),
            abi.encodeCall(SignatureVerifier.setBucket, (uint16(4), address(0xDEAD)))
        ];

        for (uint256 i = 0; i < targets.length; ++i) {
            vm.prank(guardian);
            vm.expectRevert(
                abi.encodeWithSelector(
                    IAccessManager.AccessManagerUnauthorizedCall.selector, guardian, targets[i], selectors[i]
                )
            );
            manager.schedule(targets[i], calls[i], 0);

            vm.prank(upgrader);
            (bytes32 operationId,) = manager.schedule(targets[i], calls[i], 0);
            // vm.getBlockTimestamp, not block.timestamp: under via-IR the latter can be read once and reused across
            // the vm.warp below, on the next loop iteration.
            assertEq(manager.getSchedule(operationId), vm.getBlockTimestamp() + SECURITY_DELAY);

            vm.prank(guardian);
            manager.cancel(upgrader, targets[i], calls[i]);
            assertEq(manager.getSchedule(operationId), 0);

            vm.warp(vm.getBlockTimestamp() + SECURITY_DELAY + 1);
            vm.prank(upgrader);
            vm.expectRevert(abi.encodeWithSelector(IAccessManager.AccessManagerNotScheduled.selector, operationId));
            manager.execute(targets[i], calls[i]);
        }
    }

    /// @dev The trust root a launch client was created from, as `relayer genesis` prints it.
    function _baseTrustRoot(address client) internal pure returns (LaunchTrustRoot memory) {
        return LaunchTrustRoot({
            client: client,
            chainId: "cosmoshub-4",
            trustedHeight: 1234,
            consensusStateHash: keccak256("trusted consensus state"),
            trustingPeriod: 1_209_600,
            unbondingPeriod: 1_814_400
        });
    }

    /// @dev Stands in for a SpectreClient created from `root` and since moved on by the relayer.
    function _mockSpectreClient(LaunchTrustRoot memory root, bool frozen) internal {
        ISpectreTendermintMsgs.ClientState memory state = ISpectreTendermintMsgs.ClientState({
            chainId: root.chainId,
            trustLevel: ISpectreTendermintMsgs.TrustThreshold({ numerator: 2, denominator: 3 }),
            latestHeight: IICS02ClientMsgs.Height({
                    revisionNumber: 4, revisionHeight: uint64(root.trustedHeight) + 100
                }),
            trustingPeriod: uint32(root.trustingPeriod),
            unbondingPeriod: uint32(root.unbondingPeriod),
            isFrozen: frozen,
            clockDrift: 30
        });
        vm.mockCall(root.client, abi.encodeCall(ILightClient.getClientState, ()), abi.encode(abi.encode(state)));
        vm.mockCall(
            root.client,
            abi.encodeCall(ISpectreClient.getConsensusStateHash, (uint64(root.trustedHeight))),
            abi.encode(root.consensusStateHash)
        );
        // As SpectreStore.getConsensusStateHash does for a height with no consensus state.
        vm.mockCallRevert(
            root.client,
            abi.encodeCall(ISpectreClient.getConsensusStateHash, (uint64(root.trustedHeight) + 1)),
            abi.encodeWithSelector(ISpectreClientErrors.ConsensusStateNotFound.selector)
        );
    }

    function _lightClientsJson(LaunchTrustRoot memory root, uint256 copies) internal pure returns (string memory json) {
        string memory entry = string.concat(
            '{"address":"',
            vm.toString(root.client),
            '","chainId":"',
            root.chainId,
            '","trustedHeight":',
            vm.toString(root.trustedHeight),
            ',"consensusStateHash":"',
            vm.toString(root.consensusStateHash),
            '","trustingPeriod":',
            vm.toString(root.trustingPeriod),
            ',"unbondingPeriod":',
            vm.toString(root.unbondingPeriod),
            "}"
        );
        json = '{"lightClients":[';
        for (uint256 i = 0; i < copies; ++i) {
            json = string.concat(json, i == 0 ? "" : ",", entry);
        }
        json = string.concat(json, "]}");
    }

    function _expectLightClientsRejected(
        ProductionVerify verifier,
        LaunchTrustRoot memory expected,
        string memory reason
    )
        internal
    {
        vm.setEnv("PRODUCTION_LIGHT_CLIENTS", _lightClientsJson(expected, 1));
        vm.expectRevert(bytes(reason));
        verifier.run();
    }

    function _setAddressEnv(string memory name, address value) internal {
        vm.setEnv(name, vm.toString(value));
    }
}
