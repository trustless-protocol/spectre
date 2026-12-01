// This file owns the Cosmos live connection: one WebSocket client per subscription
// session, and the block-header check that tells a connection still delivering from
// one that has gone quiet while the chain moved on.
//
// Why a session needs its own connection. The subscriber used to resubscribe on the
// endpoint's shared client, and CometBFT's WebSocket client cannot be relied on to
// notice that its connection is gone (cometbft v0.38 rpc/jsonrpc/client/ws_client.go):
// it sends no pings and sets no read deadline by default; a read error that is not an
// unexpected close frame ends its read loop without reconnecting; its reconnect
// backoff doubles with no ceiling; and a subscribe request is only queued, never
// confirmed. Behind a load balancer there is a further case no transport check can
// see: the long-lived socket stays attached to one node while each HTTP query may
// reach another, so the socket can sit on a node that stopped advancing while TxSearch
// keeps finding packets on a healthy one. Re-sending subscribe requests down such a
// connection changes nothing; a new connection can.
package subscriber

import (
	"errors"
	"fmt"
	"log"
	"time"

	relayerclient "relayer/client"
	"relayer/services"

	rpchttp "github.com/cometbft/cometbft/rpc/client/http"
	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	commettypes "github.com/cometbft/cometbft/types"
)

// cosmosHeaderQuery subscribes to every new block header: an event per block
// whether or not the chain carries any IBC traffic, which is what lets the
// subscriber tell a quiet chain from a dead connection.
//
// It is the fifth subscription on the connection, which is exactly CometBFT's
// default max_subscriptions_per_client (5). A node configured below that rejects it.
const cosmosHeaderQuery = "tm.event = 'NewBlockHeader'"

// cosmosHeaderBuffer is the header subscription's channel depth. A dropped header
// costs nothing: only the highest height delivered matters.
const cosmosHeaderBuffer = 64

// cosmosLiveLagBlocks is how far the chain head may run ahead of the last header
// the live connection delivered before the connection is replaced. A header and
// the HTTP head are read at different moments, so a block or two of difference is
// normal; five is not.
const cosmosLiveLagBlocks uint64 = 5

// cosmosLiveCheckInterval is how often the subscriber reads the chain head to
// compare it with the headers the live connection delivered. It is a var so tests
// can shorten it.
var cosmosLiveCheckInterval = 10 * time.Second

// cosmosLiveGrace is how long the live connection may go without a header while
// behind the chain before it is replaced. It keeps a fast chain from replacing a
// connection over a few seconds of jitter. A var so tests can shorten it.
var cosmosLiveGrace = 20 * time.Second

// cosmosLivePace tracks whether one live connection keeps pace with the chain.
//
// The judgement compares heights, not time alone, because a Cosmos chain may not
// produce blocks while idle (create_empty_blocks = false): no header for an hour
// is healthy when the head has not moved either. Only a head that moved on while
// the connection delivered nothing counts against it.
//
// Owned by the subscribe goroutine; no lock.
type cosmosLivePace struct {
	// delivered is the highest header height this connection delivered, or the
	// chain head read when the connection opened if none has arrived yet. Zero
	// means no reference height is known yet.
	delivered uint64
	// confirmed is set by the first header: the subscription is known to work.
	confirmed bool
	// since is when delivered last moved, or when the connection opened.
	since time.Time
}

func newCosmosLivePace(openHead uint64, now time.Time) cosmosLivePace {
	return cosmosLivePace{delivered: openHead, since: now}
}

// recordHeader records a delivered header and reports whether it is the first on
// this connection.
func (p *cosmosLivePace) recordHeader(height uint64, now time.Time) (first bool) {
	first = !p.confirmed
	p.confirmed = true
	if height > p.delivered {
		p.delivered = height
		p.since = now
	}
	return first
}

// behind reports whether the chain head has run cosmosLiveLagBlocks or more past
// what this connection delivered, for cosmosLiveGrace or longer. It also returns
// the height the connection last delivered and how long ago, for the log line.
func (p *cosmosLivePace) behind(head uint64, now time.Time) (bool, uint64, time.Duration) {
	if p.delivered == 0 {
		// Nothing to measure against yet: take this head as the reference.
		p.delivered, p.since = head, now
		return false, 0, 0
	}
	silence := now.Sub(p.since)
	if head < p.delivered+cosmosLiveLagBlocks {
		return false, p.delivered, silence
	}
	return silence >= cosmosLiveGrace, p.delivered, silence
}

// headerHeight extracts the height from a NewBlockHeader event.
func headerHeight(e coretypes.ResultEvent) (uint64, bool) {
	data, ok := e.Data.(commettypes.EventDataNewBlockHeader)
	if !ok || data.Header.Height <= 0 {
		return 0, false
	}
	return uint64(data.Header.Height), true
}

// openCosmosLive dials and starts a new client for one subscription session. It
// is separate from the endpoint's shared client so that replacing a session opens
// a new TCP connection rather than resubscribing on the old one.
func openCosmosLive(cosmos services.CosmosEndpoint) (*rpchttp.HTTP, error) {
	if cosmos.RPCURL == "" {
		return nil, errors.New("the Cosmos endpoint has no RPC URL to open a live connection with")
	}
	c, err := relayerclient.DialCosmosRPC(cosmos.RPCURL, "/websocket", relayerclient.DefaultRPCTimeout)
	if err != nil {
		return nil, fmt.Errorf("dial: %w", err)
	}
	if err := c.Start(); err != nil {
		return nil, fmt.Errorf("start: %w", err)
	}
	return c, nil
}

// closeCosmosLive stops a session's client. Closing the connection is what drops
// the node's subscriptions for it, so there is no separate unsubscribe. Stop waits
// for the client's own goroutines; a client stuck in its reconnect backoff could
// hold that up, so the wait is bounded and the subscriber moves on regardless.
func closeCosmosLive(c *rpchttp.HTTP, logger *log.Logger) {
	done := make(chan error, 1)
	go func() { done <- c.Stop() }()
	select {
	case err := <-done:
		if err != nil {
			logger.Printf("WARN [SubscribeCosmos] closing the live connection: %v", err)
		}
	case <-time.After(subscriptionCleanupTimeout):
		logger.Printf("WARN [SubscribeCosmos] closing the live connection did not finish within %s; continuing",
			subscriptionCleanupTimeout)
	}
}
