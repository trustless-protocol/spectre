// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

// solhint-disable custom-errors,max-line-length,max-states-count,ordering,immutable-vars-naming

import { Test } from "forge-std/Test.sol";

import { IICS26RouterMsgs } from "contracts/core/messages/IICS26RouterMsgs.sol";
import { IICS20TransferMsgs } from "contracts/apps/ics20/messages/IICS20TransferMsgs.sol";
import { IIBCAppCallbacks } from "contracts/core/messages/IIBCAppCallbacks.sol";

import { IERC20 } from "@openzeppelin-contracts/token/ERC20/IERC20.sol";
import { IICS26Router } from "contracts/core/interfaces/IICS26Router.sol";
import { IRateLimitErrors } from "contracts/apps/ics20/errors/IRateLimitErrors.sol";

import { ICS20Transfer } from "contracts/apps/ics20/ICS20Transfer.sol";
import { Escrow } from "contracts/apps/ics20/Escrow.sol";
import { IBCERC20 } from "contracts/apps/ics20/IBCERC20.sol";
import { TestERC20 } from "test/mocks/TestERC20.sol";
import { ICS20Lib } from "contracts/apps/ics20/libraries/ICS20Lib.sol";
import { ICS24Host } from "contracts/core/libraries/ICS24Host.sol";
import { Strings } from "@openzeppelin-contracts/utils/Strings.sol";
import { ERC1967Proxy } from "@openzeppelin-contracts/proxy/ERC1967/ERC1967Proxy.sol";
import { AccessManager } from "@openzeppelin-contracts/access/manager/AccessManager.sol";
import { IBCRolesLib } from "contracts/shared/access/IBCRolesLib.sol";
import { IntegrationEnv } from "test/utils/IntegrationEnv.sol";

