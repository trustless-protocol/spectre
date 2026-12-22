package checks

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"

	"aio-bot/chain"

	contractICS20Transfer "relayer/bindings/ICS20Transfer"
	contractICS26Router "relayer/bindings/ICS26Router"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
)

func init() {
	Register("paused", func() Check {
		return &paused{base: base{name: "paused", defaults: `{}`}}
	})
	Register("escrow_rate_limit", func() Check {
		return &escrowRateLimit{base: base{name: "escrow_rate_limit", defaults: `{"warn_percent":80}`}}
	})
	Register("supply_mismatch", func() Check {
		return &supplyMismatch{base: base{name: "supply_mismatch", defaults: `{"confirm_rounds":2}`}}
	})
	Register("beacon_finality_stalled", func() Check {
		return &beaconFinalityStalled{base: base{name: "beacon_finality_stalled", defaults: `{"max_finality_lag_seconds":1800}`}}
	})
}

// paused: a paused router holds every receive; a paused ICS20 holds every
// transfer. A pause lifted within one round shows only as its events.
type paused struct {
	base
	p struct{}
}

func (c *paused) Init(env *chain.Env, params json.RawMessage) error {
	c.env = env
	return DecodeParams(c, params, &c.p)
}

func (c *paused) Needs() []chain.Endpoint { return []chain.Endpoint{chain.EthRPC} }

func (c *paused) Run(ctx context.Context) []Finding {
	c.begin()
	contracts, err := c.env.Contracts(ctx)
	if err != nil {
		return c.fail(err)
	}
	router, err := contractICS26Router.NewContractICS26RouterCaller(contracts.Router, c.env.ETH)
	if err != nil {
		return c.fail(fmt.Errorf("bind router: %w", err))
	}
	ics20, err := contractICS20Transfer.NewContractICS20TransferCaller(contracts.ICS20, c.env.ETH)
	if err != nil {
		return c.fail(fmt.Errorf("bind ics20: %w", err))
	}
	cctx, cancel := c.env.Ctx(ctx)
	defer cancel()
	routerPaused, err := router.Paused(&bind.CallOpts{Context: cctx})
	if err != nil {
		return c.fail(fmt.Errorf("router paused(): %w", err))
	}
	ics20Paused, err := ics20.Paused(&bind.CallOpts{Context: cctx})
	if err != nil {
		return c.fail(fmt.Errorf("ics20 paused(): %w", err))
	}

	var out []Finding
	if routerPaused {
		out = append(out, Finding{Key: "router", Severity: WARN, Message: fmt.Sprintf(
			"router %s is PAUSED: packet receives are held", contracts.Router.Hex())})
	}
	if ics20Paused {
		out = append(out, Finding{Key: "ics20", Severity: WARN, Message: fmt.Sprintf(
			"ICS20Transfer %s is PAUSED: transfers are held", contracts.ICS20.Hex())})
	}

	var cur eventCursor
	if err := c.load(&cur); err != nil {
		return c.fail(err)
	}
	q := ethereum.FilterQuery{
		Addresses: []common.Address{contracts.Router, contracts.ICS20},
		Topics:    [][]common.Hash{{chain.TopicPaused}},
	}
	logs, next, err := c.env.ScanLogs(ctx, cur.EthNext, q, eventBlocksPerRound)
	if err != nil {
		return c.fail(err)
	}
	for _, l := range logs {
		if (l.Address == contracts.Router && routerPaused) || (l.Address == contracts.ICS20 && ics20Paused) {
			continue // still paused: the state finding above says it
		}
		out = append(out, Finding{Key: logKey(l), Severity: INFO, Once: true, Message: fmt.Sprintf(
			"%s was paused in block %d (tx %s) and is unpaused again", l.Address.Hex(), l.BlockNumber, l.TxHash.Hex())})
	}
	if err := c.save(eventCursor{EthNext: next}); err != nil {
		return c.fail(err)
	}
	return out
}

// escrowRateLimit: an ETH escrow's daily payout cap nearly used up. Past the
// cap, receives back to ETH (and refunds) revert.
type escrowRateLimit struct {
	base
	p struct {
		WarnPercent uint64 `json:"warn_percent"`
	}
}

