package checks

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"aio-bot/chain"
)

const expiryDefaults = `{"warn_seconds":2700,"crit_seconds":900}`

func init() {
	Register("spectre_client_expiry", func() Check {
		return &spectreClientExpiry{expiry: expiry{base: base{name: "spectre_client_expiry", defaults: expiryDefaults}}}
	})
	Register("eth_client_expiry", func() Check {
		return &ethClientExpiry{expiry: expiry{base: base{name: "eth_client_expiry", defaults: expiryDefaults}}}
	})
}

// expiry is the shared part of the two client-expiry checks. The thresholds
// stay under one hour on purpose: the relayer refreshes a client at one hour
// before expiry (relayer/relay/refresh.go needsRefresh), so a higher threshold
// would fire on every refresh cycle.
type expiry struct {
	base
	p struct {
		WarnSeconds uint64 `json:"warn_seconds"`
		CritSeconds uint64 `json:"crit_seconds"`
	}
}

func (c *expiry) init(env *chain.Env, self Check, params json.RawMessage) error {
	c.env = env
	if err := DecodeParams(self, params, &c.p); err != nil {
		return err
	}
	if c.p.CritSeconds > c.p.WarnSeconds {
		return fmt.Errorf("%s: crit_seconds (%d) must not exceed warn_seconds (%d)", c.name, c.p.CritSeconds, c.p.WarnSeconds)
	}
	return nil
}

func (c *expiry) grade(key, what, label string, expiresAt time.Time) Finding {
	return expiryFinding(key, what, label, expiresAt, c.env.Now(), seconds(c.p.WarnSeconds), seconds(c.p.CritSeconds))
}

// spectreClientExpiry: the SpectreClient on ETH expires a trusting period after
// its pinned validator-set snapshot, the same anchor the contract and the
// relayer use (relayer/services/services.go CosmosClientExpiry).
type spectreClientExpiry struct{ expiry }

func (c *spectreClientExpiry) Init(env *chain.Env, params json.RawMessage) error {
	return c.init(env, c, params)
}

// Needs is ETH only. A Cosmos outage is when the relayer cannot refresh this
// client, so the expiry alert must keep running then. Only a pre-#541 client
// (no getPinnedSnapshot) reads Cosmos; it then fails on its own and, after a
// few rounds, raises check_error.
func (c *spectreClientExpiry) Needs() []chain.Endpoint {
	return []chain.Endpoint{chain.EthRPC}
}

func (c *spectreClientExpiry) Run(ctx context.Context) []Finding {
	c.begin()
	s, err := c.env.Spectre(ctx)
	if err != nil {
		return c.fail(err)
	}
	anchor, note := s.PinnedTime, ""
	if !s.HasPinned {
		// Pre-#541 client: the latest height's header time, as the relayer falls back to.
		anchor, err = c.env.CosmosBlockTime(ctx, int64(s.ClientState.LatestHeight.RevisionHeight))
		if err != nil {
			return c.fail(err)
		}
		note = " (no getPinnedSnapshot: measured from the latest height)"
	}
	expiresAt := anchor.Add(seconds(uint64(s.ClientState.TrustingPeriod)))
	f := c.grade("spectre", "SpectreClient "+c.env.Cfg.SpectreClient.Hex()+note, "SpectreClient", expiresAt)
	return []Finding{f}
}

// ethClientExpiry: the 08-wasm ETH client on Cosmos must be advanced within
// about two sync-committee periods of its latest slot; like the relayer
// (relayer/chain/cosmos/destination.go ethClientExpiry) this reports one period
// after that slot, deliberately early.
type ethClientExpiry struct{ expiry }

func (c *ethClientExpiry) Init(env *chain.Env, params json.RawMessage) error {
	return c.init(env, c, params)
}

func (c *ethClientExpiry) Needs() []chain.Endpoint { return []chain.Endpoint{chain.CosmosRPC} }

func (c *ethClientExpiry) Run(ctx context.Context) []Finding {
	c.begin()
	w, err := c.env.WasmClient(ctx)
	if err != nil {
		return c.fail(err)
	}
	trustedAt, ok := w.SlotTime(w.State.LatestSlot)
	period, ok2 := w.SyncCommitteePeriod()
	if !ok || !ok2 {
		return c.fail(fmt.Errorf("ETH client %s: client state numbers do not fit (slot %d)", c.env.Cfg.CosmosWasmClientID, w.State.LatestSlot))
	}
	what := fmt.Sprintf("ETH client %s (slot %d)", c.env.Cfg.CosmosWasmClientID, w.State.LatestSlot)
	return []Finding{c.grade("eth_client", what, "ETH client", trustedAt.Add(period))}
}
