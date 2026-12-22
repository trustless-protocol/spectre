package checks

import (
	"context"
	"encoding/json"
	"fmt"

	"aio-bot/chain"
)

func init() {
	Register("wrong_network", func() Check {
		return &wrongNetwork{base: base{name: "wrong_network", defaults: `{}`}}
	})
}

// wrongNetwork catches a config pointed at the wrong chain: each RPC must serve
// the chain the counterparty light client tracks.
type wrongNetwork struct {
	base
	p struct{}
}

func (c *wrongNetwork) Init(env *chain.Env, params json.RawMessage) error {
	c.env = env
	return DecodeParams(c, params, &c.p)
}

func (c *wrongNetwork) Needs() []chain.Endpoint {
	return []chain.Endpoint{chain.EthRPC, chain.CosmosRPC}
}

func (c *wrongNetwork) Run(ctx context.Context) []Finding {
	c.begin()
	cctx, cancel := c.env.Ctx(ctx)
	ethChainID, err := c.env.ETH.ChainID(cctx)
	cancel()
	if err != nil {
		return c.fail(fmt.Errorf("eth_chainId: %w", err))
	}
	wasm, err := c.env.WasmClient(ctx)
	if err != nil {
		return c.fail(err)
	}
	cosmos, err := c.env.CosmosStatus(ctx)
	if err != nil {
		return c.fail(err)
	}
	spectre, err := c.env.Spectre(ctx)
	if err != nil {
		return c.fail(err)
	}

	var out []Finding
	if !ethChainID.IsUint64() || ethChainID.Uint64() != wasm.State.ChainID {
		out = append(out, Finding{Key: "eth", Severity: CRIT, Message: fmt.Sprintf(
			"eth_rpc_url serves chain id %s but ETH client %s tracks chain id %d",
			ethChainID, c.env.Cfg.CosmosWasmClientID, wasm.State.ChainID)})
	}
	if cosmos.Network != spectre.ClientState.ChainId {
		out = append(out, Finding{Key: "cosmos", Severity: CRIT, Message: fmt.Sprintf(
			"tm_rpc_url serves network %q but SpectreClient %s tracks chain %q",
			cosmos.Network, c.env.Cfg.SpectreClient.Hex(), spectre.ClientState.ChainId)})
	}
	return out
}