func (c *escrowRateLimit) Init(env *chain.Env, params json.RawMessage) error {
	c.env = env
	if err := DecodeParams(c, params, &c.p); err != nil {
		return err
	}
	if c.p.WarnPercent == 0 || c.p.WarnPercent > 100 {
		return fmt.Errorf("escrow_rate_limit: warn_percent must be 1-100")
	}
	return nil
}

func (c *escrowRateLimit) Needs() []chain.Endpoint {
	return []chain.Endpoint{chain.EthRPC, chain.CosmosRPC}
}

func (c *escrowRateLimit) Run(ctx context.Context) []Finding {
	c.begin()
	contracts, err := c.env.Contracts(ctx)
	if err != nil {
		return c.fail(err)
	}
	if contracts.Escrow == (common.Address{}) {
		return nil // no escrow yet for this client
	}
	tokens, err := c.env.Tokens(ctx)
	if err != nil {
		return c.fail(err)
	}
	var out []Finding
	ethNative, limited := 0, 0
	for _, t := range tokens {
		if t.Home != chain.HomeEthereum {
			continue
		}
		ethNative++
		limit, usage, err := c.env.RateLimit(ctx, contracts.Escrow, t.ERC20)
		if err != nil {
			return c.fail(err)
		}
		if limit.Sign() == 0 {
			continue // no limit
		}
		limited++
		if pct, over := overPercent(usage, limit, c.p.WarnPercent); over {
			out = append(out, Finding{Key: t.ERC20.Hex(), Severity: WARN, Message: fmt.Sprintf(
				"escrow %s rate limit for %s: %s of %s used today (%s%%); past the cap, receives to ETH revert",
				contracts.Escrow.Hex(), t.ERC20.Hex(), usage, limit, pct)})
		}
	}
	out = append(out, Finding{Key: "tokens", Severity: OK, Message: fmt.Sprintf(
		"escrow rate limits: %d ETH-native token(s), %d with a limit", ethNative, limited)})
	return out
}

// overPercent reports whether usage >= percent% of limit, with the usage
// percentage for the message.
func overPercent(usage, limit *big.Int, percent uint64) (string, bool) {
	lhs := new(big.Int).Mul(usage, big.NewInt(100))
	rhs := new(big.Int).Mul(limit, new(big.Int).SetUint64(percent))
	pct := new(big.Rat).SetFrac(lhs, limit).FloatString(1)
	return pct, lhs.Cmp(rhs) >= 0
}

// supplyMismatch: more minted on the other chain than escrowed on the home
// chain. In normal operation this never holds (lock before mint, burn before
// unlock); the two chains cannot be read at one instant, so it alerts only
// after confirm_rounds rounds in a row.
type supplyMismatch struct {
	base
	p struct {
		ConfirmRounds int `json:"confirm_rounds"`
	}
	streak map[string]int
}

func (c *supplyMismatch) Init(env *chain.Env, params json.RawMessage) error {
	c.env = env
	if err := DecodeParams(c, params, &c.p); err != nil {
		return err
	}
	if c.p.ConfirmRounds < 1 {
		return fmt.Errorf("supply_mismatch: confirm_rounds must be at least 1")
	}
	c.streak = map[string]int{}
	return nil
}

func (c *supplyMismatch) Needs() []chain.Endpoint {
	return []chain.Endpoint{chain.EthRPC, chain.CosmosRPC}
}

