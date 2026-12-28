package checks

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"time"

	"aio-bot/chain"

	contractICS26Router "relayer/bindings/ICS26Router"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/ethereum/go-ethereum/common"
)

func init() {
	Register("wallet_balance", func() Check {
		return &walletBalance{base: base{name: "wallet_balance", defaults: `{"min_eth":"0.05","min_cosmos":""}`}}
	})
	Register("gas_above_cap", func() Check {
		return &gasAboveCap{base: base{name: "gas_above_cap", defaults: `{"max_fee_per_gas_wei":"","max_priority_fee_per_gas_wei":""}`}}
	})
	Register("tx_stuck_mempool", func() Check {
		return &txStuckMempool{base: base{name: "tx_stuck_mempool", defaults: `{"max_pending_seconds":600}`}}
	})
	Register("relayer_role_lost", func() Check {
		return &relayerRoleLost{base: base{name: "relayer_role_lost", defaults: `{}`}}
	})
}

// walletBalance: the relayer's wallets must be able to pay for proofs and txs.
type walletBalance struct {
	base
	p struct {
		MinEth    string `json:"min_eth"`
		MinCosmos string `json:"min_cosmos"`
	}
	ethAddr   common.Address
	hasEth    bool
	minEth    *big.Int
	minCosmos *sdk.Coin
	needs     []chain.Endpoint
}

func (c *walletBalance) Init(env *chain.Env, params json.RawMessage) error {
	c.env = env
	if err := DecodeParams(c, params, &c.p); err != nil {
		return err
	}
	var err error
	if c.minEth, err = parseEther(c.p.MinEth); err != nil {
		return fmt.Errorf("wallet_balance: min_eth: %w", err)
	}
	c.ethAddr, c.hasEth = env.WalletETH()
	if c.hasEth {
		c.needs = append(c.needs, chain.EthRPC)
	}
	if s := strings.TrimSpace(c.p.MinCosmos); s != "" && env.Wallet.CosmosAddress != "" {
		coin, err := sdk.ParseCoinNormalized(s)
		if err != nil {
			return fmt.Errorf("wallet_balance: min_cosmos %q: want an amount with its denom, e.g. 5000000uatom: %w", s, err)
		}
		c.minCosmos = &coin
		c.needs = append(c.needs, chain.CosmosRPC)
	}
	if !c.hasEth && c.minCosmos == nil {
		return Skip("no relayer.eth_address, and no relayer.cosmos_address with min_cosmos")
	}
	return nil
}

func (c *walletBalance) Needs() []chain.Endpoint { return c.needs }

func (c *walletBalance) Run(ctx context.Context) []Finding {
	c.begin()
	var out []Finding
	if c.hasEth {
		cctx, cancel := c.env.Ctx(ctx)
		bal, err := c.env.ETH.BalanceAt(cctx, c.ethAddr, nil)
		cancel()
		if err != nil {
			return c.fail(fmt.Errorf("eth balance of %s: %w", c.ethAddr.Hex(), err))
		}
		f := Finding{Key: "eth", Severity: OK, Message: fmt.Sprintf("relayer ETH wallet %s: %s", c.ethAddr.Hex(), formatEther(bal)),
			Short: "ETH wallet " + formatEther(bal), ShortOrder: ShortWallet}
		if bal.Cmp(c.minEth) < 0 {
			f.Severity = WARN
			f.Message = fmt.Sprintf("relayer ETH wallet %s balance %s is below %s", c.ethAddr.Hex(), formatEther(bal), formatEther(c.minEth))
		}
		out = append(out, f)
	}
	if c.minCosmos != nil {
		addr := c.env.Wallet.CosmosAddress
		bal, err := c.env.Balance(ctx, addr, c.minCosmos.Denom)
		if err != nil {
			return c.fail(fmt.Errorf("cosmos balance of %s: %w", addr, err))
		}
		f := Finding{Key: "cosmos", Severity: OK, Message: fmt.Sprintf("relayer Cosmos wallet %s: %s%s", addr, bal, c.minCosmos.Denom),
			Short: "Cosmos wallet " + formatCoin(bal, c.minCosmos.Denom), ShortOrder: ShortWallet}
		if bal.Cmp(c.minCosmos.Amount.BigInt()) < 0 {
			f.Severity = WARN
			f.Message = fmt.Sprintf("relayer Cosmos wallet %s balance %s%s is below %s", addr, bal, c.minCosmos.Denom, c.minCosmos)
		}
		out = append(out, f)
	}
	return out
}

