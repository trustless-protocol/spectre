package chain

import (
	"context"
	"errors"
	"fmt"

	"aio-bot/config"
)

// Names are the two chains of the relay path, as its light clients record
// them. The zero value means not read yet.
type Names struct {
	Cosmos string // the chain id SpectreClient tracks, e.g. "realionetwork_3300-6"
	ETH    string // the chain the 08-wasm client tracks, e.g. "Sepolia (11155111)"
}

// PathNames reads the two chains: the Cosmos chain id from SpectreClient and
// the ETH chain id from the 08-wasm client. Both reads are the round's shared
// sources, so after the checks ran this costs no RPC call.
func (e *Env) PathNames(ctx context.Context) (Names, error) {
	sp, err := e.Spectre(ctx)
	if err != nil {
		return Names{}, err
	}
	wasm, err := e.WasmClient(ctx)
	if err != nil {
		return Names{}, err
	}
	if sp.ClientState.ChainId == "" || wasm.State.ChainID == 0 {
		return Names{}, errors.New("a light client records no chain id")
	}
	return Names{Cosmos: sp.ClientState.ChainId, ETH: EthChainName(wasm.State.ChainID)}, nil
}

var ethChains = map[uint64]string{
	1:        "Ethereum",
	11155111: "Sepolia",
	17000:    "Holesky",
	560048:   "Hoodi",
}

// EthChainName is "Sepolia (11155111)"; a chain id it does not know is
// "ETH (3151908)".
func EthChainName(id uint64) string {
	if name, ok := ethChains[id]; ok {
		return fmt.Sprintf("%s (%d)", name, id)
	}
	return fmt.Sprintf("ETH (%d)", id)
}

// Label is what messages call the path: "realionetwork_3300-6 <-> Sepolia
// (11155111)", or the two client ids before the names are read.
func (n Names) Label(cfg *config.Relayer) string {
	if n.Cosmos == "" {
		return cfg.PathLabel()
	}
	return n.Cosmos + " <-> " + n.ETH
}

// Clients says on which chain each client id lives.
func (n Names) Clients(cfg *config.Relayer) string {
	cosmos, eth := "Cosmos", "ETH"
	if n.Cosmos != "" {
		cosmos, eth = n.Cosmos, n.ETH
	}
	return fmt.Sprintf("%s on %s, %s on %s", cfg.CosmosWasmClientID, cosmos, cfg.ICS26ClientID, eth)
}
