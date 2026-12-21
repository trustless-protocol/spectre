package chain

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	contractICS20Transfer "relayer/bindings/ICS20Transfer"
	contractICS26Router "relayer/bindings/ICS26Router"
	spectreContract "relayer/bindings/SpectreClient"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"
)

// logWindow is the widest eth_getLogs range asked for at once; many providers
// refuse more than 10,000 blocks.
const logWindow = 10_000

// SafeHead is the newest ETH block the scans read up to.
func (e *Env) SafeHead(ctx context.Context) (uint64, error) {
	cctx, cancel := e.Ctx(ctx)
	defer cancel()
	head, err := e.ETH.BlockNumber(cctx)
	if err != nil {
		return 0, fmt.Errorf("eth head: %w", err)
	}
	if head < ethConfirmations {
		return 0, nil
	}
	return head - ethConfirmations, nil
}

// EthRange returns the blocks an event scan reads this round: from its cursor
// next up to the safe head, at most maxBlocks. A zero cursor (first run) reads
// nothing and starts at the safe head, so old events are not alerted. ok is
// false when there is nothing new. The caller stores newNext only after it has
// handled the range.
func (e *Env) EthRange(ctx context.Context, next, maxBlocks uint64) (from, to, newNext uint64, ok bool, err error) {
	head, err := e.SafeHead(ctx)
	if err != nil {
		return 0, 0, next, false, err
	}
	if next == 0 {
		return 0, 0, head + 1, false, nil
	}
	return clampRange(next, head, maxBlocks)
}

func clampRange(next, head, maxBlocks uint64) (from, to, newNext uint64, ok bool, err error) {
	if next > head {
		return 0, 0, next, false, nil
	}
	to = head
	if maxBlocks > 0 && to-next+1 > maxBlocks {
		to = next + maxBlocks - 1
	}
	return next, to, to + 1, true, nil
}

// FilterLogs reads the logs matching q in [from, to], in windows.
func (e *Env) FilterLogs(ctx context.Context, from, to uint64, q ethereum.FilterQuery) ([]types.Log, error) {
	var logs []types.Log
	for start := from; start <= to; {
		end := start + logWindow - 1
		if end > to {
			end = to
		}
		q.FromBlock = new(big.Int).SetUint64(start)
		q.ToBlock = new(big.Int).SetUint64(end)
		cctx, cancel := e.Ctx(ctx)
		got, err := e.ETH.FilterLogs(cctx, q)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("eth_getLogs %d-%d: %w", start, end, err)
		}
		logs = append(logs, got...)
		start = end + 1
	}
	return logs, nil
}

// ScanLogs is EthRange + FilterLogs for one query.
func (e *Env) ScanLogs(ctx context.Context, next uint64, q ethereum.FilterQuery, maxBlocks uint64) ([]types.Log, uint64, error) {
	from, to, newNext, ok, err := e.EthRange(ctx, next, maxBlocks)
	if err != nil || !ok {
		return nil, newNext, err
	}
	logs, err := e.FilterLogs(ctx, from, to, q)
	if err != nil {
		return nil, next, err
	}
	return logs, newNext, nil
}

// ScanLogsFrom is ScanLogs for a scan that must read history: a zero cursor
// starts at block start instead of the head.
func (e *Env) ScanLogsFrom(ctx context.Context, next, start uint64, q ethereum.FilterQuery, maxBlocks uint64) ([]types.Log, uint64, error) {
	head, err := e.SafeHead(ctx)
	if err != nil {
		return nil, next, err
	}
	if next == 0 {
		next = start
	}
	from, to, newNext, ok, _ := clampRange(next, head, maxBlocks)
	if !ok {
		return nil, newNext, nil
	}
	logs, err := e.FilterLogs(ctx, from, to, q)
	if err != nil {
		return nil, next, err
	}
	return logs, newNext, nil
}

// BlockTime is an ETH block's timestamp.
func (e *Env) BlockTime(ctx context.Context, n uint64) (time.Time, error) {
	if t, ok := e.blockTimes.get(n); ok {
		return t, nil
	}
	cctx, cancel := e.Ctx(ctx)
	defer cancel()
	h, err := e.ETH.HeaderByNumber(cctx, new(big.Int).SetUint64(n))
	if err != nil {
		return time.Time{}, fmt.Errorf("eth header %d: %w", n, err)
	}
	t := time.Unix(int64(h.Time), 0).UTC()
	e.blockTimes.put(n, t)
	return t, nil
}

// Commitment kinds of an IBC v2 path (contracts/core/libraries/ICS24Host.sol).
const (
	PacketCommitment byte = 1
	PacketReceipt    byte = 2
	PacketAck        byte = 3
)

// CommitmentKey is the router's storage key for a packet path:
// keccak256(clientId || kind || bigEndian(sequence)).
func CommitmentKey(clientID string, kind byte, sequence uint64) [32]byte {
	path := make([]byte, 0, len(clientID)+9)
	path = append(path, clientID...)
	path = append(path, kind)
	path = binary.BigEndian.AppendUint64(path, sequence)
	return crypto.Keccak256Hash(path)
}

