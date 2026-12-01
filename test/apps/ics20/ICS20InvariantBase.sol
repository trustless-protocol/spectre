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
import { IICS20Errors } from "contracts/apps/ics20/errors/IICS20Errors.sol";

import { ICS20Transfer } from "contracts/apps/ics20/ICS20Transfer.sol";
import { Escrow } from "contracts/apps/ics20/Escrow.sol";
import { IBCERC20 } from "contracts/apps/ics20/IBCERC20.sol";
import { ICS20Lib } from "contracts/apps/ics20/libraries/ICS20Lib.sol";
import { ICS24Host } from "contracts/core/libraries/ICS24Host.sol";
import { Strings } from "@openzeppelin-contracts/utils/Strings.sol";
import { ERC1967Proxy } from "@openzeppelin-contracts/proxy/ERC1967/ERC1967Proxy.sol";
import { AccessManager } from "@openzeppelin-contracts/access/manager/AccessManager.sol";
import { IntegrationEnv } from "test/utils/IntegrationEnv.sol";

/// @notice What the ICS20 invariant handlers share. Each one drives ICS20Transfer as the router would, for one client
/// and one token: it sends, receives and settles packets, retunes the escrow's rate limit as the rate limiter, and lets
/// time pass. Every payout (a receive or a refund) is checked against the limit in force and recorded.
abstract contract ICS20InvariantHandler is Test {
    string internal constant CLIENT = "client-under-test";
    string internal constant COUNTERPARTY = "counterparty-client";

    ICS20Transfer internal immutable _ICS20;
    Escrow internal immutable _ESCROW;
    address internal immutable _ICS26;
    IERC20 public immutable token;
    /// @notice The limit set when the handler was deployed: amounts and new limits are drawn on its scale
    uint256 public immutable baseLimit;
    /// @dev Whether `token` is a voucher of a counterparty-native denom, rather than a token native here
    bool internal immutable _VOUCHER;

    /// @notice The rate limit in force, 0 when it is disabled
    uint256 public limit;
    /// @dev When the escrow last wrote the usage: a payout charged it, or a new limit settled it after one did. The
    /// escrow reads zero usage once a full day has passed since then. 0 until the first charged payout.
    uint256 internal _lastUsageUpdate;
    /// @dev Every limit set, with the time it was set, in order: the history `limitsSince` reads
    uint256[] internal _limitTimes;
    uint256[] internal _limitValues;

    uint256[] internal _payoutTimes;
    uint256[] internal _payoutAmounts;

    uint64 internal _nextSendSequence = 1;
    uint64 internal _nextRecvSequence = 1;

    constructor(ICS20Transfer ics20_, Escrow escrow_, address ics26_, IERC20 token_, bool voucher_) {
        _ICS20 = ics20_;
        _ESCROW = escrow_;
        _ICS26 = ics26_;
        token = token_;
        _VOUCHER = voucher_;
        baseLimit = escrow_.getRateLimit(address(token_));
        require(baseLimit != 0, "set the rate limit before deploying the handler");
        limit = baseLimit;
        _limitTimes.push(vm.getBlockTimestamp());
        _limitValues.push(baseLimit);
    }

    /// @notice The rate limiter sets a new limit, anything from 1 to twice the base limit, or disables it when
    /// `_disablesLimit` says so. Usage already counted must not change: a new limit applies from now on.
    function setRateLimit(uint256 seed) external {
        uint256 newLimit = _disablesLimit(seed) ? 0 : bound(seed, 1, 2 * baseLimit);
        uint256 usage = _ESCROW.getDailyUsage(address(token));

        _ESCROW.setRateLimit(address(token), newLimit);

        assertEq(_ESCROW.getRateLimit(address(token)), newLimit, "the new limit was not set");
        assertEq(_ESCROW.getDailyUsage(address(token)), usage, "a new limit must not change the usage already counted");
        limit = newLimit;
        _limitTimes.push(vm.getBlockTimestamp());
        _limitValues.push(newLimit);
        // The escrow settles the usage at the old limit once a payout has been charged
        if (_lastUsageUpdate != 0) {
            _lastUsageUpdate = vm.getBlockTimestamp();
        }
    }

    /// @notice Lets up to eight hours pass. Usage decays by the limit in force per day, never slower and never faster
    /// by more than the one unit rounding allows, and it is zero once a full day has passed since its last update.
    function warp(uint256 secs) external {
        secs = bound(secs, 0, 8 hours);
        uint256 usage = _ESCROW.getDailyUsage(address(token));

        vm.warp(vm.getBlockTimestamp() + secs);

        uint256 decay = secs * limit / 1 days;
        uint256 expected = usage > decay ? usage - decay : 0;
        uint256 actual = _ESCROW.getDailyUsage(address(token));
        if (_lastUsageUpdate != 0 && vm.getBlockTimestamp() - _lastUsageUpdate >= 1 days) {
            assertEq(actual, 0, "usage must be zero a full day after its last update");
        } else {
            assertLe(actual, expected, "usage must decay by at least the limit per day");
            assertGe(actual + 1, expected, "usage must not decay faster than the limit per day");
        }
    }

    /// @notice The sum of the payouts made at or after `from`
    function payoutsSince(uint256 from) external view returns (uint256 sum) {
        for (uint256 i = 0; i < _payoutTimes.length; ++i) {
            if (_payoutTimes[i] >= from) {
                sum += _payoutAmounts[i];
            }
        }
    }

    /// @notice The highest limit in force at any time from `from` on, and whether the limit was disabled at any such
    /// time. A limit counts until the time the next one is set, inclusive: a payout in that block may precede the
    /// change.
    function limitsSince(uint256 from) external view returns (uint256 highest, bool disabled) {
        for (uint256 i = 0; i < _limitTimes.length; ++i) {
            if (i + 1 < _limitTimes.length && _limitTimes[i + 1] < from) {
                continue;
            }
            if (_limitValues[i] == 0) {
                disabled = true;
            } else if (_limitValues[i] > highest) {
                highest = _limitValues[i];
            }
        }
    }

    /// @notice Whether the retune drawn from `seed` disables the limit
    function _disablesLimit(uint256 seed) internal pure virtual returns (bool);

    /// @notice `sender` sends `amount` of the token to the counterparty. A send above the limit in force must be
    /// refused, since its refund could never be paid; a send must not change the usage.
    /// @return sent Whether the send went through
    /// @return sequence The sequence of the packet it sent
    function _send(address sender, uint256 amount) internal returns (bool sent, uint64 sequence) {
        sequence = _nextSendSequence;
        uint256 usage = _ESCROW.getDailyUsage(address(token));
        IICS20TransferMsgs.SendTransferMsg memory sendMsg = IICS20TransferMsgs.SendTransferMsg({
            denom: address(token),
            amount: amount,
            receiver: "cosmos1receiver",
            sourceClient: CLIENT,
            destPort: ICS20Lib.DEFAULT_PORT_ID,
            timeoutTimestamp: uint64(vm.getBlockTimestamp() + 1 days),
            memo: ""
        });

        vm.mockCall(_ICS26, IICS26Router.sendPacket.selector, abi.encode(sequence));
        vm.prank(sender);
        token.approve(address(_ICS20), amount);
        vm.prank(sender);
        (bool ok, bytes memory returnData) = address(_ICS20).call(abi.encodeCall(ICS20Transfer.sendTransfer, (sendMsg)));

        if (limit != 0 && amount > limit) {
            assertFalse(ok, "a send above the limit must be refused");
            assertEq(
                returnData,
                abi.encodeWithSelector(IICS20Errors.ICS20AmountAboveRateLimit.selector, amount, limit),
                "send refusal mismatch"
            );
            vm.prank(sender);
            token.approve(address(_ICS20), 0);
            return (false, 0);
        }
        assertTrue(ok, "a send within the limit must go through");
        assertEq(abi.decode(returnData, (uint64)), sequence, "sequence mismatch");
        assertEq(_ESCROW.getDailyUsage(address(token)), usage, "a send must not change usage");
        _nextSendSequence++;
        return (true, sequence);
    }

    /// @notice Checks a payout (a receive or a refund). It must go through exactly when the limit allows it, and then
    /// be charged in full; a refusal must be the limit's own error. With the limit disabled, every payout goes through
    /// and nothing is charged.
    /// @return paid Whether the payout went through
    function _checkPayout(bool ok, bytes memory returnData, uint256 usage, uint256 amount)
        internal
        returns (bool paid)
    {
        if (limit == 0) {
            assertTrue(ok, "a payout with the limit disabled must go through");
        } else if (usage + amount <= limit) {
            assertTrue(ok, "a payout within the limit must go through");
        } else {
            assertFalse(ok, "a payout above the limit must be refused");
            assertEq(
                returnData,
                abi.encodeWithSelector(IRateLimitErrors.RateLimitExceeded.selector, limit, usage + amount),
                "refusal mismatch"
            );
            return false;
        }
        _payoutTimes.push(vm.getBlockTimestamp());
        _payoutAmounts.push(amount);
        assertEq(
            _ESCROW.getDailyUsage(address(token)),
            limit == 0 ? usage : usage + amount,
            "a payout must be charged in full, and not at all with the limit disabled"
        );
        if (limit != 0) {
            _lastUsageUpdate = vm.getBlockTimestamp();
        }
        return true;
    }

    /// @notice A packet from the counterparty carrying `amount` to `receiver`: a voucher of the counterparty-native
    /// denom, or the token native here returning with its trace
    function _recvMsg(
        uint64 sequence,
        string memory sender,
        address receiver,
        uint256 amount
    )
        internal
        view
        returns (IIBCAppCallbacks.OnRecvPacketCallback memory)
    {
        string memory denom = _VOUCHER
            ? "uatom"
            : string.concat(ICS20Lib.DEFAULT_PORT_ID, "/", COUNTERPARTY, "/", Strings.toHexString(address(token)));
        return IIBCAppCallbacks.OnRecvPacketCallback({
            sourceClient: COUNTERPARTY,
            destinationClient: CLIENT,
            sequence: sequence,
            payload: _payload(denom, sender, Strings.toHexString(receiver), amount),
            relayer: address(this)
        });
    }

    /// @notice The acknowledgement of a packet `sender` sent
    function _ackMsg(
        uint64 sequence,
        address sender,
        uint256 amount,
        bool success
    )
        internal
        view
        returns (IIBCAppCallbacks.OnAcknowledgementPacketCallback memory)
    {
        return IIBCAppCallbacks.OnAcknowledgementPacketCallback({
            sourceClient: CLIENT,
            destinationClient: COUNTERPARTY,
            sequence: sequence,
            payload: _sentPayload(sender, amount),
            acknowledgement: success ? ICS20Lib.SUCCESSFUL_ACKNOWLEDGEMENT_JSON : ICS24Host.UNIVERSAL_ERROR_ACK,
            relayer: address(this)
        });
    }

    /// @notice The timeout of a packet `sender` sent
    function _timeoutMsg(
        uint64 sequence,
        address sender,
        uint256 amount
    )
        internal
        view
        returns (IIBCAppCallbacks.OnTimeoutPacketCallback memory)
    {
        return IIBCAppCallbacks.OnTimeoutPacketCallback({
            sourceClient: CLIENT,
            destinationClient: COUNTERPARTY,
            sequence: sequence,
            payload: _sentPayload(sender, amount),
            relayer: address(this)
        });
    }

    /// @notice The payload ICS20Transfer commits for a send of `amount` by `sender`
    function _sentPayload(address sender, uint256 amount) internal view returns (IICS26RouterMsgs.Payload memory) {
        string memory denom = _VOUCHER
            ? string.concat(ICS20Lib.DEFAULT_PORT_ID, "/", CLIENT, "/uatom")
            : Strings.toHexString(address(token));
        return _payload(denom, Strings.toHexString(sender), "cosmos1receiver", amount);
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

/// @notice Deploys what the ICS20 invariant suites test: ICS20Transfer behind its proxy, with an AccessManager this
/// contract administers, and the escrow of the client under test
abstract contract ICS20InvariantSetup is Test {
    string internal constant CLIENT = "client-under-test";
    string internal constant COUNTERPARTY = "counterparty-client";

    AccessManager internal _accessManager;
    ICS20Transfer internal _ics20Transfer;
    Escrow internal _escrow;
    address internal _ics26 = makeAddr("ics26Router");
    IntegrationEnv internal _env = new IntegrationEnv();

    function _deployTransfer() internal {
        _accessManager = new AccessManager(address(this));
        ERC1967Proxy proxy = new ERC1967Proxy(
            address(new ICS20Transfer()),
            abi.encodeCall(
                ICS20Transfer.initialize,
                (_ics26, address(new Escrow()), address(new IBCERC20()), _env.permit2(), address(_accessManager))
            )
        );
        _ics20Transfer = ICS20Transfer(address(proxy));
        _escrow = Escrow(_ics20Transfer.createEscrow(CLIENT));
    }

    /// @notice Receives one unit of the counterparty-native denom "uatom" for `receiver`, so that its voucher exists
    /// @return The voucher
    function _seedVoucher(address receiver) internal returns (IERC20) {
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
                        receiver: Strings.toHexString(receiver),
                        amount: 1,
                        memo: ""
                    })
                )
            }),
            relayer: address(this)
        });
        vm.prank(_ics26);
        _ics20Transfer.onRecvPacket(seed);
        return IERC20(_ics20Transfer.ibcERC20Contract(string.concat(ICS20Lib.DEFAULT_PORT_ID, "/", CLIENT, "/uatom")));
    }
}
