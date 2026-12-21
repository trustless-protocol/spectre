package checks

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"aio-bot/chain"

	contractICS26Router "relayer/bindings/ICS26Router"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
)

func init() {
	Register("client_inactive", func() Check {
		return &clientInactive{base: base{name: "client_inactive", defaults: `{}`}}
	})
	Register("router_client_mismatch", func() Check {
		return &routerClientMismatch{base: base{name: "router_client_mismatch", defaults: `{}`}}
	})
	Register("wasm_checksum_changed", func() Check {
		return &wasmChecksumChanged{base: base{name: "wasm_checksum_changed", defaults: `{"expected_checksum":""}`}}
	})
}

// clientInactive: either light client stopped accepting updates.
type clientInactive struct {
	base
	p struct{}
}

func (c *clientInactive) Init(env *chain.Env, params json.RawMessage) error {
	c.env = env
	return DecodeParams(c, params, &c.p)
}

func (c *clientInactive) Needs() []chain.Endpoint {
	return []chain.Endpoint{chain.EthRPC, chain.CosmosRPC}
}

func (c *clientInactive) Run(ctx context.Context) []Finding {
	c.begin()
	s, err := c.env.Spectre(ctx)
	if err != nil {
		return c.fail(err)
	}
	status, err := c.env.WasmClientStatus(ctx)
	if err != nil {
		return c.fail(err)
	}
	var out []Finding
	if s.ClientState.IsFrozen {
		out = append(out, Finding{Key: "spectre", Severity: CRIT,
			Message: fmt.Sprintf("SpectreClient %s is frozen", c.env.Cfg.SpectreClient.Hex())})
	}
	if status != "Active" {
		out = append(out, Finding{Key: "eth_client", Severity: CRIT,
			Message: fmt.Sprintf("ETH client %s status is %q, not Active", c.env.Cfg.CosmosWasmClientID, status)})
	}
	return out
}

// routerClientMismatch: the router no longer routes ics26_client_id to the
// configured spectre_client, so the relayer updates a client nobody uses.
type routerClientMismatch struct {
	base
	p struct{}
}

func (c *routerClientMismatch) Init(env *chain.Env, params json.RawMessage) error {
	c.env = env
	return DecodeParams(c, params, &c.p)
}

func (c *routerClientMismatch) Needs() []chain.Endpoint { return []chain.Endpoint{chain.EthRPC} }

func (c *routerClientMismatch) Run(ctx context.Context) []Finding {
	c.begin()
	router, err := contractICS26Router.NewContractICS26RouterCaller(c.env.Cfg.ICS26Address, c.env.ETH)
	if err != nil {
		return c.fail(fmt.Errorf("bind router: %w", err))
	}
	cctx, cancel := c.env.Ctx(ctx)
	defer cancel()
	got, err := router.GetClient(&bind.CallOpts{Context: cctx}, c.env.Cfg.ICS26ClientID)
	if err != nil {
		return c.fail(fmt.Errorf("router getClient(%q): %w", c.env.Cfg.ICS26ClientID, err))
	}
	if got != c.env.Cfg.SpectreClient {
		return []Finding{{Key: "router", Severity: CRIT, Message: fmt.Sprintf(
			"router maps %s to client %s, but the relayer config has spectre_client %s: the relayer updates the wrong client",
			c.env.Cfg.ICS26ClientID, got.Hex(), c.env.Cfg.SpectreClient.Hex())}}
	}
	return nil
}

// wasmChecksumChanged: the 08-wasm client's code changed (a governance
// migration). It compares with expected_checksum when set, else with the
// value seen last.
type wasmChecksumChanged struct {
	base
	p struct {
		ExpectedChecksum string `json:"expected_checksum"`
	}
	expected string
}

type wasmChecksumState struct {
	Last string `json:"last"`
}

func (c *wasmChecksumChanged) Init(env *chain.Env, params json.RawMessage) error {
	c.env = env
	if err := DecodeParams(c, params, &c.p); err != nil {
		return err
	}
	c.expected = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(c.p.ExpectedChecksum), "0x"))
	if c.expected != "" {
		if _, err := hex.DecodeString(c.expected); err != nil {
			return fmt.Errorf("wasm_checksum_changed: expected_checksum is not hex: %w", err)
		}
	}
	return nil
}

func (c *wasmChecksumChanged) Needs() []chain.Endpoint { return []chain.Endpoint{chain.CosmosRPC} }

func (c *wasmChecksumChanged) Run(ctx context.Context) []Finding {
	c.begin()
	w, err := c.env.WasmClient(ctx)
	if err != nil {
		return c.fail(err)
	}
	current := hex.EncodeToString(w.Checksum)
	var st wasmChecksumState
	if err := c.load(&st); err != nil {
		return c.fail(err)
	}
	baseline := c.expected
	if baseline == "" {
		baseline = st.Last
	}
	var out []Finding
	if baseline != "" && current != baseline {
		out = append(out, Finding{Key: "checksum/" + current, Severity: WARN, Once: true, Message: fmt.Sprintf(
			"ETH client %s wasm checksum changed: %s -> %s", c.env.Cfg.CosmosWasmClientID, baseline, current)})
	}
	if st.Last != current {
		st.Last = current
		if err := c.save(st); err != nil {
			return c.fail(err)
		}
	}
	return out
}
