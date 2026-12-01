// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

// solhint-disable custom-errors,max-line-length,max-states-count,ordering,immutable-vars-naming

import { IERC20 } from "@openzeppelin-contracts/token/ERC20/IERC20.sol";

import { ICS20Transfer } from "contracts/apps/ics20/ICS20Transfer.sol";
import { Escrow } from "contracts/apps/ics20/Escrow.sol";
import { TestERC20 } from "test/mocks/TestERC20.sol";
import { IBCRolesLib } from "contracts/shared/access/IBCRolesLib.sol";
import { ICS20InvariantHandler, ICS20InvariantSetup } from "test/apps/ics20/ICS20InvariantBase.sol";

/// @notice Plays honest users and relayers on both sides of one client, for one token: users here send to the
/// counterparty, which delivers each packet or answers it with an error, or lets it time out; the counterparty sends to
/// users here; the rate limiter retunes the limit, and disables it one time in eight; time passes. A refund the rate
/// limit refuses stays owed and is retried; a receive it refuses is answered with an error acknowledgement, and the
/// counterparty refunds its sender. The counterparty's side is a ledger: for a token native here, the vouchers the
/// counterparty has minted; for a counterparty-native denom, what the counterparty holds in escrow.
contract EscrowSolvencyHandler is ICS20InvariantHandler {
    /// @notice How the counterparty answered a packet sent from here
    enum Answer {
        None,
        ErrorAck,
        Timeout
    }

    /// @notice A packet sent from here that is not settled yet
    /// @param sequence The packet sequence
    /// @param sender The user who sent it, and is refunded if it fails
    /// @param amount The amount it carries
    /// @param answer `None` until the counterparty answers it with an error or it times out: a refund is then owed
    struct Outbound {
        uint64 sequence;
        address sender;
        uint256 amount;
        Answer answer;
    }

    /// @notice A packet the counterparty sent that has not been received here yet
    /// @param sequence The packet sequence
    /// @param receiver The user it pays
    /// @param amount The amount it carries
    struct Inbound {
        uint64 sequence;
        address receiver;
        uint256 amount;
    }

    address[] internal _users;
    Outbound[] internal _outbound;
    Inbound[] internal _inbound;

    /// @notice The counterparty's side: the vouchers it has minted for a token native here, or what it holds in escrow
    /// for a counterparty-native denom
    uint256 public counterpartyLedger;

    constructor(
        ICS20Transfer ics20_,
        Escrow escrow_,
        address ics26_,
        IERC20 token_,
        bool voucher_,
        address[] memory users_,
        uint256 counterpartyLedger_
    )
        ICS20InvariantHandler(ics20_, escrow_, ics26_, token_, voucher_)
    {
        _users = users_;
        counterpartyLedger = counterpartyLedger_;
    }

    /// @notice A user sends up to twice the base limit of what it holds to the counterparty
    function send(uint256 userSeed, uint256 amount) external {
        address sender = _users[userSeed % _users.length];
        uint256 balance = token.balanceOf(sender);
        if (balance == 0) {
            return;
        }
        amount = bound(amount, 1, balance < 2 * baseLimit ? balance : 2 * baseLimit);
        (bool sent, uint64 sequence) = _send(sender, amount);
        if (sent) {
            _outbound.push(Outbound({ sequence: sequence, sender: sender, amount: amount, answer: Answer.None }));
        }
    }

    /// @notice The counterparty delivers a packet it has not answered yet, and its success acknowledgement settles it
    /// here: it mints vouchers for a token native here, or releases a counterparty-native denom from its escrow
    function deliver(uint256 seed) external {
        (bool found, uint256 index) = _findOutbound(seed, false);
        if (!found) {
            return;
        }
        Outbound memory packet = _outbound[index];
        counterpartyLedger = _VOUCHER ? counterpartyLedger - packet.amount : counterpartyLedger + packet.amount;
        uint256 usage = _ESCROW.getDailyUsage(address(token));
        uint256 senderBalance = token.balanceOf(packet.sender);

        vm.prank(_ICS26);
        _ICS20.onAcknowledgementPacket(_ackMsg(packet.sequence, packet.sender, packet.amount, true));

        assertEq(_ESCROW.getDailyUsage(address(token)), usage, "a success ack must not change usage");
        assertEq(token.balanceOf(packet.sender), senderBalance, "a success ack must pay nothing");
        _removeOutbound(index);
    }

    /// @notice The counterparty answers a pending packet with an error acknowledgement, and the sender is refunded. A
    /// packet it already answered is retried with that answer.
    function errorAck(uint256 seed) external {
        _answer(seed, Answer.ErrorAck);
    }

    /// @notice A pending packet times out, and the sender is refunded. A packet the counterparty already answered is
    /// retried with that answer.
    function timeout(uint256 seed) external {
        _answer(seed, Answer.Timeout);
    }

    /// @notice A counterparty user sends a user here an amount of the token: vouchers of a token native here return,
    /// burned on the counterparty; a counterparty-native denom is locked in its escrow
    function counterpartySend(uint256 userSeed, uint256 amount) external {
        address receiver = _users[userSeed % _users.length];
        if (_VOUCHER) {
            amount = bound(amount, 1, 2 * baseLimit);
            counterpartyLedger += amount;
        } else {
            if (counterpartyLedger == 0) {
                return;
            }
            amount = bound(amount, 1, counterpartyLedger < 2 * baseLimit ? counterpartyLedger : 2 * baseLimit);
            counterpartyLedger -= amount;
        }
        _inbound.push(Inbound({ sequence: _nextRecvSequence++, receiver: receiver, amount: amount }));
    }

    /// @notice A packet the counterparty sent is received here. When the rate limit refuses it, the router answers
    /// with an error acknowledgement, and the counterparty refunds its sender: it mints the burned vouchers again, or
    /// releases the denom from its escrow.
    function recv(uint256 seed) external {
        if (_inbound.length == 0) {
            return;
        }
        uint256 index = seed % _inbound.length;
        Inbound memory packet = _inbound[index];
        uint256 usage = _ESCROW.getDailyUsage(address(token));
        uint256 receiverBalance = token.balanceOf(packet.receiver);

        vm.prank(_ICS26);
        (bool ok, bytes memory returnData) = address(_ICS20)
            .call(
                abi.encodeCall(
                    ICS20Transfer.onRecvPacket,
                    (_recvMsg(packet.sequence, "cosmos1sender", packet.receiver, packet.amount))
                )
            );
        if (_checkPayout(ok, returnData, usage, packet.amount)) {
            assertEq(token.balanceOf(packet.receiver), receiverBalance + packet.amount, "the receiver must be paid");
        } else {
            counterpartyLedger = _VOUCHER ? counterpartyLedger - packet.amount : counterpartyLedger + packet.amount;
        }
        _inbound[index] = _inbound[_inbound.length - 1];
        _inbound.pop();
    }

    /// @notice The sum of the amounts of the packets sent from here that are not settled
    function outboundTotal() external view returns (uint256 sum) {
        for (uint256 i = 0; i < _outbound.length; ++i) {
            sum += _outbound[i].amount;
        }
    }

    /// @notice The sum of the amounts of the packets the counterparty sent that have not been received here
    function inboundTotal() external view returns (uint256 sum) {
        for (uint256 i = 0; i < _inbound.length; ++i) {
            sum += _inbound[i].amount;
        }
    }

    /// @notice The users' balances, summed
    function usersTotal() external view returns (uint256 sum) {
        for (uint256 i = 0; i < _users.length; ++i) {
            sum += token.balanceOf(_users[i]);
        }
    }

    /// @notice Answers a pending packet, unless the counterparty already did, and pays the refund it owes. A refund the
    /// rate limit refuses leaves the packet pending, answered, to be retried.
    function _answer(uint256 seed, Answer answer) internal {
        if (_outbound.length == 0) {
            return;
        }
        uint256 index = seed % _outbound.length;
        if (_outbound[index].answer == Answer.None) {
            _outbound[index].answer = answer;
        }
        Outbound memory packet = _outbound[index];
        uint256 usage = _ESCROW.getDailyUsage(address(token));
        uint256 senderBalance = token.balanceOf(packet.sender);

        bytes memory callData = packet.answer == Answer.Timeout
            ? abi.encodeCall(
                ICS20Transfer.onTimeoutPacket, (_timeoutMsg(packet.sequence, packet.sender, packet.amount))
            )
            : abi.encodeCall(
                    ICS20Transfer.onAcknowledgementPacket,
                    (_ackMsg(packet.sequence, packet.sender, packet.amount, false))
                );
        vm.prank(_ICS26);
        (bool ok, bytes memory returnData) = address(_ICS20).call(callData);
        if (_checkPayout(ok, returnData, usage, packet.amount)) {
            assertEq(token.balanceOf(packet.sender), senderBalance + packet.amount, "the sender must be refunded");
            _removeOutbound(index);
        }
    }

    /// @notice The first packet sent from here, from `seed` on, that the counterparty has answered (or not)
    function _findOutbound(uint256 seed, bool answered) internal view returns (bool found, uint256 index) {
        uint256 count = _outbound.length;
        if (count == 0) {
            return (false, 0);
        }
        uint256 start = seed % count;
        for (uint256 i = 0; i < count; ++i) {
            index = (start + i) % count;
            if ((_outbound[index].answer != Answer.None) == answered) {
                return (true, index);
            }
        }
        return (false, 0);
    }

    /// @notice One retune in eight disables the limit. The seed is hashed first: forge's dictionary favours multiples
    /// of eight, and `seed % 8 == 0` alone disabled about 28% of retunes.
    function _disablesLimit(uint256 seed) internal pure override returns (bool) {
        return uint256(keccak256(abi.encode(seed))) % 8 == 0;
    }

    function _removeOutbound(uint256 index) internal {
        _outbound[index] = _outbound[_outbound.length - 1];
        _outbound.pop();
    }
}