// RouterCommitment reads one commitment from the router; zero means absent.
func (e *Env) RouterCommitment(ctx context.Context, key [32]byte) ([32]byte, error) {
	router, err := contractICS26Router.NewContractICS26RouterCaller(e.Cfg.ICS26Address, e.ETH)
	if err != nil {
		return [32]byte{}, fmt.Errorf("bind router: %w", err)
	}
	cctx, cancel := e.Ctx(ctx)
	defer cancel()
	v, err := router.GetCommitment(&bind.CallOpts{Context: cctx}, key)
	if err != nil {
		return [32]byte{}, fmt.Errorf("router getCommitment: %w", err)
	}
	return v, nil
}

// TopicString is the topic of an indexed string event argument.
func TopicString(s string) common.Hash {
	return crypto.Keccak256Hash([]byte(s))
}

// call runs a view call against a minimal ABI and unpacks into out.
func (e *Env) call(ctx context.Context, parsed abi.ABI, to common.Address, method string, args ...any) ([]any, error) {
	data, err := parsed.Pack(method, args...)
	if err != nil {
		return nil, fmt.Errorf("pack %s: %w", method, err)
	}
	cctx, cancel := e.Ctx(ctx)
	defer cancel()
	raw, err := e.ETH.CallContract(cctx, ethereum.CallMsg{To: &to, Data: data}, nil)
	if err != nil {
		return nil, fmt.Errorf("%s on %s: %w", method, to.Hex(), err)
	}
	out, err := parsed.Unpack(method, raw)
	if err != nil {
		return nil, fmt.Errorf("unpack %s from %s: %w", method, to.Hex(), err)
	}
	return out, nil
}

// ERC20BalanceOf is token.balanceOf(owner).
func (e *Env) ERC20BalanceOf(ctx context.Context, token, owner common.Address) (*big.Int, error) {
	out, err := e.call(ctx, erc20ABI, token, "balanceOf", owner)
	if err != nil {
		return nil, err
	}
	return out[0].(*big.Int), nil
}

// ERC20TotalSupply is token.totalSupply().
func (e *Env) ERC20TotalSupply(ctx context.Context, token common.Address) (*big.Int, error) {
	out, err := e.call(ctx, erc20ABI, token, "totalSupply")
	if err != nil {
		return nil, err
	}
	return out[0].(*big.Int), nil
}

// RateLimit returns escrow.getRateLimit(token) and escrow.getDailyUsage(token).
func (e *Env) RateLimit(ctx context.Context, escrow, token common.Address) (limit, usage *big.Int, err error) {
	out, err := e.call(ctx, rateLimitABI, escrow, "getRateLimit", token)
	if err != nil {
		return nil, nil, err
	}
	limit = out[0].(*big.Int)
	out, err = e.call(ctx, rateLimitABI, escrow, "getDailyUsage", token)
	if err != nil {
		return nil, nil, err
	}
	return limit, out[0].(*big.Int), nil
}

// CanCall is AccessManager.canCall(caller, target, selector).
func (e *Env) CanCall(ctx context.Context, manager, caller, target common.Address, selector [4]byte) (immediate bool, delay uint32, err error) {
	out, err := e.call(ctx, accessManagerABI, manager, "canCall", caller, target, selector)
	if err != nil {
		return false, 0, err
	}
	return out[0].(bool), out[1].(uint32), nil
}

// revertErrors indexes the custom errors of the contracts the relayer calls,
// so a reverted relayer tx names its error.
var revertErrors = func() map[[4]byte]abi.Error {
	index := map[[4]byte]abi.Error{}
	for _, meta := range []*bind.MetaData{
		contractICS26Router.ContractICS26RouterMetaData,
		contractICS20Transfer.ContractICS20TransferMetaData,
		spectreContract.ContractSpectreClientMetaData,
	} {
		parsed, err := meta.GetAbi()
		if err != nil || parsed == nil {
			continue
		}
		for _, e := range parsed.Errors {
			var sel [4]byte
			copy(sel[:], e.ID[:4])
			index[sel] = e
		}
	}
	return index
}()

// DescribeRevert turns a failed eth_call into the revert reason when the node
// returned revert data, else the error text.
func DescribeRevert(err error) string {
	var de rpc.DataError
	if errors.As(err, &de) {
		if s, ok := de.ErrorData().(string); ok {
			return describeRevertData(common.FromHex(s))
		}
	}
	return err.Error()
}

func describeRevertData(data []byte) string {
	if len(data) < 4 {
		return "revert without reason"
	}
	if reason, err := abi.UnpackRevert(data); err == nil {
		return reason
	}
	var sel [4]byte
	copy(sel[:], data[:4])
	e, ok := revertErrors[sel]
	if !ok {
		return fmt.Sprintf("unknown error 0x%x", data[:4])
	}
	args, err := e.Inputs.Unpack(data[4:])
	if err != nil {
		return e.Name
	}
	parts := make([]string, len(args))
	for i, a := range args {
		parts[i] = fmt.Sprint(a)
	}
	return e.Name + "(" + strings.Join(parts, ", ") + ")"
}
