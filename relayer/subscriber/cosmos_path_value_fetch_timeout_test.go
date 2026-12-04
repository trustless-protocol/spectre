package subscriber

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"relayer/services"

	rpchttp "github.com/cometbft/cometbft/rpc/client/http"
	channeltypesv2 "github.com/cosmos/ibc-go/v10/modules/core/04-channel/v2/types"
)

// #598 item 7: the Cosmos receipt, commitment and acknowledgement checks are the
// twins of services.HasEthIBCPathValue, which honours the endpoint's fetch
// timeout. Against a node that never answers, each must fail at that timeout,
// not at the subscriber's fixed 15s.
func TestCosmosPathValueChecksHonourTheEndpointFetchTimeout(t *testing.T) {
	const fetchTimeout = 150 * time.Millisecond
	stalledCosmos := func(t *testing.T) services.CosmosEndpoint {
		t.Helper()
		release := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
		t.Cleanup(server.Close)
		t.Cleanup(func() { close(release) })
		client, err := rpchttp.New(server.URL, "/websocket")
		if err != nil {
			t.Fatal(err)
		}
		return services.CosmosEndpoint{Client: client, FetchTimeout: fetchTimeout}
	}
	packet := channeltypesv2.Packet{SourceClient: "08-wasm-0", DestinationClient: "07-tendermint-0", Sequence: 1}

	for name, check := range map[string]func(context.Context, services.CosmosEndpoint) (bool, error){
		"receipt": func(ctx context.Context, e services.CosmosEndpoint) (bool, error) {
			return HasCosmosPacketReceipt(ctx, e, packet)
		},
		"commitment": func(ctx context.Context, e services.CosmosEndpoint) (bool, error) {
			return HasPendingCosmosPacketCommitment(ctx, e, packet)
		},
		"acknowledgement": func(ctx context.Context, e services.CosmosEndpoint) (bool, error) {
			return HasCosmosPacketAcknowledgement(ctx, e, packet)
		},
	} {
		t.Run(name, func(t *testing.T) {
			endpoint := stalledCosmos(t)
			start := time.Now()
			done := make(chan error, 1)
			go func() {
				_, err := check(context.Background(), endpoint)
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("a query against a node that never answers succeeded")
				}
				if took := time.Since(start); took < fetchTimeout {
					t.Fatalf("returned after %s, before the configured timeout %s: %v", took, fetchTimeout, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("still waiting after 5s: the query ignored the configured timeout %s", fetchTimeout)
			}
		})
	}
}
