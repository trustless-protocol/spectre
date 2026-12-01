package subscriber

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relayer/services"

	rpchttp "github.com/cometbft/cometbft/rpc/client/http"
	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	rpctypes "github.com/cometbft/cometbft/rpc/jsonrpc/types"
	commettypes "github.com/cometbft/cometbft/types"
	"github.com/gorilla/websocket"
)

func TestCosmosLivePace(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	grace := cosmosLiveGrace

	t.Run("a head that moved on without headers is behind once the grace has passed", func(t *testing.T) {
		p := newCosmosLivePace(100, t0)
		if behind, _, _ := p.behind(100+cosmosLiveLagBlocks, t0.Add(grace-time.Millisecond)); behind {
			t.Fatal("judged behind before the grace passed")
		}
		behind, delivered, silence := p.behind(100+cosmosLiveLagBlocks, t0.Add(grace))
		if !behind || delivered != 100 || silence != grace {
			t.Fatalf("got behind=%v delivered=%d silence=%s, want true 100 %s", behind, delivered, silence, grace)
		}
	})

	t.Run("a lag under the threshold is never behind", func(t *testing.T) {
		p := newCosmosLivePace(100, t0)
		if behind, _, _ := p.behind(100+cosmosLiveLagBlocks-1, t0.Add(24*time.Hour)); behind {
			t.Fatal("judged behind on a lag below cosmosLiveLagBlocks")
		}
	})

	t.Run("a chain that is not producing blocks never makes the connection behind", func(t *testing.T) {
		// create_empty_blocks = false: no header for a day is healthy when the head
		// has not moved either.
		p := newCosmosLivePace(100, t0)
		if behind, _, _ := p.behind(100, t0.Add(24*time.Hour)); behind {
			t.Fatal("judged an idle chain's connection behind")
		}
	})

	t.Run("headers that keep pace keep the connection", func(t *testing.T) {
		p := newCosmosLivePace(100, t0)
		if !p.recordHeader(104, t0.Add(10*time.Second)) {
			t.Fatal("the first header was not reported as first")
		}
		if p.recordHeader(105, t0.Add(15*time.Second)) {
			t.Fatal("a later header was reported as first")
		}
		if behind, _, _ := p.behind(107, t0.Add(time.Hour)); behind {
			t.Fatal("judged behind while within the lag of the last header")
		}
	})

	t.Run("a header below the reference does not reset the clock", func(t *testing.T) {
		// The socket's node trails the node HTTP reached: its headers are real but
		// old, and must not count as keeping pace.
		p := newCosmosLivePace(100, t0)
		p.recordHeader(98, t0.Add(5*time.Second))
		if behind, _, _ := p.behind(105, t0.Add(grace)); !behind {
			t.Fatal("an old header reset the clock")
		}
	})

	t.Run("an HTTP head behind the socket's headers is not the socket's fault", func(t *testing.T) {
		p := newCosmosLivePace(100, t0)
		p.recordHeader(110, t0)
		if behind, _, _ := p.behind(105, t0.Add(24*time.Hour)); behind {
			t.Fatal("judged the connection behind a head that is lower than its own headers")
		}
	})

	t.Run("an unknown reference takes the first head read", func(t *testing.T) {
		p := newCosmosLivePace(0, t0)
		if behind, _, _ := p.behind(500, t0.Add(time.Hour)); behind {
			t.Fatal("judged behind with no reference height")
		}
		if behind, delivered, _ := p.behind(500+cosmosLiveLagBlocks, t0.Add(time.Hour+grace)); !behind || delivered != 500 {
			t.Fatalf("got behind=%v delivered=%d, want true 500", behind, delivered)
		}
	})
}

func TestHeaderHeight(t *testing.T) {
	if h, ok := headerHeight(coretypes.ResultEvent{Data: commettypes.EventDataNewBlockHeader{
		Header: commettypes.Header{Height: 42},
	}}); !ok || h != 42 {
		t.Fatalf("got %d %v, want 42 true", h, ok)
	}
	if _, ok := headerHeight(coretypes.ResultEvent{Data: commettypes.EventDataTx{}}); ok {
		t.Fatal("accepted a tx event as a header")
	}
	if _, ok := headerHeight(coretypes.ResultEvent{Data: commettypes.EventDataNewBlockHeader{}}); ok {
		t.Fatal("accepted a header at height 0")
	}
}

func TestOpenCosmosLive_RequiresRPCURL(t *testing.T) {
	if _, err := openCosmosLive(services.CosmosEndpoint{}); err == nil {
		t.Fatal("opened a live connection without an RPC URL")
	}
}