func (c *supplyMismatch) Run(ctx context.Context) []Finding {
	c.begin()
	contracts, err := c.env.Contracts(ctx)
	if err != nil {
		return c.fail(err)
	}
	tokens, err := c.env.Tokens(ctx)
	if err != nil {
		return c.fail(err)
	}
	var cosmosEscrow string
	var out []Finding
	var backed []string
	seen := map[string]bool{}
	for _, t := range tokens {
		key := t.Home + "/" + t.Name
		seen[key] = true
		var minted, escrowed *big.Int
		var where string
		switch t.Home {
		case chain.HomeEthereum:
			if minted, err = c.env.SupplyOf(ctx, t.CosmosDenom); err != nil {
				return c.fail(err)
			}
			escrowed = new(big.Int)
			if contracts.Escrow != (common.Address{}) {
				if escrowed, err = c.env.ERC20BalanceOf(ctx, t.ERC20, contracts.Escrow); err != nil {
					return c.fail(err)
				}
			}
			where = fmt.Sprintf("minted %s %s on Cosmos > escrowed %s on ETH (escrow %s)", minted, t.CosmosDenom, escrowed, contracts.Escrow.Hex())
		case chain.HomeCosmos:
			if minted, err = c.env.ERC20TotalSupply(ctx, t.ERC20); err != nil {
				return c.fail(err)
			}
			if cosmosEscrow == "" {
				if cosmosEscrow, err = c.env.EscrowAddress(ctx, c.env.Cfg.CosmosWasmClientID); err != nil {
					return c.fail(err)
				}
			}
			if escrowed, err = c.env.Balance(ctx, cosmosEscrow, t.CosmosDenom); err != nil {
				return c.fail(err)
			}
			where = fmt.Sprintf("minted %s on ETH (IBCERC20 %s) > escrowed %s %s on Cosmos (escrow %s)", minted, t.ERC20.Hex(), escrowed, t.CosmosDenom, cosmosEscrow)
		default:
			continue
		}
		if minted.Cmp(escrowed) <= 0 {
			c.streak[key] = 0
			backed = append(backed, fmt.Sprintf("%s minted %s <= escrowed %s", key, minted, escrowed))
			continue
		}
		c.streak[key]++
		if c.streak[key] >= c.p.ConfirmRounds {
			out = append(out, Finding{Key: key, Severity: CRIT, Message: fmt.Sprintf(
				"SUPPLY MISMATCH for %s-native %s: %s, %d rounds in a row", t.Home, t.Name, where, c.streak[key])})
		}
	}
	for key := range c.streak {
		if !seen[key] {
			delete(c.streak, key)
		}
	}
	out = append(out, Finding{Key: "tokens", Severity: OK, Message: supplyStatus(len(tokens), backed)})
	return out
}

// supplyStatus is the status line: how many tokens were checked, with the
// first few amounts.
func supplyStatus(total int, backed []string) string {
	if total == 0 {
		return "supply: no bridged token found yet"
	}
	shown := backed
	if len(shown) > 5 {
		shown = shown[:5]
	}
	msg := fmt.Sprintf("supply: %d token(s) checked, %d backed", total, len(backed))
	if len(shown) > 0 {
		msg += ": " + strings.Join(shown, "; ")
		if len(backed) > len(shown) {
			msg += "; …"
		}
	}
	return msg
}

// beaconFinalityStalled: the relayer relays finalized ETH blocks only, so a
// stalled finality stops ETH -> Cosmos.
type beaconFinalityStalled struct {
	base
	p struct {
		MaxFinalityLagSeconds uint64 `json:"max_finality_lag_seconds"`
	}
}

func (c *beaconFinalityStalled) Init(env *chain.Env, params json.RawMessage) error {
	c.env = env
	if err := DecodeParams(c, params, &c.p); err != nil {
		return err
	}
	if env.Beacon == nil {
		return Skip("no eth_beacon_api_url in the relayer config")
	}
	return nil
}

func (c *beaconFinalityStalled) Needs() []chain.Endpoint { return []chain.Endpoint{chain.Beacon} }

func (c *beaconFinalityStalled) Run(ctx context.Context) []Finding {
	c.begin()
	cctx, cancel := c.env.Ctx(ctx)
	defer cancel()
	secondsPerSlot, slotsPerEpoch, err := c.env.Beacon.Spec(cctx)
	if err != nil {
		return c.fail(err)
	}
	head, err := c.env.Beacon.HeadSlot(cctx)
	if err != nil {
		return c.fail(err)
	}
	finalized, err := c.env.Beacon.FinalizedEpoch(cctx)
	if err != nil {
		return c.fail(err)
	}
	lag := chain.FinalityLag(head, finalized, slotsPerEpoch, secondsPerSlot)
	if lag > seconds(c.p.MaxFinalityLagSeconds) {
		return []Finding{{Key: "beacon", Severity: WARN, Message: fmt.Sprintf(
			"beacon finality stalled: head slot %d is %s past finalized epoch %d; ETH -> Cosmos relaying waits for finality",
			head, human(lag), finalized)}}
	}
	return nil
}