// gasAboveCap mirrors the relayer's fee-cap rule (relayer/transaction/feecap.go
// dynamicFees): a first send is refused when base fee + tip (the tip held at
// its cap) is above ETH_MAX_FEE_PER_GAS. The bot cannot read the relayer's
// .env (it holds keys), so the caps are given here.
type gasAboveCap struct {
	base
	p struct {
		MaxFeePerGasWei         string `json:"max_fee_per_gas_wei"`
		MaxPriorityFeePerGasWei string `json:"max_priority_fee_per_gas_wei"`
	}
	maxFee, maxTip *big.Int
}

func (c *gasAboveCap) Init(env *chain.Env, params json.RawMessage) error {
	c.env = env
	if err := DecodeParams(c, params, &c.p); err != nil {
		return err
	}
	maxFee, set, err := parseWei("max_fee_per_gas_wei", c.p.MaxFeePerGasWei)
	if err != nil {
		return fmt.Errorf("gas_above_cap: %w", err)
	}
	if !set || maxFee.Sign() == 0 {
		return Skip("no max_fee_per_gas_wei (or 0 = the relayer has no fee cap)")
	}
	c.maxFee = maxFee
	maxTip, set, err := parseWei("max_priority_fee_per_gas_wei", c.p.MaxPriorityFeePerGasWei)
	if err != nil {
		return fmt.Errorf("gas_above_cap: %w", err)
	}
	if set && maxTip.Sign() > 0 {
		c.maxTip = maxTip
	}
	return nil
}

func (c *gasAboveCap) Needs() []chain.Endpoint { return []chain.Endpoint{chain.EthRPC} }

func (c *gasAboveCap) Run(ctx context.Context) []Finding {
	c.begin()
	cctx, cancel := c.env.Ctx(ctx)
	defer cancel()
	head, err := c.env.ETH.HeaderByNumber(cctx, nil)
	if err != nil {
		return c.fail(fmt.Errorf("eth head: %w", err))
	}
	if head.BaseFee == nil {
		price, err := c.env.ETH.SuggestGasPrice(cctx)
		if err != nil {
			return c.fail(fmt.Errorf("eth_gasPrice: %w", err))
		}
		if price.Cmp(c.maxFee) > 0 {
			return []Finding{{Key: "eth", Severity: WARN, Message: fmt.Sprintf(
				"gas price %s wei is above the relayer cap %s: the relayer refuses new txs", price, c.maxFee)}}
		}
		return nil
	}
	tip, err := c.env.ETH.SuggestGasTipCap(cctx)
	if err != nil {
		return c.fail(fmt.Errorf("eth_maxPriorityFeePerGas: %w", err))
	}
	if c.maxTip != nil && tip.Cmp(c.maxTip) > 0 {
		tip = c.maxTip
	}
	if needed := new(big.Int).Add(head.BaseFee, tip); needed.Cmp(c.maxFee) > 0 {
		return []Finding{{Key: "eth", Severity: WARN, Message: fmt.Sprintf(
			"base fee %s + tip %s wei per gas is above the relayer cap %s: the relayer refuses new txs", head.BaseFee, tip, c.maxFee)}}
	}
	return nil
}

// txStuckMempool: the relayer's ETH wallet has pending txs and its mined nonce
// has not moved for max_pending_seconds.
type txStuckMempool struct {
	base
	p struct {
		MaxPendingSeconds uint64 `json:"max_pending_seconds"`
	}
	addr        common.Address
	stuckNonce  uint64
	stuckSince  time.Time
	stuckActive bool
}