// The tests below run SubscribeCosmos against fakeCosmosNode, a CometBFT stand-in
// serving status and tx_search over HTTP and subscriptions over /websocket. Each
// WebSocket connection follows the mode listed for its index; connections past the
// end of the list use the last mode.
const (
	modeSilent  = "silent"  // answers the subscribes, then sends nothing
	modeHeaders = "headers" // sends a header for the current head every 20ms
	modeClose   = "close"   // answers the subscribes, then closes with code 1000
)

func TestSubscribeCosmos_ReplacesAConnectionThatFallsBehind(t *testing.T) {
	shortenLiveChecks(t)
	node := newFakeCosmosNode(t, modeSilent, modeHeaders)
	node.advance(t)
	logs := runSubscribeCosmos(t, node)

	node.waitFor(t, "a second connection that delivers headers", func() bool {
		return node.connections() >= 2 && strings.Contains(logs.String(), "live connection confirmed")
	})
	if !strings.Contains(logs.String(), "live connection fell behind the chain") {
		t.Fatalf("the silent connection was not reported as behind; log:\n%s", logs.String())
	}
	if got := node.queries(1); len(got) != 5 {
		t.Fatalf("the new connection subscribed to %d queries, want 5: %v", len(got), got)
	}
}

func TestSubscribeCosmos_ReplacesAConnectionTheNodeClosed(t *testing.T) {
	// CometBFT's client does not reconnect after a normal close frame, so before
	// this change the subscriber kept waiting on a connection that no longer existed.
	shortenLiveChecks(t)
	node := newFakeCosmosNode(t, modeClose, modeHeaders)
	node.advance(t)
	logs := runSubscribeCosmos(t, node)

	node.waitFor(t, "a second connection that delivers headers", func() bool {
		return node.connections() >= 2 && strings.Contains(logs.String(), "live connection confirmed")
	})
}

func TestSubscribeCosmos_KeepsAConnectionThatKeepsPace(t *testing.T) {
	shortenLiveChecks(t)
	node := newFakeCosmosNode(t, modeHeaders)
	node.advance(t)
	logs := runSubscribeCosmos(t, node)

	time.Sleep(10 * cosmosLiveGrace)
	if n := node.connections(); n != 1 {
		t.Fatalf("opened %d connections, want 1; log:\n%s", n, logs.String())
	}
	if !strings.Contains(logs.String(), "live connection confirmed") {
		t.Fatalf("no header confirmed the connection; log:\n%s", logs.String())
	}
	got := node.queries(0)
	want := map[string]bool{
		COMETBFT_SEND_PACKET_EVENT: true, COMETBFT_WRITE_ACK_PACKET_EVENT: true, COMETBFT_TIMEOUT_PACKET_EVENT: true,
		COMETBFT_ACK_PACKET_EVENT: true, cosmosHeaderQuery: true,
	}
	if len(got) != len(want) {
		t.Fatalf("subscribed to %v, want the four packet queries and the header query", got)
	}
	for _, q := range got {
		if !want[q] {
			t.Fatalf("unexpected subscription %q", q)
		}
	}
}

func TestSubscribeCosmos_KeepsTheConnectionWhileTheChainIsIdle(t *testing.T) {
	// No blocks, no headers: nothing is wrong, and replacing the connection every
	// grace period would be churn on a chain built with create_empty_blocks = false.
	shortenLiveChecks(t)
	node := newFakeCosmosNode(t, modeSilent)
	logs := runSubscribeCosmos(t, node)

	time.Sleep(10 * cosmosLiveGrace)
	if n := node.connections(); n != 1 {
		t.Fatalf("opened %d connections on an idle chain, want 1; log:\n%s", n, logs.String())
	}
}

// shortenLiveChecks makes the pace check run in milliseconds. The subscriber's
// goroutine is stopped before the values are restored (see runSubscribeCosmos), so
// they are never written while it reads them.
func shortenLiveChecks(t *testing.T) {
	t.Helper()
	interval, grace := cosmosLiveCheckInterval, cosmosLiveGrace
	cosmosLiveCheckInterval, cosmosLiveGrace = 50*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { cosmosLiveCheckInterval, cosmosLiveGrace = interval, grace })
}

