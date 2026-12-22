package chain

import (
	"testing"

	"aio-bot/config"
)

func TestNames(t *testing.T) {
	cfg := &config.Relayer{CosmosWasmClientID: "08-wasm-17", ICS26ClientID: "realio-testnet-2"}
	var none Names
	if got := none.Label(cfg); got != "08-wasm-17 <-> realio-testnet-2" {
		t.Errorf("label before the names are read = %q", got)
	}
	if got := none.Clients(cfg); got != "08-wasm-17 on Cosmos, realio-testnet-2 on ETH" {
		t.Errorf("clients before the names are read = %q", got)
	}
	n := Names{Cosmos: "realionetwork_3300-6", ETH: EthChainName(11155111)}
	if got := n.Label(cfg); got != "realionetwork_3300-6 <-> Sepolia (11155111)" {
		t.Errorf("label = %q", got)
	}
	if got := n.Clients(cfg); got != "08-wasm-17 on realionetwork_3300-6, realio-testnet-2 on Sepolia (11155111)" {
		t.Errorf("clients = %q", got)
	}
	for id, want := range map[uint64]string{1: "Ethereum (1)", 560048: "Hoodi (560048)", 3151908: "ETH (3151908)"} {
		if got := EthChainName(id); got != want {
			t.Errorf("EthChainName(%d) = %q, want %q", id, got, want)
		}
	}
}