/// @notice The escrow stays solvent under honest traffic, with the rate limit refusing and the rate limiter retuning
/// it: every token that a pending packet or the counterparty's side claims is backed, exactly. For a token native
/// here, the escrow holds the vouchers the counterparty has minted plus every pending packet. For a
/// counterparty-native denom, the counterparty's escrow holds the vouchers here plus every pending packet.
abstract contract ICS20EscrowSolvencyInvariantBase is ICS20InvariantSetup {
    uint256 internal constant LIMIT = 1_000_000;
    uint256 internal constant USERS = 3;
    uint256 internal constant NATIVE_PER_USER = 10 * LIMIT;

    IERC20 internal _token;
    EscrowSolvencyHandler internal _handler;
    /// @dev The token's total supply at the start: native tokens are neither minted nor burned afterwards
    uint256 internal _nativeSupply;

    /// @dev Whether the token under test is a voucher of a counterparty-native denom
    function _voucher() internal pure virtual returns (bool);

    function setUp() public {
        _deployTransfer();

        address[] memory users = new address[](USERS);
        for (uint256 i = 0; i < USERS; ++i) {
            users[i] = makeAddr(string.concat("user", vm.toString(i)));
        }
        uint256 counterpartyLedger;
        if (_voucher()) {
            // The voucher comes into existence with a first receive, before the limit applies; the counterparty holds
            // that unit in its escrow
            _token = _seedVoucher(users[0]);
            counterpartyLedger = 1;
        } else {
            TestERC20 native = new TestERC20();
            for (uint256 i = 0; i < USERS; ++i) {
                native.mint(users[i], NATIVE_PER_USER);
            }
            _token = IERC20(address(native));
            _nativeSupply = _token.totalSupply();
        }
        _accessManager.grantRole(IBCRolesLib.RATE_LIMITER_ROLE, address(this), 0);
        _escrow.setRateLimit(address(_token), LIMIT);

        _handler =
            new EscrowSolvencyHandler(_ics20Transfer, _escrow, _ics26, _token, _voucher(), users, counterpartyLedger);
        _accessManager.grantRole(IBCRolesLib.RATE_LIMITER_ROLE, address(_handler), 0);
        targetContract(address(_handler));
        bytes4[] memory selectors = new bytes4[](8);
        selectors[0] = EscrowSolvencyHandler.send.selector;
        selectors[1] = EscrowSolvencyHandler.deliver.selector;
        selectors[2] = EscrowSolvencyHandler.errorAck.selector;
        selectors[3] = EscrowSolvencyHandler.timeout.selector;
        selectors[4] = EscrowSolvencyHandler.counterpartySend.selector;
        selectors[5] = EscrowSolvencyHandler.recv.selector;
        selectors[6] = ICS20InvariantHandler.setRateLimit.selector;
        selectors[7] = ICS20InvariantHandler.warp.selector;
        targetSelector(FuzzSelector({ addr: address(_handler), selectors: selectors }));
    }

    function invariant_everyClaimIsBacked() public view {
        uint256 pending = _handler.outboundTotal() + _handler.inboundTotal();
        if (_voucher()) {
            assertEq(
                _handler.counterpartyLedger(),
                _token.totalSupply() + pending,
                "the counterparty's escrow must back the vouchers here and every pending packet"
            );
        } else {
            assertEq(
                _token.balanceOf(address(_escrow)),
                _handler.counterpartyLedger() + pending,
                "the escrow must back the counterparty's vouchers and every pending packet"
            );
        }
    }

    function invariant_tokensStayWithUsersOrInEscrow() public view {
        assertEq(_token.balanceOf(address(_ics20Transfer)), 0, "ICS20Transfer keeps no tokens");
        if (_voucher()) {
            // Vouchers are minted to the escrow and paid out at once, and burned from it on send
            assertEq(_token.balanceOf(address(_escrow)), 0, "the escrow keeps no vouchers");
            assertEq(_token.totalSupply(), _handler.usersTotal(), "every voucher belongs to a user");
        } else {
            assertEq(_token.totalSupply(), _nativeSupply, "the native supply must not change");
            assertEq(
                _handler.usersTotal() + _token.balanceOf(address(_escrow)),
                _nativeSupply,
                "every native token is with a user or in the escrow"
            );
        }
    }
}

/// @notice The invariants for a token native to this chain, held in escrow while the counterparty's vouchers exist
/// forge-config: default.invariant.runs = 256
/// forge-config: default.invariant.depth = 500
/// forge-config: default.invariant.fail-on-revert = true
contract ICS20EscrowSolvencyNativeInvariantTest is ICS20EscrowSolvencyInvariantBase {
    function _voucher() internal pure override returns (bool) {
        return false;
    }
}

/// @notice The invariants for a voucher of a counterparty-native denom, backed by the counterparty's escrow
/// forge-config: default.invariant.runs = 256
/// forge-config: default.invariant.depth = 500
/// forge-config: default.invariant.fail-on-revert = true
contract ICS20EscrowSolvencyVoucherInvariantTest is ICS20EscrowSolvencyInvariantBase {
    function _voucher() internal pure override returns (bool) {
        return true;
    }
}
