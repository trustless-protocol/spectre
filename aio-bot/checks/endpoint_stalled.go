package checks

import (
	"context"
	"encoding/json"
	"fmt"

	"aio-bot/chain"
)

func init() {
	Register("endpoint_stalled", func() Check {
		return &endpointStalled{base: base{name: "endpoint_stalled", defaults: `{"max_head_age_seconds":120}`}}
	})
}

// endpointStalled catches an endpoint that answers but no longer follows its
// chain: an old ETH head, an old Cosmos block, or a Cosmos node catching up.
type endpointStalled struct {
	base
	p struct {
		MaxHeadAgeSeconds uint64 `json:"max_head_age_seconds"`
	}
}

func (c *endpointStalled) Init(env *chain.Env, params json.RawMessage) error {
	c.env = env
	if err := DecodeParams(c, params, &c.p); err != nil {
		return err
	}
	if c.p.MaxHeadAgeSeconds == 0 {
		return fmt.Errorf("endpoint_stalled: max_head_age_seconds must be positive")
	}
	return nil
}

func (c *endpointStalled) Needs() []chain.Endpoint {
	return []chain.Endpoint{chain.EthRPC, chain.CosmosRPC}
}

func (c *endpointStalled) Run(ctx context.Context) []Finding {
	c.begin()
	maxAge := seconds(c.p.MaxHeadAgeSeconds)
	now := c.env.Now()

	cctx, cancel := c.env.Ctx(ctx)
	head, err := c.env.ETH.HeaderByNumber(cctx, nil)
	cancel()
	if err != nil {
		return c.fail(fmt.Errorf("eth head: %w", err))
	}
	cosmos, err := c.env.CosmosStatus(ctx)
	if err != nil {
		return c.fail(err)
	}

	var out []Finding
	ethTime := unixTime(head.Time)
	if age := now.Sub(ethTime); age > maxAge {
		out = append(out, Finding{Key: "eth", Severity: WARN,
			Message: fmt.Sprintf("eth_rpc_url head block %d is %s old (%s)", head.Number.Uint64(), human(age), utc(ethTime))})
	}
	switch age := now.Sub(cosmos.LatestBlockTime); {
	case cosmos.CatchingUp:
		out = append(out, Finding{Key: "cosmos", Severity: WARN,
			Message: fmt.Sprintf("tm_rpc_url node is catching up (latest block %d, %s old)", cosmos.LatestHeight, human(age))})
	case age > maxAge:
		out = append(out, Finding{Key: "cosmos", Severity: WARN,
			Message: fmt.Sprintf("tm_rpc_url latest block %d is %s old (%s)", cosmos.LatestHeight, human(age), utc(cosmos.LatestBlockTime))})
	}
	return out
}
