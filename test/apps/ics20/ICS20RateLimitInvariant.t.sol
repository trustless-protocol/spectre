// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

// solhint-disable custom-errors,max-line-length,max-states-count,ordering,immutable-vars-naming

import { IERC20 } from "@openzeppelin-contracts/token/ERC20/IERC20.sol";

import { ICS20Transfer } from "contracts/apps/ics20/ICS20Transfer.sol";
import { Escrow } from "contracts/apps/ics20/Escrow.sol";
import { TestERC20 } from "test/mocks/TestERC20.sol";
import { IBCRolesLib } from "contracts/shared/access/IBCRolesLib.sol";
import { ICS20InvariantHandler, ICS20InvariantSetup } from "test/apps/ics20/ICS20InvariantBase.sol";

/// @notice Plays an attacker who can forge any packet and acknowledgement (a broken light client) against one
/// escrow's token: receives, sends, success and error acknowledgements, timeouts, the passing of time and the rate
/// limiter retuning the limit, in any order. It records every payout the escrow makes, and checks that the rate limit
/// refuses only what it must.
contract RateLimitHandler is ICS20InvariantHandler {
    /// @notice An outgoing packet that is not settled yet
    /// @param sequence The packet sequence
    /// @param amount The amount it carries
    struct Pending {
        uint64 sequence;
        uint256 amount;
    }

    address public immutable attacker;

    Pending[] internal _pending;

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
        address attacker_,
        bool voucher_
    )
        ICS20InvariantHandler(ics20_, escrow_, ics26_, token_, voucher_)
    {
        attacker = attacker_;
    }

    /// @notice A forged receive of `amount` to the attacker
    function recv(uint256 amount) external {
        amount = bound(amount, 1, 2 * baseLimit);
        uint256 usage = _ESCROW.getDailyUsage(address(token));

        vm.prank(_ICS26);
        (bool ok, bytes memory returnData) = address(_ICS20)
            .call(
                abi.encodeCall(
                    ICS20Transfer.onRecvPacket, (_recvMsg(_nextRecvSequence++, "cosmos1forger", attacker, amount))
                )
            );
        if (_checkPayout(ok, returnData, usage, amount)) {
            receivesPaid += amount;
        } else {
            receivesRefused++;
        }
    }

    /// @notice The attacker sends up to twice the base limit of what it holds back to the counterparty
    function send(uint256 amount) external {
        uint256 balance = token.balanceOf(attacker);
        if (balance == 0) {
            return;
        }
        amount = bound(amount, 1, balance < 2 * baseLimit ? balance : 2 * baseLimit);
        (bool sent, uint64 sequence) = _send(attacker, amount);
        if (sent) {
            _pending.push(Pending({ sequence: sequence, amount: amount }));
        }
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
        _ICS20.onAcknowledgementPacket(_ackMsg(packet.sequence, attacker, packet.amount, true));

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

    function _refund(uint256 index, bool viaTimeout) internal {
        if (_pending.length == 0) {
            return;
        }
        index %= _pending.length;
        Pending memory packet = _pending[index];
        uint256 usage = _ESCROW.getDailyUsage(address(token));

        bytes memory callData = viaTimeout
            ? abi.encodeCall(ICS20Transfer.onTimeoutPacket, (_timeoutMsg(packet.sequence, attacker, packet.amount)))
            : abi.encodeCall(
                ICS20Transfer.onAcknowledgementPacket, (_ackMsg(packet.sequence, attacker, packet.amount, false))
            );
        vm.prank(_ICS26);
        (bool ok, bytes memory returnData) = address(_ICS20).call(callData);
        if (_checkPayout(ok, returnData, usage, packet.amount)) {
            _remove(index);
            refundsPaid += packet.amount;
        } else {
            // The packet stays pending, to be retried
            refundsRefused++;
        }
    }

    /// @notice The limit stays enabled here: a disabled limit bounds nothing, so the window invariants could not check
    /// any window it was in force in. The solvency suite covers a disabled limit.
    function _disablesLimit(uint256) internal pure override returns (bool) {
        return false;
    }

    function _remove(uint256 index) internal {
        _pending[index] = _pending[_pending.length - 1];
        _pending.pop();
    }
}

/// @notice The rate limit bounds what an attacker who forges every packet and acknowledgement can take, while the rate
/// limiter retunes it: at most the highest limit in force within one block, and twice that within any 24 hours (the
/// full limit at once, then the limit again as usage decays). Sends and settlements free nothing (#617 H-1, #613 12.2),
/// refunds are charged like receives (#613 12.3a), and a new limit leaves the usage already counted as it is. The rate
/// limiter never disables the limit here, so both window invariants are checked after every call.
abstract contract ICS20RateLimitInvariantBase is ICS20InvariantSetup {
    uint256 internal constant LIMIT = 1_000_000;

    IERC20 internal _token;
    RateLimitHandler internal _handler;
    address internal _attacker = makeAddr("attacker");

    /// @dev Whether the token under test is a voucher of a counterparty-native denom
    function _voucher() internal pure virtual returns (bool);

    function setUp() public {
        _deployTransfer();

        if (_voucher()) {
            // The voucher comes into existence with a first receive, before the limit applies
            _token = _seedVoucher(_attacker);
        } else {
            TestERC20 native = new TestERC20();
            native.mint(address(_escrow), 1000 * LIMIT);
            _token = IERC20(address(native));
        }
        _accessManager.grantRole(IBCRolesLib.RATE_LIMITER_ROLE, address(this), 0);
        _escrow.setRateLimit(address(_token), LIMIT);

        _handler = new RateLimitHandler(_ics20Transfer, _escrow, _ics26, _token, _attacker, _voucher());
        _accessManager.grantRole(IBCRolesLib.RATE_LIMITER_ROLE, address(_handler), 0);
        targetContract(address(_handler));
        bytes4[] memory selectors = new bytes4[](7);
        selectors[0] = RateLimitHandler.recv.selector;
        selectors[1] = RateLimitHandler.send.selector;
        selectors[2] = RateLimitHandler.ackSuccess.selector;
        selectors[3] = RateLimitHandler.ackError.selector;
        selectors[4] = RateLimitHandler.timeout.selector;
        selectors[5] = ICS20InvariantHandler.warp.selector;
        selectors[6] = ICS20InvariantHandler.setRateLimit.selector;
        targetSelector(FuzzSelector({ addr: address(_handler), selectors: selectors }));
    }

    function invariant_payoutsWithinOneBlockStayWithinTheLimit() public view {
        uint256 now_ = vm.getBlockTimestamp();
        (uint256 highest, bool disabled) = _handler.limitsSince(now_);
        assertFalse(disabled, "the limit is never disabled in this suite");
        assertLe(_handler.payoutsSince(now_), highest);
    }

    function invariant_payoutsWithinAnyDayStayWithinTwiceTheLimit() public view {
        uint256 now_ = vm.getBlockTimestamp();
        uint256 from = now_ > 1 days ? now_ - 1 days : 0;
        (uint256 highest, bool disabled) = _handler.limitsSince(from);
        assertFalse(disabled, "the limit is never disabled in this suite");
        assertLe(_handler.payoutsSince(from), 2 * highest);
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
