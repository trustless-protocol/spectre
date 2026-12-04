package cosmos

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"relayer/chain"
	"relayer/services"

	rpchttp "github.com/cometbft/cometbft/rpc/client/http"
)

// #598 item 7, the ETH->Cosmos half: the Cosmos destination made its own short
// reads with a literal 15s, so after the relayer/services reads began to honour
// fetch_timeout this direction would have been the one that still ignored it.
// Each test reaches the read against a node that never answers, with a short
// configured timeout: honoured, the call fails in about that long.

const destFetchTimeout = 150 * time.Millisecond

func stalledCosmosEndpoint(t *testing.T) services.CosmosEndpoint {
	t.Helper()
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	client, err := rpchttp.New(server.URL, "/websocket")
	if err != nil {
		t.Fatal(err)
	}
	return services.CosmosEndpoint{Client: client, FetchTimeout: destFetchTimeout}
}

func requireBoundedByFetchTimeout(t *testing.T, read func(ctx context.Context) error) {
	t.Helper()
	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- read(context.Background()) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a read against a node that never answers succeeded")
		}
		if took := time.Since(start); took < destFetchTimeout {
			t.Fatalf("returned after %s, before the configured timeout %s: %v", took, destFetchTimeout, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("still waiting after 5s: the read ignored the configured timeout %s", destFetchTimeout)
	}
}

func TestDestinationReadsHonourTheEndpointFetchTimeout(t *testing.T) {
	newDest := func(t *testing.T) *Destination {
		return NewDestination(services.NewWorker(&signingTestTxHandler{}, nil), stalledCosmosEndpoint(t), "08-wasm-8")
	}
	update := func(t *testing.T) chain.ClientUpdate {
		return chain.ClientUpdate{Height: 11581694, Payloads: [][]byte{mustBeaconHeader(t, "11009952")}}
	}
	packets := func(t *testing.T) []chain.RelayPacket {
		return []chain.RelayPacket{{Type: chain.SendPacket, Sequence: 7, Height: 11581694, Packet: mustMarshalCosmosPacket(t)}}
	}

	t.Run("ClientActive", func(t *testing.T) {
		d := newDest(t)
		requireBoundedByFetchTimeout(t, func(ctx context.Context) error {
			_, _, err := d.ClientActive(ctx)
			return err
		})
	})
	t.Run("ClientExpiresAt", func(t *testing.T) {
		d := newDest(t)
		requireBoundedByFetchTimeout(t, func(ctx context.Context) error {
			_, _, err := d.ClientExpiresAt(ctx, "")
			return err
		})
	})
	t.Run("UpdateClient", func(t *testing.T) {
		d := newDest(t)
		requireBoundedByFetchTimeout(t, func(ctx context.Context) error {
			return d.UpdateClient(ctx, "", update(t))
		})
	})
	t.Run("RelayPackets", func(t *testing.T) {
		d := newDest(t)
		requireBoundedByFetchTimeout(t, func(ctx context.Context) error {
			_, err := d.RelayPackets(ctx, packets(t))
			return err
		})
	})
	t.Run("RelayWithUpdate", func(t *testing.T) {
		d := newDest(t)
		requireBoundedByFetchTimeout(t, func(ctx context.Context) error {
			return d.RelayWithUpdate(ctx, "08-wasm-8", update(t), packets(t))
		})
	})
}
