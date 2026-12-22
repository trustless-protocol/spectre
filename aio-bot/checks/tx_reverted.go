package checks

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"

	"aio-bot/chain"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

func init() {
	Register("tx_reverted", func() Check {
		return &txReverted{base: base{name: "tx_reverted", defaults: `{}`}}
	})
}

// receiptBlocksPerRound bounds one round's block-receipt scan: catching up
// after downtime goes at this pace, well ahead of the ~5 blocks a minute ETH
// produces.
const receiptBlocksPerRound = 20

// txReverted reports each failed tx of the relayer's wallets: an ETH receipt
// with status 0 (with the revert reason from a replay), a Cosmos tx with a
// non-zero code (found by its fee payer, which ante events index even on
// failure).
type txReverted struct {
	base
	p         struct{}
	ethAddr   common.Address
	hasEth    bool
	cosmos    string
	needs     []chain.Endpoint
	maxBlocks uint64
}

type txRevertedState struct {
	EthNext    uint64 `json:"eth_next"`
	CosmosNext int64  `json:"cosmos_next"`
}

func (c *txReverted) Init(env *chain.Env, params json.RawMessage) error {
	c.env = env
	if err := DecodeParams(c, params, &c.p); err != nil {
		return err
	}
	c.ethAddr, c.hasEth = env.WalletETH()
	c.cosmos = env.Wallet.CosmosAddress
	if c.hasEth {
		c.needs = append(c.needs, chain.EthRPC)
	}
	if c.cosmos != "" {
		c.needs = append(c.needs, chain.CosmosRPC)
	}
	if !c.hasEth && c.cosmos == "" {
		return Skip("no relayer.eth_address or relayer.cosmos_address")
	}
	c.maxBlocks = receiptBlocksPerRound
	return nil
}

func (c *txReverted) Needs() []chain.Endpoint { return c.needs }

// blockReceipt is the part of an eth_getBlockReceipts entry this check reads;
// go-ethereum's Receipt drops from and to.
type blockReceipt struct {
	TxHash common.Hash     `json:"transactionHash"`
	From   common.Address  `json:"from"`
	To     *common.Address `json:"to"`
	Status hexutil.Uint64  `json:"status"`
}

func (c *txReverted) Run(ctx context.Context) []Finding {
	c.begin()
	var st txRevertedState
	if err := c.load(&st); err != nil {
		return c.fail(err)
	}
	var out []Finding
	if c.hasEth {
		from, to, next, ok, err := c.env.EthRange(ctx, st.EthNext, c.maxBlocks)
		if err != nil {
			return c.fail(err)
		}
		if ok {
			found, err := c.scanEth(ctx, from, to)
			if err != nil {
				return c.fail(err)
			}
			out = append(out, found...)
		}
		st.EthNext = next
	}
	if c.cosmos != "" {
		from, to, next, ok, err := c.env.CosmosRange(ctx, st.CosmosNext)
		if err != nil {
			return c.fail(err)
		}
		if ok {
			q := fmt.Sprintf("tx.fee_payer='%s' AND tx.height>=%d AND tx.height<=%d", c.cosmos, from, to)
			txs, err := c.env.TxSearch(ctx, q)
			if err != nil {
				return c.fail(err)
			}
			for _, tx := range txs {
				if tx.TxResult.Code == 0 {
					continue
				}
				log := tx.TxResult.Log
				if len(log) > 300 {
					log = log[:300] + "…"
				}
				out = append(out, Finding{Key: "cosmos/" + tx.Hash.String(), Severity: WARN, Once: true, Message: fmt.Sprintf(
					"relayer Cosmos tx %s failed at height %d (code %d, %s): %s", tx.Hash, tx.Height, tx.TxResult.Code, tx.TxResult.Codespace, log)})
			}
		}
		st.CosmosNext = next
	}
	if err := c.save(st); err != nil {
		return c.fail(err)
	}
	return out
}

func (c *txReverted) scanEth(ctx context.Context, from, to uint64) ([]Finding, error) {
	var out []Finding
	for b := from; b <= to; b++ {
		var receipts []blockReceipt
		cctx, cancel := c.env.Ctx(ctx)
		err := c.env.ETH.Client().CallContext(cctx, &receipts, "eth_getBlockReceipts", hexutil.EncodeUint64(b))
		cancel()
		if err != nil {
			return nil, fmt.Errorf("eth_getBlockReceipts %d: %w", b, err)
		}
		for _, r := range receipts {
			if r.From != c.ethAddr || r.Status != 0 {
				continue
			}
			out = append(out, Finding{Key: "eth/" + r.TxHash.Hex(), Severity: WARN, Once: true, Message: fmt.Sprintf(
				"relayer ETH tx %s reverted in block %d: %s", r.TxHash.Hex(), b, c.revertReason(ctx, r.TxHash, b))})
		}
	}
	return out, nil
}

// revertReason replays the tx on the parent block's state. Txs earlier in the
// same block are not replayed, so the reason is a best effort.
func (c *txReverted) revertReason(ctx context.Context, hash common.Hash, block uint64) string {
	cctx, cancel := c.env.Ctx(ctx)
	defer cancel()
	tx, _, err := c.env.ETH.TransactionByHash(cctx, hash)
	if err != nil {
		return "reason unknown: " + err.Error()
	}
	msg := ethereum.CallMsg{From: c.ethAddr, To: tx.To(), Gas: tx.Gas(), Value: tx.Value(), Data: tx.Data()}
	_, err = c.env.ETH.CallContract(cctx, msg, new(big.Int).SetUint64(block-1))
	if err == nil {
		return "the replay on the parent block does not revert (state changed within the block)"
	}
	return chain.DescribeRevert(err)
}
