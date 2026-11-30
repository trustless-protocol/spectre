// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

// solhint-disable custom-errors,max-line-length,max-states-count

import { Test } from "forge-std/Test.sol";

import { IICS26RouterMsgs } from "contracts/core/messages/IICS26RouterMsgs.sol";
import { IICS20TransferMsgs } from "contracts/apps/ics20/messages/IICS20TransferMsgs.sol";

import { IERC20 } from "@openzeppelin-contracts/token/ERC20/IERC20.sol";

import { IbcImpl } from "test/utils/IbcImpl.sol";
import { TestHelper } from "test/utils/TestHelper.sol";
import { IntegrationEnv } from "test/utils/IntegrationEnv.sol";
import { TestERC20 } from "test/mocks/TestERC20.sol";
import { Strings } from "@openzeppelin-contracts/utils/Strings.sol";
import { ICS20Lib } from "contracts/apps/ics20/libraries/ICS20Lib.sol";
import { Escrow } from "contracts/apps/ics20/Escrow.sol";
import { IBCRolesLib } from "contracts/shared/access/IBCRolesLib.sol";

/// @notice The escrow rate limit of chain A against a counterparty B that A's light client no longer protects.
/// @dev Both chains run the real router and ICS20Transfer. A's light client reads B's commitments directly, so a
/// forged packet is a commitment written into B's storage that B never made: what a broken light client of B on A
/// would accept. Everything B does is honest. The limit is meant to bound what such an attacker can take per day.
contract ICS20RateLimitTest is Test {
    IbcImpl public ibcImplA;
    IbcImpl public ibcImplB;

    TestHelper public th = new TestHelper();
    IntegrationEnv public integrationEnv = new IntegrationEnv();

    /// @dev A token native to A
    TestERC20 public tokenA;
    /// @dev A token native to B
    TestERC20 public tokenB;

    uint256 internal constant LIMIT = 1000;
    uint256 internal constant BACKING = 10 * LIMIT;
    uint256 internal constant ROUNDS = 5;

    address internal attacker = makeAddr("attacker");
    address internal attackerOnB = makeAddr("attackerOnB");

    /// @dev Sequences of the packets forged as B's, far above any B sends
    uint64 private _forgedSequence = 1_000_000;

    function setUp() public {
        ibcImplA = new IbcImpl(integrationEnv.permit2());
        ibcImplB = new IbcImpl(integrationEnv.permit2());
        assertEq(ibcImplA.addCounterpartyImpl(ibcImplB, th.FIRST_CLIENT_ID()), th.FIRST_CLIENT_ID());
        assertEq(ibcImplB.addCounterpartyImpl(ibcImplA, th.FIRST_CLIENT_ID()), th.FIRST_CLIENT_ID());

        tokenA = new TestERC20();
        tokenB = new TestERC20();

        // IbcImpl makes its deployer, this contract, the admin of its AccessManager
        ibcImplA.accessManager().grantRole(IBCRolesLib.RATE_LIMITER_ROLE, address(this), 0);
    }

    /// @notice #613 12.2, mint path: a forged receive mints vouchers of B's token on A, and sending them back makes B
    /// release the real tokens behind them. Crediting the send back on its success acknowledgement let the cycle
    /// repeat with no capital, each round draining one more limit from B's escrow.
    function test_mintPath_receiveSendBackCycleDrainsAtMostOneLimit() public {
        IERC20 voucher = _backVouchersOfB();
        _escrowA().setRateLimit(address(voucher), LIMIT);

        for (uint256 round = 1; round <= ROUNDS; ++round) {
            bytes[] memory acks = ibcImplA.recvPacket(_forgeFromB(Strings.toHexString(address(tokenB)), LIMIT));
            assertEq(acks, round == 1 ? th.SINGLE_SUCCESS_ACK() : th.SINGLE_ERROR_ACK(), "forged receive outcome");

            uint256 held = voucher.balanceOf(attacker);
            if (held != 0) {
                _sendBackToB(voucher, held);
            }
        }

        assertEq(tokenB.balanceOf(attackerOnB), LIMIT, "B released at most one limit");
        assertEq(tokenB.balanceOf(_escrowBAddress()), BACKING - LIMIT, "B's escrow lost at most one limit");
        assertEq(_escrowA().getDailyUsage(address(voucher)), LIMIT, "settled sends free no capacity");
    }

    /// @notice #613 12.2, escrow path: a forged receive releases A's escrowed tokens, and depositing them again makes B
    /// mint vouchers that A's escrow no longer backs. Crediting the deposit on its success acknowledgement let the
    /// cycle repeat, each round leaving one more limit of B's vouchers unbacked.
    function test_escrowPath_receiveSendBackCycleUnbacksAtMostOneLimit() public {
        IERC20 voucherOnB = _backVouchersOfA();
        _escrowA().setRateLimit(address(tokenA), LIMIT);
        string memory returningDenom = string.concat(
            ICS20Lib.DEFAULT_PORT_ID, "/", th.FIRST_CLIENT_ID(), "/", Strings.toHexString(address(tokenA))
        );

        for (uint256 round = 1; round <= ROUNDS; ++round) {
            bytes[] memory acks = ibcImplA.recvPacket(_forgeFromB(returningDenom, LIMIT));
            assertEq(acks, round == 1 ? th.SINGLE_SUCCESS_ACK() : th.SINGLE_ERROR_ACK(), "forged receive outcome");

            uint256 held = tokenA.balanceOf(attacker);
            if (held != 0) {
                _sendBackToB(tokenA, held);
            }
        }

        assertEq(voucherOnB.balanceOf(attackerOnB), LIMIT, "B minted at most one limit for the attacker");
        assertEq(tokenA.balanceOf(address(_escrowA())), BACKING, "the attacker deposited back what it took");
        assertEq(voucherOnB.totalSupply() - tokenA.balanceOf(address(_escrowA())), LIMIT, "at most one limit unbacked");
        assertEq(_escrowA().getDailyUsage(address(tokenA)), LIMIT, "settled sends free no capacity");
    }

    // ==================== helpers ====================

    /// @notice Honest users move `BACKING` of B's token to A: B escrows it, A mints vouchers
    function _backVouchersOfB() internal returns (IERC20 voucher) {
        address user = makeAddr("honestOnB");
        tokenB.mint(user, BACKING);
        IICS26RouterMsgs.Packet memory packet =
            ibcImplB.sendTransferAsUser(tokenB, user, Strings.toHexString(makeAddr("honestOnA")), BACKING);
        ibcImplB.ackPacket(packet, ibcImplA.recvPacket(packet));

        voucher = IERC20(
            ibcImplA.ics20Transfer()
                .ibcERC20Contract(
                    string.concat(
                        ICS20Lib.DEFAULT_PORT_ID, "/", th.FIRST_CLIENT_ID(), "/", Strings.toHexString(address(tokenB))
                    )
                )
        );
        assertEq(tokenB.balanceOf(_escrowBAddress()), BACKING);
    }

    /// @notice Honest users move `BACKING` of A's token to B: A escrows it, B mints vouchers
    function _backVouchersOfA() internal returns (IERC20 voucherOnB) {
        address user = makeAddr("honestOnA");
        tokenA.mint(user, BACKING);
        IICS26RouterMsgs.Packet memory packet =
            ibcImplA.sendTransferAsUser(tokenA, user, Strings.toHexString(makeAddr("honestOnB")), BACKING);
        ibcImplA.ackPacket(packet, ibcImplB.recvPacket(packet));

        voucherOnB = IERC20(
            ibcImplB.ics20Transfer()
                .ibcERC20Contract(
                    string.concat(
                        ICS20Lib.DEFAULT_PORT_ID, "/", th.FIRST_CLIENT_ID(), "/", Strings.toHexString(address(tokenA))
                    )
                )
        );
        assertEq(tokenA.balanceOf(address(_escrowA())), BACKING);
    }

    /// @notice A packet from B to the attacker on A that B never sent, made provable on A
    function _forgeFromB(string memory denom, uint256 amount) internal returns (IICS26RouterMsgs.Packet memory packet) {
        packet = IICS26RouterMsgs.Packet({
            sequence: _forgedSequence++,
            sourceClient: th.FIRST_CLIENT_ID(),
            destClient: th.FIRST_CLIENT_ID(),
            timeoutTimestamp: uint64(block.timestamp + 1 hours),
            payloads: new IICS26RouterMsgs.Payload[](1)
        });
        packet.payloads[0] = IICS26RouterMsgs.Payload({
            sourcePort: ICS20Lib.DEFAULT_PORT_ID,
            destPort: ICS20Lib.DEFAULT_PORT_ID,
            version: ICS20Lib.ICS20_VERSION,
            encoding: ICS20Lib.ICS20_ENCODING,
            value: abi.encode(
                IICS20TransferMsgs.FungibleTokenPacketData({
                    denom: denom, sender: "forger", receiver: Strings.toHexString(attacker), amount: amount, memo: ""
                })
            )
        });
        ibcImplB.cheatPacketCommitment(packet);
    }

    /// @notice The attacker sends `amount` of `token` from A to its own account on B, and the packet is delivered and
    /// acknowledged honestly
    function _sendBackToB(IERC20 token, uint256 amount) internal returns (IICS26RouterMsgs.Packet memory packet) {
        packet = ibcImplA.sendTransferAsUser(token, attacker, Strings.toHexString(attackerOnB), amount);
        bytes[] memory acks = ibcImplB.recvPacket(packet);
        assertEq(acks, th.SINGLE_SUCCESS_ACK(), "B accepts the send back");
        ibcImplA.ackPacket(packet, acks);
    }

    function _escrowA() internal view returns (Escrow) {
        return Escrow(ibcImplA.ics20Transfer().getEscrow(th.FIRST_CLIENT_ID()));
    }

    function _escrowBAddress() internal view returns (address) {
        return ibcImplB.ics20Transfer().getEscrow(th.FIRST_CLIENT_ID());
    }
}