func (c *txStuckMempool) Init(env *chain.Env, params json.RawMessage) error {
	c.env = env
	if err := DecodeParams(c, params, &c.p); err != nil {
		return err
	}
	var ok bool
	if c.addr, ok = env.WalletETH(); !ok {
		return Skip("no relayer.eth_address")
	}
	return nil
}

func (c *txStuckMempool) Needs() []chain.Endpoint { return []chain.Endpoint{chain.EthRPC} }

func (c *txStuckMempool) Run(ctx context.Context) []Finding {
	c.begin()
	cctx, cancel := c.env.Ctx(ctx)
	defer cancel()
	pending, err := c.env.ETH.PendingNonceAt(cctx, c.addr)
	if err != nil {
		return c.fail(fmt.Errorf("pending nonce: %w", err))
	}
	mined, err := c.env.ETH.NonceAt(cctx, c.addr, nil)
	if err != nil {
		return c.fail(fmt.Errorf("latest nonce: %w", err))
	}
	now := c.env.Now()
	if pending <= mined {
		c.stuckActive = false
		return nil
	}
	if !c.stuckActive || c.stuckNonce != mined {
		c.stuckActive, c.stuckNonce, c.stuckSince = true, mined, now
	}
	if stuck := now.Sub(c.stuckSince); stuck >= seconds(c.p.MaxPendingSeconds) {
		return []Finding{{Key: "eth", Severity: WARN, Message: fmt.Sprintf(
			"relayer ETH wallet %s has %d tx pending; nonce %d not mined for %s", c.addr.Hex(), pending-mined, mined, human(stuck))}}
	}
	return nil
}

// relayerRoleLost: the relayer must be able to call every router function it
// uses right away. AccessManager.canCall answers for the role and for the
// permissionless (public role) setup alike.
type relayerRoleLost struct {
	base
	p         struct{}
	addr      common.Address
	selectors map[string][4]byte
}

func (c *relayerRoleLost) Init(env *chain.Env, params json.RawMessage) error {
	c.env = env
	if err := DecodeParams(c, params, &c.p); err != nil {
		return err
	}
	var ok bool
	if c.addr, ok = env.WalletETH(); !ok {
		return Skip("no relayer.eth_address")
	}
	routerABI, err := contractICS26Router.ContractICS26RouterMetaData.GetAbi()
	if err != nil {
		return fmt.Errorf("relayer_role_lost: router abi: %w", err)
	}
	c.selectors = map[string][4]byte{}
	// The relayer selectors (scripts/deployments/IBCSelectorLib.sol ics26RelayerSelectors).
	for _, name := range []string{"recvPacket", "ackPacket", "timeoutPacket", "updateApplicationState", "updateConsensusState"} {
		m, ok := routerABI.Methods[name]
		if !ok {
			return fmt.Errorf("relayer_role_lost: router abi has no %s", name)
		}
		var sel [4]byte
		copy(sel[:], m.ID)
		c.selectors[name] = sel
	}
	return nil
}

func (c *relayerRoleLost) Needs() []chain.Endpoint { return []chain.Endpoint{chain.EthRPC} }

func (c *relayerRoleLost) Run(ctx context.Context) []Finding {
	c.begin()
	contracts, err := c.env.Contracts(ctx)
	if err != nil {
		return c.fail(err)
	}
	var out []Finding
	for _, name := range []string{"recvPacket", "ackPacket", "timeoutPacket", "updateApplicationState", "updateConsensusState"} {
		immediate, delay, err := c.env.CanCall(ctx, contracts.AccessManager, c.addr, contracts.Router, c.selectors[name])
		if err != nil {
			return c.fail(err)
		}
		if !immediate {
			out = append(out, Finding{Key: name, Severity: CRIT, Message: fmt.Sprintf(
				"relayer %s cannot call router.%s now (AccessManager canCall: immediate=false, delay=%ds): its txs revert without a reason string",
				c.addr.Hex(), name, delay)})
		}
	}
	return out
}
