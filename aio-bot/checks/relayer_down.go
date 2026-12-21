package checks

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"aio-bot/chain"

	"relayer/status"
)

func init() {
	Register("relayer_down", func() Check {
		return &relayerDown{base: base{name: "relayer_down", defaults: `{"status_address":"","loop_silence_factor":3}`}}
	})
}

// loopIntervals are the relayer's loop periods (relayer/relay/module.go). The
// subscriber is absent: it does not beat (relayer/relay/heartbeat.go). The
// refresh loop ticks every minute but backs off to refreshBackoffCeiling (5m)
// while it fails, so its longest normal gap is 5m.
var loopIntervals = map[string]time.Duration{
	"refresh":         5 * time.Minute,
	"timeout-scan":    30 * time.Second,
	"packet-flush":    5 * time.Minute,
	"periodic-update": 24 * time.Hour,
}

// relayerDown reads the relayer's status endpoint: no answer, or a loop silent
// for more than loop_silence_factor times its period.
type relayerDown struct {
	base
	p struct {
		StatusAddress     string  `json:"status_address"`
		LoopSilenceFactor float64 `json:"loop_silence_factor"`
	}
	addr string
}

func (c *relayerDown) Init(env *chain.Env, params json.RawMessage) error {
	c.env = env
	if err := DecodeParams(c, params, &c.p); err != nil {
		return err
	}
	if c.p.LoopSilenceFactor < 1 {
		return fmt.Errorf("relayer_down: loop_silence_factor must be at least 1")
	}
	c.addr = strings.TrimSpace(c.p.StatusAddress)
	if c.addr == "" {
		c.addr = env.Cfg.StatusAddress
	}
	if c.addr == "" {
		return Skip("no status_address: set it in the relayer config (or in this check's params)")
	}
	return nil
}

func (c *relayerDown) Needs() []chain.Endpoint { return nil }

func (c *relayerDown) Run(ctx context.Context) []Finding {
	c.begin()
	cctx, cancel := c.env.Ctx(ctx)
	defer cancel()
	snap, err := status.Fetch(cctx, c.addr)
	if err != nil {
		return []Finding{{Key: "status", Severity: CRIT, Message: fmt.Sprintf("relayer status endpoint %s is not answering: %v", c.addr, err)}}
	}
	var out []Finding
	for _, path := range snap.Paths {
		for _, loop := range path.Loops {
			interval, known := loopIntervals[loop.Worker]
			if !known || loop.LastTick.IsZero() {
				continue
			}
			silent := snap.Now.Sub(loop.LastTick)
			limit := time.Duration(c.p.LoopSilenceFactor * float64(interval))
			if silent > limit {
				out = append(out, Finding{Key: "loop/" + path.Path + "/" + loop.Worker, Severity: CRIT, Message: fmt.Sprintf(
					"relayer loop %s on %s silent for %s (period %s, last note: %q)", loop.Worker, path.Path, human(silent), interval, loop.Note)})
			}
		}
	}
	return out
}