/// @notice Plays an attacker who can forge any packet and acknowledgement (a broken light client) against one
/// escrow's token: receives, sends, success and error acknowledgements, timeouts and the passing of time, in any
/// order. It records every payout the escrow makes, and checks that the rate limit refuses only what it must.
contract RateLimitHandler is Test {
    string internal constant CLIENT = "client-under-test";
    string internal constant COUNTERPARTY = "counterparty-client";

    /// @notice An outgoing packet that is not settled yet
    /// @param sequence The packet sequence
    /// @param amount The amount it carries
    struct Pending {
        uint64 sequence;
        uint256 amount;
    }

    ICS20Transfer internal immutable _ICS20;
    Escrow internal immutable _ESCROW;
    address internal immutable _ICS26;
    IERC20 public immutable token;
    uint256 public immutable limit;
    address public immutable attacker;
    /// @dev Whether `token` is a voucher of a counterparty-native denom, rather than a token native here
    bool internal immutable _VOUCHER;

    Pending[] internal _pending;
    uint64 internal _nextSendSequence = 1;
    uint64 internal _nextRecvSequence = 1;

    uint256[] internal _payoutTimes;
    uint256[] internal _payoutAmounts;

    uint256 public receivesPaid;
    uint256 public receivesRefused;
    uint256 public refundsPaid;
    uint256 public refundsRefused;
    uint256 public successAcks;

    constructor(
        ICS20Transfer ics20_,
        Escrow escrow_,
        address ics26_,
        IERC20 token_,
        uint256 limit_,
        address attacker_,
        bool voucher_
    ) {
        _ICS20 = ics20_;
        _ESCROW = escrow_;
        _ICS26 = ics26_;
        token = token_;
        limit = limit_;
        attacker = attacker_;
        _VOUCHER = voucher_;
    }

    /// @notice A forged receive of `amount` to the attacker
    function recv(uint256 amount) external {
        amount = bound(amount, 1, 2 * limit);
        IIBCAppCallbacks.OnRecvPacketCallback memory recvMsg = _recvMsg(amount, _nextRecvSequence++);
        uint256 usage = _ESCROW.getDailyUsage(address(token));

        vm.prank(_ICS26);
        (bool ok, bytes memory returnData) = address(_ICS20).call(abi.encodeCall(ICS20Transfer.onRecvPacket, (recvMsg)));
        _checkOutcome(ok, returnData, usage, amount);
        if (ok) {
            receivesPaid += amount;
        } else {
            receivesRefused++;
        }
    }

    /// @notice The attacker sends up to the limit of what it holds back to the counterparty
    function send(uint256 amount) external {
        uint256 balance = token.balanceOf(attacker);
        if (balance == 0) {
            return;
        }
        amount = bound(amount, 1, balance < limit ? balance : limit);
        uint64 sequence = _nextSendSequence++;
        uint256 usage = _ESCROW.getDailyUsage(address(token));
        IICS20TransferMsgs.SendTransferMsg memory sendMsg = IICS20TransferMsgs.SendTransferMsg({
            denom: address(token),
            amount: amount,
            receiver: "cosmos1attacker",
            sourceClient: CLIENT,
            destPort: ICS20Lib.DEFAULT_PORT_ID,
            timeoutTimestamp: uint64(vm.getBlockTimestamp() + 1 days),
            memo: ""
        });

        vm.mockCall(_ICS26, IICS26Router.sendPacket.selector, abi.encode(sequence));
        vm.startPrank(attacker);
        token.approve(address(_ICS20), amount);
        _ICS20.sendTransfer(sendMsg);
        vm.stopPrank();

        _pending.push(Pending({ sequence: sequence, amount: amount }));
        assertEq(_ESCROW.getDailyUsage(address(token)), usage, "a send must not change usage");
    }

    /// @notice A forged success acknowledgement of a pending packet
    function ackSuccess(uint256 index) external {
        if (_pending.length == 0) {
            return;
        }
        index %= _pending.length;
        Pending memory packet = _pending[index];
        uint256 usage = _ESCROW.getDailyUsage(address(token));

        vm.prank(_ICS26);
        _ICS20.onAcknowledgementPacket(_ackMsg(packet, true));

        _remove(index);
        successAcks++;
        assertEq(_ESCROW.getDailyUsage(address(token)), usage, "a success ack must not change usage");
    }

    /// @notice A forged error acknowledgement of a pending packet
    function ackError(uint256 index) external {
        _refund(index, false);
    }

    /// @notice A forged timeout of a pending packet
    function timeout(uint256 index) external {
        _refund(index, true);
    }

    /// @notice Lets up to eight hours pass
    function warp(uint256 secs) external {
        vm.warp(vm.getBlockTimestamp() + bound(secs, 0, 8 hours));
    }

    /// @notice The sum of the payouts made at or after `from`
    function payoutsSince(uint256 from) external view returns (uint256 sum) {
        for (uint256 i = 0; i < _payoutTimes.length; ++i) {
            if (_payoutTimes[i] >= from) {
                sum += _payoutAmounts[i];
            }
        }
    }

    function _refund(uint256 index, bool viaTimeout) internal {
        if (_pending.length == 0) {
            return;
        }
        index %= _pending.length;
        Pending memory packet = _pending[index];
        uint256 usage = _ESCROW.getDailyUsage(address(token));

        bytes memory callData = viaTimeout
            ? abi.encodeCall(ICS20Transfer.onTimeoutPacket, (_timeoutMsg(packet)))
            : abi.encodeCall(ICS20Transfer.onAcknowledgementPacket, (_ackMsg(packet, false)));
        vm.prank(_ICS26);
        (bool ok, bytes memory returnData) = address(_ICS20).call(callData);
        _checkOutcome(ok, returnData, usage, packet.amount);
        if (ok) {
            _remove(index);
            refundsPaid += packet.amount;
        } else {
            // The packet stays pending, to be retried
            refundsRefused++;
        }
    }

    /// @notice A payout must go through exactly when it fits the limit, be recorded, and be charged in full; a refusal
    /// must be the limit's own error.
    function _checkOutcome(bool ok, bytes memory returnData, uint256 usage, uint256 amount) internal {
        if (usage + amount <= limit) {
            assertTrue(ok, "a payout within the limit must go through");
        } else {
            assertFalse(ok, "a payout above the limit must be refused");
            assertEq(
                returnData,
                abi.encodeWithSelector(IRateLimitErrors.RateLimitExceeded.selector, limit, usage + amount),
                "refusal mismatch"
            );
            return;
        }
        _payoutTimes.push(vm.getBlockTimestamp());
        _payoutAmounts.push(amount);
        assertEq(_ESCROW.getDailyUsage(address(token)), usage + amount, "a payout must be charged in full");
    }

    function _remove(uint256 index) internal {
        _pending[index] = _pending[_pending.length - 1];
        _pending.pop();
    }

    function _recvMsg(
        uint256 amount,
        uint64 sequence
    )
        internal
        view
        returns (IIBCAppCallbacks.OnRecvPacketCallback memory)
    {
        // A voucher is minted for the counterparty-native denom; a native token returns with its trace
        string memory denom = _VOUCHER
            ? "uatom"
            : string.concat(ICS20Lib.DEFAULT_PORT_ID, "/", COUNTERPARTY, "/", Strings.toHexString(address(token)));
        return IIBCAppCallbacks.OnRecvPacketCallback({
            sourceClient: COUNTERPARTY,
            destinationClient: CLIENT,
            sequence: sequence,
            payload: _payload(denom, "cosmos1forger", Strings.toHexString(attacker), amount),
            relayer: address(this)
        });
    }

    function _ackMsg(
        Pending memory packet,
        bool success
    )
        internal
        view
        returns (IIBCAppCallbacks.OnAcknowledgementPacketCallback memory)
    {
        return IIBCAppCallbacks.OnAcknowledgementPacketCallback({
            sourceClient: CLIENT,
            destinationClient: COUNTERPARTY,
            sequence: packet.sequence,
            payload: _sentPayload(packet.amount),
            acknowledgement: success ? ICS20Lib.SUCCESSFUL_ACKNOWLEDGEMENT_JSON : ICS24Host.UNIVERSAL_ERROR_ACK,
            relayer: address(this)
        });
    }

    function _timeoutMsg(Pending memory packet)
        internal
        view
        returns (IIBCAppCallbacks.OnTimeoutPacketCallback memory)
    {
        return IIBCAppCallbacks.OnTimeoutPacketCallback({
            sourceClient: CLIENT,
            destinationClient: COUNTERPARTY,
            sequence: packet.sequence,
            payload: _sentPayload(packet.amount),
            relayer: address(this)
        });
    }

    /// @notice The payload ICS20Transfer commits for a send of `amount` by the attacker
    function _sentPayload(uint256 amount) internal view returns (IICS26RouterMsgs.Payload memory) {
        string memory denom = _VOUCHER
            ? string.concat(ICS20Lib.DEFAULT_PORT_ID, "/", CLIENT, "/uatom")
            : Strings.toHexString(address(token));
        return _payload(denom, Strings.toHexString(attacker), "cosmos1attacker", amount);
    }

    function _payload(
        string memory denom,
        string memory sender,
        string memory receiver,
        uint256 amount
    )
        internal
        pure
        returns (IICS26RouterMsgs.Payload memory)
    {
        return IICS26RouterMsgs.Payload({
            sourcePort: ICS20Lib.DEFAULT_PORT_ID,
            destPort: ICS20Lib.DEFAULT_PORT_ID,
            version: ICS20Lib.ICS20_VERSION,
            encoding: ICS20Lib.ICS20_ENCODING,
            value: abi.encode(
                IICS20TransferMsgs.FungibleTokenPacketData({
                    denom: denom, sender: sender, receiver: receiver, amount: amount, memo: ""
                })
            )
        });
    }
}

