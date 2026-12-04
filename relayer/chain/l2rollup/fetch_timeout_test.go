package l2rollup

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"relayer/chain"
	"relayer/services"

	rpchttp "github.com/cometbft/cometbft/rpc/client/http"
	channeltypesv2 "github.com/cosmos/ibc-go/v10/modules/core/04-channel/v2/types"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
)

// #598 item 7, the L2->Cosmos leg: its Cosmos reads are the twins of the
// ETH->Cosmos destination's, and its L2 head and commitment reads the twins of
// the ETH source's. Each must fail at the configured fetch timeout against a
// node that never answers, not at the 15s default.

const l2FetchTimeout = 150 * time.Millisecond

func stalledServer(t *testing.T) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	return server
}

func requireFailsAtL2FetchTimeout(t *testing.T, read func(ctx context.Context) error) {
	t.Helper()
	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- read(context.Background()) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a read against a node that never answers succeeded")
		}
		if took := time.Since(start); took < l2FetchTimeout {
			t.Fatalf("returned after %s, before the configured timeout %s: %v", took, l2FetchTimeout, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("still waiting after 5s: the read ignored the configured timeout %s", l2FetchTimeout)
	}
}

func TestDestinationReadsHonourTheEndpointFetchTimeout(t *testing.T) {
	newDest := func(t *testing.T) *Destination {
		client, err := rpchttp.New(stalledServer(t).URL, "/websocket")
		if err != nil {
			t.Fatal(err)
		}
		endpoint := services.CosmosEndpoint{Client: client, FetchTimeout: l2FetchTimeout}
		return NewDestination(services.NewWorker(nil, nil), endpoint, "08-wasm-1")
	}

	t.Run("ClientActive", func(t *testing.T) {
		d := newDest(t)
		requireFailsAtL2FetchTimeout(t, func(ctx context.Context) error {
			_, _, err := d.ClientActive(ctx)
			return err
		})
	})
	t.Run("proof height", func(t *testing.T) {
		d := newDest(t)
		requireFailsAtL2FetchTimeout(t, func(ctx context.Context) error {
			_, err := d.proofHeight(ctx)
			return err
		})
	})
}

func TestSourceReadsHonourTheFetchTimeout(t *testing.T) {
	newSource := func(t *testing.T) *Source {
		client, err := ethclient.Dial(stalledServer(t).URL)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(client.Close)
		return NewSource(chain.ChainType("opstack"), client, Unsafe, "07-tendermint-0", "08-wasm-0", "op-sepolia",
			ethcommon.HexToAddress("0x1"), nil, true).WithFetchTimeout(l2FetchTimeout)
	}

	t.Run("head", func(t *testing.T) {
		s := newSource(t)
		requireFailsAtL2FetchTimeout(t, func(ctx context.Context) error {
			_, err := s.LatestHeight(ctx)
			return err
		})
	})
	t.Run("router commitment", func(t *testing.T) {
		s := newSource(t)
		packet, err := (&channeltypesv2.Packet{SourceClient: "07-tendermint-0", DestinationClient: "08-wasm-0", Sequence: 1}).Marshal()
		if err != nil {
			t.Fatal(err)
		}
		requireFailsAtL2FetchTimeout(t, func(ctx context.Context) error {
			_, err := s.HasPacketCommitment(ctx, packet)
			return err
		})
	})
}
