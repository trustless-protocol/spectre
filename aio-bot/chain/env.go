// Package chain is everything a check reads: the ETH, Cosmos and beacon
// clients, the contract addresses resolved from the router, and the sources
// several checks share (open packets, bridged tokens). A shared source is
// computed at most once per round, whichever check asks first.
package chain

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"aio-bot/config"

	rpchttp "github.com/cometbft/cometbft/rpc/client/http"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
)

// Endpoint names one URL of the relayer config. The names are the config keys.
type Endpoint string

const (
	EthRPC    Endpoint = "eth_rpc_url"
	EthWS     Endpoint = "eth_ws_url"
	Beacon    Endpoint = "eth_beacon_api_url"
	CosmosRPC Endpoint = "tm_rpc_url"
)

// ethConfirmations is how far behind the head the log scans stop, so a short
// reorg does not hand a check a log that disappears.
const ethConfirmations = 2

// Store keeps a check's (or a shared source's) data across rounds and restarts.
// The engine backs it with the state file.
type Store interface {
	Load(key string, v any) (bool, error)
	Save(key string, v any) error
}

// Env is what every check reads. Its clients are safe for concurrent use; the
// shared sources serialize their own work.
type Env struct {
	Cfg    *config.Relayer
	Wallet config.RelayerAddrs
	ETH    *ethclient.Client
	Cosmos *rpchttp.HTTP
	Beacon *BeaconClient // nil when the config has no beacon URL
	Store  Store
	Now    func() time.Time

	round atomic.Uint64

	contracts    memo[Contracts]
	spectre      memo[SpectreState]
	wasm         memo[WasmClient]
	cosmosStatus memo[CosmosStatus]
	packets      memo[[]Packet]
	tokens       memo[[]Token]

	packetMu sync.Mutex // guards the packet tracker's persisted state
	tokenMu  sync.Mutex // guards the token tracker's persisted state

	blockTimes blockTimeCache

	prefixMu sync.Mutex
	prefix   string // the Cosmos bech32 account prefix, once read
}

// NewEnv dials nothing: the HTTP clients connect on first use.
func NewEnv(cfg *config.Relayer, wallet config.RelayerAddrs, store Store) (*Env, error) {
	eth, err := ethclient.Dial(cfg.EthRPCURL)
	if err != nil {
		return nil, fmt.Errorf("eth client %s: %w", cfg.EthRPCURL, err)
	}
	cosmos, err := rpchttp.New(cfg.TmRPCURL, "/websocket")
	if err != nil {
		return nil, fmt.Errorf("cosmos client %s: %w", cfg.TmRPCURL, err)
	}
	env := &Env{
		Cfg:    cfg,
		Wallet: wallet,
		ETH:    eth,
		Cosmos: cosmos,
		Store:  store,
		Now:    time.Now,
	}
	if cfg.BeaconURL != "" {
		env.Beacon = &BeaconClient{URL: cfg.BeaconURL, HTTP: &http.Client{}}
	}
	return env, nil
}

// Close releases the ETH client.
func (e *Env) Close() {
	if e.ETH != nil {
		e.ETH.Close()
	}
}

// BeginRound starts a new round: shared sources are recomputed on next use.
func (e *Env) BeginRound() uint64 {
	return e.round.Add(1)
}

// Round is the current round number.
func (e *Env) Round() uint64 {
	return e.round.Load()
}

// Ctx bounds one RPC call by the config's fetch timeout.
func (e *Env) Ctx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, e.Cfg.FetchTimeout)
}

// WalletETH is the relayer's ETH address, or false when alerts.json sets none.
func (e *Env) WalletETH() (common.Address, bool) {
	if e.Wallet.EthAddress == "" {
		return common.Address{}, false
	}
	return common.HexToAddress(e.Wallet.EthAddress), true
}

// memo caches one value per round. The first caller computes it while later
// callers wait, so a shared source costs one set of RPC calls per round.
type memo[T any] struct {
	mu    sync.Mutex
	round uint64
	done  bool
	val   T
	err   error
}

func (m *memo[T]) get(round uint64, compute func() (T, error)) (T, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.done && m.round == round {
		return m.val, m.err
	}
	m.val, m.err = compute()
	m.round, m.done = round, true
	return m.val, m.err
}

// blockTimeCache keeps recent ETH block times; block times never change once
// a block is past the confirmation depth.
type blockTimeCache struct {
	mu    sync.Mutex
	times map[uint64]time.Time
}

func (c *blockTimeCache) get(n uint64) (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.times[n]
	return t, ok
}

func (c *blockTimeCache) put(n uint64, t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.times == nil || len(c.times) > 4096 {
		c.times = make(map[uint64]time.Time)
	}
	c.times[n] = t
}
