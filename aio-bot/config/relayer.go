// Package config reads the two files the bot runs from: the relayer's own
// config.json (read-only, same format as relayer/config.json) and the bot's
// alerts.json, plus the env file that carries the notification secrets.
package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

// DefaultFetchTimeout is the per-call RPC timeout when the relayer config sets
// none; the relayer uses the same fallback (relayer/services/rpcctx.go).
const DefaultFetchTimeout = 15 * time.Second

// Relayer is the part of a relayer config.json the bot reads. The relayer's
// own struct lives in its package main and cannot be imported, so this one
// mirrors the JSON names; TestRelayerExampleConfigs loads the relayer's example
// files to catch a rename.
type Relayer struct {
	Path   string
	SHA256 string

	StatusAddress string
	AllowedPorts  []string

	TmRPCURL           string
	EthRPCURL          string
	EthWSURL           string
	BeaconURL          string
	ICS26Address       common.Address
	ICS26ClientID      string
	CosmosWasmClientID string
	SpectreClient      common.Address
	SignatureVerifier  common.Address // zero when the config does not name one
	FetchTimeout       time.Duration
	RouterDeployBlock  uint64

	// Ignored names the modules skipped because the bot watches L1 only.
	Ignored []string
}

type relayerFile struct {
	Modules       []relayerModule `json:"modules"`
	StatusAddress string          `json:"status_address"`
	AllowedPorts  []string        `json:"allowed_ports"`
}

type relayerModule struct {
	Name     string          `json:"name"`
	SrcChain string          `json:"src_chain"`
	DstChain string          `json:"dst_chain"`
	Config   json.RawMessage `json:"config"`
}

type cosmosToEthModule struct {
	TmRPCURL           string `json:"tm_rpc_url"`
	ICS26Address       string `json:"ics26_address"`
	ICS26ClientID      string `json:"ics26_client_id"`
	CosmosWasmClientID string `json:"cosmos_wasm_client_id"`
	EthRPCURL          string `json:"eth_rpc_url"`
	EthWSURL           string `json:"eth_ws_url"`
	SpectreClient      string `json:"spectre_client"`
	SignatureVerifier  string `json:"signature_verifier"`
	FetchTimeout       uint64 `json:"fetch_timeout"`
	RouterDeployBlock  uint64 `json:"router_deploy_block"`
}

type ethToCosmosModule struct {
	BeaconURL string `json:"eth_beacon_api_url"`
}

type direction int

const (
	dirIgnored direction = iota
	dirCosmosToEth
	dirEthToCosmos
)

var chainKinds = map[string]bool{"cosmos": true, "ethereum": true, "opstack": true, "arbitrum": true}

// classify mirrors the relayer's classifyModule (relayer/cmd/config.go): a
// module whose src_chain and dst_chain are both chain kinds is canonical, any
// other is legacy and dispatches on its name. L2 directions are ignored here.
func classify(m relayerModule) (dir direction, legacy bool, err error) {
	if chainKinds[m.SrcChain] && chainKinds[m.DstChain] {
		switch {
		case m.SrcChain == "cosmos" && m.DstChain == "ethereum":
			return dirCosmosToEth, false, nil
		case m.SrcChain == "ethereum" && m.DstChain == "cosmos":
			return dirEthToCosmos, false, nil
		default:
			return dirIgnored, false, nil
		}
	}
	switch m.Name {
	case "cosmos_to_eth":
		return dirCosmosToEth, true, nil
	case "eth_to_cosmos":
		return dirEthToCosmos, true, nil
	default:
		return dirIgnored, false, fmt.Errorf("module %q: unrecognized module (no src_chain/dst_chain chain kinds and no legacy name)", m.Name)
	}
}

// LoadRelayer reads and validates a relayer config file.
func LoadRelayer(path string) (*Relayer, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read relayer config: %w", err)
	}
	cfg, err := ParseRelayer(data)
	if err != nil {
		return nil, fmt.Errorf("relayer config %s: %w", path, err)
	}
	cfg.Path = path
	return cfg, nil
}

