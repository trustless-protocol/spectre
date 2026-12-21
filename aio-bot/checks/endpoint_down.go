package checks

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"aio-bot/chain"

	"github.com/ethereum/go-ethereum/ethclient"
)

func init() {
	Register("endpoint_down", func() Check {
		return &endpointDown{base: base{name: "endpoint_down", defaults: `{"fails_before_alert":3}`}}
	})
}

// endpointDown probes every URL of the relayer config. An endpoint failing
// fails_before_alert rounds in a row is down; the engine then holds back the
// checks that need it (suppress_when_endpoint_down).
type endpointDown struct {
	base
	p struct {
		FailsBeforeAlert int `json:"fails_before_alert"`
	}
	probes []probe
	fails  map[chain.Endpoint]int
	down   []chain.Endpoint
}

type probe struct {
	endpoint chain.Endpoint
	run      func(ctx context.Context) error
}

func (c *endpointDown) Init(env *chain.Env, params json.RawMessage) error {
	c.env = env
	if err := DecodeParams(c, params, &c.p); err != nil {
		return err
	}
	if c.p.FailsBeforeAlert < 1 {
		return fmt.Errorf("endpoint_down: fails_before_alert must be at least 1")
	}
	c.fails = map[chain.Endpoint]int{}
	c.probes = []probe{
		{chain.EthRPC, func(ctx context.Context) error { _, err := env.ETH.BlockNumber(ctx); return err }},
		{chain.CosmosRPC, func(ctx context.Context) error { _, err := env.Cosmos.Status(ctx); return err }},
	}
	if env.Cfg.EthWSURL != "" {
		c.probes = append(c.probes, probe{chain.EthWS, func(ctx context.Context) error {
			ws, err := ethclient.DialContext(ctx, env.Cfg.EthWSURL)
			if err != nil {
				return err
			}
			defer ws.Close()
			_, err = ws.BlockNumber(ctx)
			return err
		}})
	}
	if env.Beacon != nil {
		c.probes = append(c.probes, probe{chain.Beacon, func(ctx context.Context) error {
			_, err := env.Beacon.HeadSlot(ctx)
			return err
		}})
	}
	return nil
}

func (c *endpointDown) Needs() []chain.Endpoint { return nil }

func (c *endpointDown) DownEndpoints() []chain.Endpoint { return c.down }

func (c *endpointDown) Run(ctx context.Context) []Finding {
	c.begin()
	errs := make([]error, len(c.probes))
	var wg sync.WaitGroup
	for i, p := range c.probes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cctx, cancel := c.env.Ctx(ctx)
			defer cancel()
			errs[i] = p.run(cctx)
		}()
	}
	wg.Wait()

	c.down = nil
	var out []Finding
	for i, p := range c.probes {
		if errs[i] == nil {
			c.fails[p.endpoint] = 0
			continue
		}
		c.fails[p.endpoint]++
		n := c.fails[p.endpoint]
		if n < c.p.FailsBeforeAlert {
			// A status line until it counts as down, so a one-pass check shows it.
			out = append(out, Finding{
				Key:      string(p.endpoint),
				Severity: OK,
				Message:  fmt.Sprintf("%s failed %d round(s) in a row (down at %d): %v", p.endpoint, n, c.p.FailsBeforeAlert, errs[i]),
			})
			continue
		}
		c.down = append(c.down, p.endpoint)
		out = append(out, Finding{
			Key:      string(p.endpoint),
			Severity: CRIT,
			Message:  fmt.Sprintf("%s is down: %d failed rounds in a row: %v", p.endpoint, n, errs[i]),
		})
	}
	return out
}