/// @notice The rate limit bounds what an attacker who forges every packet and acknowledgement can take: at most the
/// limit within one block, and about twice the limit within any 24 hours (the full limit at once, then the limit
/// again as usage decays). Sends and settlements free nothing (#617 H-1, #613 12.2), and refunds are charged like
/// receives (#613 12.3).
abstract contract ICS20RateLimitInvariantBase is Test {
    string internal constant CLIENT = "client-under-test";
    string internal constant COUNTERPARTY = "counterparty-client";
    uint256 internal constant LIMIT = 1_000_000;

    ICS20Transfer internal _ics20Transfer;
    Escrow internal _escrow;
    IERC20 internal _token;
    RateLimitHandler internal _handler;
    address internal _ics26 = makeAddr("ics26Router");
    address internal _attacker = makeAddr("attacker");
    IntegrationEnv internal _env = new IntegrationEnv();

    /// @dev Whether the token under test is a voucher of a counterparty-native denom
    function _voucher() internal pure virtual returns (bool);

    function setUp() public {
        AccessManager accessManager = new AccessManager(address(this));
        ERC1967Proxy proxy = new ERC1967Proxy(
            address(new ICS20Transfer()),
            abi.encodeCall(
                ICS20Transfer.initialize,
                (_ics26, address(new Escrow()), address(new IBCERC20()), _env.permit2(), address(accessManager))
            )
        );
        _ics20Transfer = ICS20Transfer(address(proxy));
        _escrow = Escrow(_ics20Transfer.createEscrow(CLIENT));

        if (_voucher()) {
            // The voucher comes into existence with a first receive, before the limit applies
            _seedVoucher();
            _token = IERC20(
                _ics20Transfer.ibcERC20Contract(string.concat(ICS20Lib.DEFAULT_PORT_ID, "/", CLIENT, "/uatom"))
            );
        } else {
            TestERC20 native = new TestERC20();
            native.mint(address(_escrow), 1000 * LIMIT);
            _token = IERC20(address(native));
        }
        accessManager.grantRole(IBCRolesLib.RATE_LIMITER_ROLE, address(this), 0);
        _escrow.setRateLimit(address(_token), LIMIT);

        _handler = new RateLimitHandler(_ics20Transfer, _escrow, _ics26, _token, LIMIT, _attacker, _voucher());
        targetContract(address(_handler));
        bytes4[] memory selectors = new bytes4[](6);
        selectors[0] = RateLimitHandler.recv.selector;
        selectors[1] = RateLimitHandler.send.selector;
        selectors[2] = RateLimitHandler.ackSuccess.selector;
        selectors[3] = RateLimitHandler.ackError.selector;
        selectors[4] = RateLimitHandler.timeout.selector;
        selectors[5] = RateLimitHandler.warp.selector;
        targetSelector(FuzzSelector({ addr: address(_handler), selectors: selectors }));
    }

    function invariant_payoutsWithinOneBlockStayWithinTheLimit() public view {
        assertLe(_handler.payoutsSince(vm.getBlockTimestamp()), LIMIT);
    }

    function invariant_payoutsWithinAnyDayStayWithinTwiceTheLimit() public view {
        uint256 now_ = vm.getBlockTimestamp();
        assertLe(_handler.payoutsSince(now_ > 1 days ? now_ - 1 days : 0), 2 * LIMIT);
    }

    function invariant_tokensOnlyMoveBetweenEscrowAndAttacker() public view {
        if (_voucher()) {
            // Vouchers are minted to the escrow and paid out at once, and burned from it on send
            assertEq(_token.totalSupply(), _token.balanceOf(_attacker), "voucher supply mismatch");
            assertEq(_token.balanceOf(address(_escrow)), 0, "the escrow keeps no vouchers");
        } else {
            assertEq(
                _token.balanceOf(address(_escrow)) + _token.balanceOf(_attacker), 1000 * LIMIT, "native tokens leaked"
            );
        }
    }

    function _seedVoucher() private {
        IIBCAppCallbacks.OnRecvPacketCallback memory seed = IIBCAppCallbacks.OnRecvPacketCallback({
            sourceClient: COUNTERPARTY,
            destinationClient: CLIENT,
            sequence: 0,
            payload: IICS26RouterMsgs.Payload({
                sourcePort: ICS20Lib.DEFAULT_PORT_ID,
                destPort: ICS20Lib.DEFAULT_PORT_ID,
                version: ICS20Lib.ICS20_VERSION,
                encoding: ICS20Lib.ICS20_ENCODING,
                value: abi.encode(
                    IICS20TransferMsgs.FungibleTokenPacketData({
                        denom: "uatom",
                        sender: "cosmos1seed",
                        receiver: Strings.toHexString(_attacker),
                        amount: 1,
                        memo: ""
                    })
                )
            }),
            relayer: address(this)
        });
        vm.prank(_ics26);
        _ics20Transfer.onRecvPacket(seed);
    }
}

/// @notice The invariants for a token native to this chain, paid out of escrow
/// forge-config: default.invariant.runs = 256
/// forge-config: default.invariant.depth = 500
/// forge-config: default.invariant.fail-on-revert = true
contract ICS20RateLimitNativeInvariantTest is ICS20RateLimitInvariantBase {
    function _voucher() internal pure override returns (bool) {
        return false;
    }
}

/// @notice The invariants for a voucher of a counterparty-native denom, minted on receive and on refund
/// forge-config: default.invariant.runs = 256
/// forge-config: default.invariant.depth = 500
/// forge-config: default.invariant.fail-on-revert = true
contract ICS20RateLimitVoucherInvariantTest is ICS20RateLimitInvariantBase {
    function _voucher() internal pure override returns (bool) {
        return true;
    }
}