// ParseRelayer parses a relayer config. It needs exactly one cosmos -> ethereum
// module; the ethereum -> cosmos module only adds the beacon URL.
func ParseRelayer(data []byte) (*Relayer, error) {
	var f relayerFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	sum := sha256.Sum256(data)
	cfg := &Relayer{
		SHA256:        hex.EncodeToString(sum[:]),
		StatusAddress: strings.TrimSpace(f.StatusAddress),
		AllowedPorts:  f.AllowedPorts,
		FetchTimeout:  DefaultFetchTimeout,
	}

	var c2e *cosmosToEthModule
	var c2eLegacySrc string
	for _, m := range f.Modules {
		dir, legacy, err := classify(m)
		if err != nil {
			return nil, err
		}
		switch dir {
		case dirIgnored:
			cfg.Ignored = append(cfg.Ignored, m.Name)
		case dirCosmosToEth:
			if c2e != nil {
				return nil, fmt.Errorf("more than one cosmos -> ethereum module")
			}
			var one cosmosToEthModule
			if err := json.Unmarshal(m.Config, &one); err != nil {
				return nil, fmt.Errorf("module %q: %w", m.Name, err)
			}
			c2e = &one
			if legacy {
				c2eLegacySrc = m.SrcChain
			}
		case dirEthToCosmos:
			var one ethToCosmosModule
			if err := json.Unmarshal(m.Config, &one); err != nil {
				return nil, fmt.Errorf("module %q: %w", m.Name, err)
			}
			if cfg.BeaconURL != "" && one.BeaconURL != "" && one.BeaconURL != cfg.BeaconURL {
				return nil, fmt.Errorf("more than one ethereum -> cosmos module with different beacon URLs")
			}
			if one.BeaconURL != "" {
				cfg.BeaconURL = strings.TrimRight(one.BeaconURL, "/")
			}
		}
	}
	if c2e == nil {
		return nil, fmt.Errorf("no cosmos -> ethereum module: the bot watches L1 (Cosmos <-> Ethereum) only")
	}
	if c2e.ICS26ClientID == "" {
		// Legacy configs carried the router-side client id in src_chain.
		c2e.ICS26ClientID = c2eLegacySrc
	}

	required := map[string]string{
		"tm_rpc_url":            c2e.TmRPCURL,
		"eth_rpc_url":           c2e.EthRPCURL,
		"ics26_address":         c2e.ICS26Address,
		"ics26_client_id":       c2e.ICS26ClientID,
		"cosmos_wasm_client_id": c2e.CosmosWasmClientID,
		"spectre_client":        c2e.SpectreClient,
	}
	for _, key := range []string{"tm_rpc_url", "eth_rpc_url", "ics26_address", "ics26_client_id", "cosmos_wasm_client_id", "spectre_client"} {
		if strings.TrimSpace(required[key]) == "" {
			return nil, fmt.Errorf("cosmos -> ethereum module: %s is required", key)
		}
	}
	var err error
	if cfg.ICS26Address, err = hexAddress("ics26_address", c2e.ICS26Address); err != nil {
		return nil, err
	}
	if cfg.SpectreClient, err = hexAddress("spectre_client", c2e.SpectreClient); err != nil {
		return nil, err
	}
	if c2e.SignatureVerifier != "" {
		if cfg.SignatureVerifier, err = hexAddress("signature_verifier", c2e.SignatureVerifier); err != nil {
			return nil, err
		}
	}
	cfg.TmRPCURL = strings.TrimRight(c2e.TmRPCURL, "/")
	cfg.EthRPCURL = c2e.EthRPCURL
	cfg.EthWSURL = c2e.EthWSURL
	cfg.ICS26ClientID = c2e.ICS26ClientID
	cfg.CosmosWasmClientID = c2e.CosmosWasmClientID
	cfg.RouterDeployBlock = c2e.RouterDeployBlock
	if c2e.FetchTimeout != 0 {
		cfg.FetchTimeout = time.Duration(c2e.FetchTimeout) * time.Second
	}
	return cfg, nil
}

// PathLabel names the relay path in messages: the Cosmos-side client id and the
// router-side client id.
func (r *Relayer) PathLabel() string {
	return r.CosmosWasmClientID + " <-> " + r.ICS26ClientID
}

func hexAddress(field, value string) (common.Address, error) {
	if !common.IsHexAddress(value) {
		return common.Address{}, fmt.Errorf("%s: %q is not a hex address", field, value)
	}
	return common.HexToAddress(value), nil
}