// runSubscribeCosmos starts SubscribeCosmos against the node and stops it, waiting
// for it to return, when the test ends.
func runSubscribeCosmos(t *testing.T, node *fakeCosmosNode) *syncBuffer {
	t.Helper()
	shared, err := rpchttp.New(node.server.URL, "/websocket")
	if err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		NewSubscriber().SubscribeCosmos(ctx,
			services.CosmosEndpoint{Client: shared, RPCURL: node.server.URL},
			services.EVMEndpoint{}, services.ClientIDs{}, log.New(logs, "", 0), nil)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Error("SubscribeCosmos did not return after cancellation")
		}
	})
	return logs
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type fakeCosmosNode struct {
	server *httptest.Server
	modes  []string
	head   atomic.Int64
	stop   chan struct{}

	mu   sync.Mutex
	subs [][]string // subscribe queries received, per connection
}

func newFakeCosmosNode(t *testing.T, modes ...string) *fakeCosmosNode {
	t.Helper()
	n := &fakeCosmosNode{modes: modes, stop: make(chan struct{})}
	n.head.Store(1000)
	mux := http.NewServeMux()
	mux.HandleFunc("/websocket", n.serveWebsocket)
	mux.HandleFunc("/", n.serveHTTP)
	n.server = httptest.NewServer(mux)
	t.Cleanup(func() {
		close(n.stop)
		n.server.CloseClientConnections()
		n.server.Close()
	})
	return n
}

// advance makes the chain produce a block every 20ms until the test ends.
func (n *fakeCosmosNode) advance(t *testing.T) {
	t.Helper()
	go func() {
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-n.stop:
				return
			case <-tick.C:
				n.head.Add(1)
			}
		}
	}()
}

func (n *fakeCosmosNode) connections() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.subs)
}

func (n *fakeCosmosNode) queries(conn int) []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if conn >= len(n.subs) {
		return nil
	}
	return append([]string(nil), n.subs[conn]...)
}

func (n *fakeCosmosNode) waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s (connections=%d)", what, n.connections())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (n *fakeCosmosNode) serveHTTP(w http.ResponseWriter, r *http.Request) {
	var req rpctypes.RPCRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var result any
	switch req.Method {
	case "status":
		result = &coretypes.ResultStatus{SyncInfo: coretypes.SyncInfo{LatestBlockHeight: n.head.Load()}}
	case "tx_search":
		result = &coretypes.ResultTxSearch{Txs: []*coretypes.ResultTx{}, TotalCount: 0}
	default:
		_ = json.NewEncoder(w).Encode(rpctypes.RPCMethodNotFoundError(req.ID))
		return
	}
	_ = json.NewEncoder(w).Encode(rpctypes.NewRPCSuccessResponse(req.ID, result))
}

func (n *fakeCosmosNode) serveWebsocket(w http.ResponseWriter, r *http.Request) {
	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()

	n.mu.Lock()
	index := len(n.subs)
	n.subs = append(n.subs, nil)
	n.mu.Unlock()
	mode := n.modes[min(index, len(n.modes)-1)]

	var writeMu sync.Mutex
	write := func(v any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return conn.WriteJSON(v)
	}
	closed := make(chan struct{})
	defer close(closed)

	for {
		var req rpctypes.RPCRequest
		if err := conn.ReadJSON(&req); err != nil {
			return
		}
		if req.Method != "subscribe" {
			_ = write(rpctypes.NewRPCSuccessResponse(req.ID, struct{}{}))
			continue
		}
		var params struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(req.Params, &params)
		n.mu.Lock()
		n.subs[index] = append(n.subs[index], params.Query)
		count := len(n.subs[index])
		n.mu.Unlock()
		if err := write(rpctypes.NewRPCSuccessResponse(req.ID, struct{}{})); err != nil {
			return
		}

		if params.Query == cosmosHeaderQuery && mode == modeHeaders {
			go n.sendHeaders(req.ID, write, closed)
		}
		if mode == modeClose && count == 5 {
			writeMu.Lock()
			_ = conn.WriteMessage(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseNormalClosure, "node closing"))
			writeMu.Unlock()
			return
		}
	}
}

// sendHeaders sends the current head as a NewBlockHeader event every 20ms, tagged
// with the subscribe request's ID as a CometBFT v0.38 node does.
func (n *fakeCosmosNode) sendHeaders(id any, write func(any) error, closed <-chan struct{}) {
	rpcID, ok := id.(rpctypes.JSONRPCIntID)
	if !ok {
		return
	}
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-closed:
			return
		case <-n.stop:
			return
		case <-tick.C:
			event := &coretypes.ResultEvent{
				Query:  cosmosHeaderQuery,
				Data:   commettypes.EventDataNewBlockHeader{Header: commettypes.Header{Height: n.head.Load()}},
				Events: map[string][]string{"tm.event": {"NewBlockHeader"}},
			}
			if err := write(rpctypes.NewRPCSuccessResponse(rpcID, event)); err != nil {
				return
			}
		}
	}
}
