// Package checks holds one file per check. Each file registers its check in
// init(); the engine runs whatever is registered and never names a check.
//
// Adding a check = one new file that calls Register, plus one row in the
// design's table and one entry in alerts.example.json.
package checks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"

	"aio-bot/chain"
)

// Severity of a finding. OK findings are status lines (shown in the daily
// summary and gRPC), never alerts.
type Severity int

const (
	OK Severity = iota
	INFO
	WARN
	CRIT
)

func (s Severity) String() string {
	switch s {
	case OK:
		return "OK"
	case INFO:
		return "INFO"
	case WARN:
		return "WARN"
	case CRIT:
		return "CRIT"
	default:
		return fmt.Sprintf("Severity(%d)", int(s))
	}
}

// Finding is one result of a check.
type Finding struct {
	Key      string // stable id inside the check, e.g. "eth_rpc_url", "cosmos->eth/42"
	Severity Severity
	Message  string
	Once     bool   // event: sent once, never repeated, no "resolved"
	Short    string // optional: a few words for the daily summary's OK line, e.g. "SpectreClient trust 8h21m"
	// ShortOrder places Short in that line, lowest first: ShortTrust,
	// ShortPackets, ShortWallet.
	ShortOrder int
}

// Places of a Short in the daily summary's OK line.
const (
	ShortTrust = iota + 1
	ShortPackets
	ShortWallet
)

// Check is one discrete monitoring rule.
type Check interface {
	Name() string                                      // key in alerts.json
	Defaults() json.RawMessage                         // default params
	Init(env *chain.Env, params json.RawMessage) error // ErrSkip when a required input is missing
	Needs() []chain.Endpoint                           // endpoints it reads
	Run(ctx context.Context) []Finding
}

// Failer is implemented by a check that can fail as a whole for a round (an
// RPC it needs did not answer). The engine reads Err after Run: a failed round
// keeps the check's firing alerts as they are, instead of resolving them.
type Failer interface {
	Err() error
}

// EndpointProber is implemented by the check that decides which endpoints are
// down. The engine runs it before the others and, with
// suppress_when_endpoint_down, holds back the checks that need a down endpoint.
type EndpointProber interface {
	DownEndpoints() []chain.Endpoint
}

// ErrSkip means a check is on but lacks an input it needs; it is reported as
// skipped, not as an error.
var ErrSkip = errors.New("skipped")

// Skip builds an ErrSkip with a reason.
func Skip(reason string) error {
	return fmt.Errorf("%w: %s", ErrSkip, reason)
}

var (
	registryMu sync.Mutex
	registry   = map[string]func() Check{}
)

// Register adds a check factory. Called from each check file's init.
func Register(name string, factory func() Check) {
	registryMu.Lock()
	defer registryMu.Unlock()
	if _, dup := registry[name]; dup {
		panic("checks: duplicate check " + name)
	}
	registry[name] = factory
}

// Names lists the registered checks, sorted.
func Names() []string {
	registryMu.Lock()
	defer registryMu.Unlock()
	names := make([]string, 0, len(registry))
	for name := range registry {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// New builds a fresh instance of every registered check, sorted by name.
func New() []Check {
	names := Names()
	registryMu.Lock()
	defer registryMu.Unlock()
	out := make([]Check, 0, len(names))
	for _, name := range names {
		out = append(out, registry[name]())
	}
	return out
}

// DecodeParams merges a check's alerts.json entry over its defaults into dst.
// "enabled" belongs to the engine and is ignored; any other unknown key is an
// error, so a typo is caught at startup.
func DecodeParams(c Check, raw json.RawMessage, dst any) error {
	if err := json.Unmarshal(c.Defaults(), dst); err != nil {
		return fmt.Errorf("%s: bad defaults: %w", c.Name(), err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return fmt.Errorf("%s: params: %w", c.Name(), err)
	}
	delete(fields, "enabled")
	if len(fields) == 0 {
		return nil
	}
	merged, err := json.Marshal(fields)
	if err != nil {
		return fmt.Errorf("%s: params: %w", c.Name(), err)
	}
	dec := json.NewDecoder(bytes.NewReader(merged))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("%s: params: %w", c.Name(), err)
	}
	return nil
}

// base gives a check its name, defaults and env, and records a whole-round
// failure for the engine (Failer).
type base struct {
	name     string
	defaults string
	env      *chain.Env
	err      error
}

func (b *base) Name() string              { return b.name }
func (b *base) Defaults() json.RawMessage { return json.RawMessage(b.defaults) }
func (b *base) Err() error                { return b.err }

// fail records the round's failure and returns no findings.
func (b *base) fail(err error) []Finding {
	b.err = err
	return nil
}

// begin clears the previous round's failure.
func (b *base) begin() { b.err = nil }

// load reads the check's persisted data.
func (b *base) load(v any) error {
	_, err := b.env.Store.Load(b.name, v)
	return err
}

// save writes the check's persisted data.
func (b *base) save(v any) error {
	return b.env.Store.Save(b.name, v)
}
