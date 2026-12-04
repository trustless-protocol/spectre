package subscriber

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"relayer/services"

	rpchttp "github.com/cometbft/cometbft/rpc/client/http"
)

// txSearchPage is one tx_search answer: how many transactions the page holds, the
// total_count it reports, and the position in the result set of its first
// transaction. Two pages that cover the same positions return the same
// transactions. A page with rpcError set is answered with that JSON-RPC error
// instead.
type txSearchPage struct {
	txs, total, first int
	rpcError          string
}

// pageOf is the page a consistent node returns: full pages of 100, in order.
func pageOf(page, txs, total int) txSearchPage {
	return txSearchPage{txs: txs, total: total, first: (page - 1) * 100}
}

// pagedTxSearchNode answers `status` with head and `tx_search` from answer, which
// is asked for each page in turn. The transactions carry no IBC events: these
// tests are about which pages are read and what the cursor does, not about
// decoding. It records the page numbers requested.
type pagedTxSearchNode struct {
	deps cosmosDeps

	mu    sync.Mutex
	pages []int
}

func (n *pagedTxSearchNode) requested() []int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]int(nil), n.pages...)
}

func newPagedTxSearchNode(t *testing.T, head int64, answer func(query string, page int) txSearchPage) *pagedTxSearchNode {
	t.Helper()
	node := &pagedTxSearchNode{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Query string          `json:"query"`
				Page  json.RawMessage `json:"page"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		id := string(req.ID)
		switch req.Method {
		case "status":
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"sync_info":{"latest_block_height":"%d"}}}`, id, head)
		case "tx_search":
			page, err := strconv.Atoi(strings.Trim(string(req.Params.Page), `"`))
			if err != nil {
				_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32602,"message":"bad page %s"}}`, id, req.Params.Page)
				return
			}
			node.mu.Lock()
			node.pages = append(node.pages, page)
			node.mu.Unlock()
			a := answer(req.Params.Query, page)
			if a.rpcError != "" {
				_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32603,"message":"Internal error","data":%q}}`, id, a.rpcError)
				return
			}
			txs := make([]string, 0, a.txs)
			for i := 0; i < a.txs; i++ {
				txs = append(txs, fmt.Sprintf(`{"hash":"%064X","height":"5","index":%d,"tx_result":{"code":0,"events":[]},"tx":""}`, a.first+i+1, a.first+i))
			}
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"txs":[%s],"total_count":"%d"}}`, id, strings.Join(txs, ","), a.total)
		default:
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"unexpected method %s"}}`, id, req.Method)
		}
	}))
	t.Cleanup(server.Close)
	client, err := rpchttp.New(server.URL, "/websocket")
	if err != nil {
		t.Fatalf("create CometBFT client: %v", err)
	}
	node.deps = cosmosTestDeps("08-wasm-0", "eth-router-0")
	node.deps.Cosmos = services.CosmosEndpoint{Client: client}
	node.deps.Logger = log.New(io.Discard, "", 0)
	return node
}

// #617 L-8: an empty page ended the query as if the range had been read, even
// when total_count said results remained, and the caller then moved the recovery
// cursor past them.
func TestRecoverCosmosEventsForQuery_ReadsEveryResultTheNodeReports(t *testing.T) {
	run := func(t *testing.T, answer func(page int) txSearchPage) ([]int, error) {
		t.Helper()
		node := newPagedTxSearchNode(t, 1000, func(_ string, page int) txSearchPage { return answer(page) })
		_, err := recoverCosmosEventsForQuery(context.Background(), node.deps, services.NewBatchBuilder(),
			cometBFTSendPacketTxSearch, 100, 198, map[cosmosEventKey]struct{}{})
		return node.requested(), err
	}
	wantPages := func(t *testing.T, got []int, want ...int) {
		t.Helper()
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("requested pages %v, want %v", got, want)
		}
	}

	t.Run("an empty range is done after one page", func(t *testing.T) {
		pages, err := run(t, func(page int) txSearchPage { return pageOf(page, 0, 0) })
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		wantPages(t, pages, 1)
	})

	t.Run("two full pages are both read", func(t *testing.T) {
		pages, err := run(t, func(page int) txSearchPage {
			if page == 1 {
				return pageOf(page, 100, 150)
			}
			return pageOf(page, 50, 150)
		})
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		wantPages(t, pages, 1, 2)
	})

	// The proof of concept in the issue: 150 results reported, the second page
	// empty, 50 left unread.
	t.Run("an empty page before the reported total is an error", func(t *testing.T) {
		pages, err := run(t, func(page int) txSearchPage {
			if page == 1 {
				return pageOf(page, 100, 150)
			}
			return pageOf(page, 0, 150)
		})
		if err == nil || !strings.Contains(err.Error(), "100 of 150") {
			t.Fatalf("err = %v, want the unread results reported (100 of 150)", err)
		}
		wantPages(t, pages, 1, 2)
	})

	t.Run("an empty first page with a non-zero total is an error", func(t *testing.T) {
		_, err := run(t, func(page int) txSearchPage { return pageOf(page, 0, 7) })
		if err == nil || !strings.Contains(err.Error(), "0 of 7") {
			t.Fatalf("err = %v, want the unread results reported (0 of 7)", err)
		}
	})

	// Two nodes behind one address: the first page comes from a node that has
	// indexed 150 results, the rest from one that has only 120. Judged by the
	// second node's total alone, page 2 would look like the last.
	t.Run("a total that shrinks between pages does not end the query early", func(t *testing.T) {
		pages, err := run(t, func(page int) txSearchPage {
			switch page {
			case 1:
				return pageOf(page, 100, 150)
			case 2:
				return pageOf(page, 20, 120)
			default:
				return pageOf(page, 0, 120)
			}
		})
		if err == nil || !strings.Contains(err.Error(), "120 of 150") {
			t.Fatalf("err = %v, want the unread results reported (120 of 150)", err)
		}
		wantPages(t, pages, 1, 2, 3)
	})

	// The same two nodes as a stock CometBFT node answers: a page past its last
	// one is an RPC error, never an empty page (rpc/core validatePage). The node
	// with 120 results has two pages, so page 3 is refused.
	t.Run("a total that shrinks, then a page past the end refused", func(t *testing.T) {
		pages, err := run(t, func(page int) txSearchPage {
			switch page {
			case 1:
				return pageOf(page, 100, 150)
			case 2:
				return pageOf(page, 20, 120)
			default:
				return txSearchPage{rpcError: "page should be within [1, 2] range, given 3"}
			}
		})
		if err == nil || !strings.Contains(err.Error(), "page 3 failed") {
			t.Fatalf("err = %v, want the refused page reported (page 3 failed)", err)
		}
		wantPages(t, pages, 1, 2, 3)
	})

	t.Run("a node that caps the page size is read to the end", func(t *testing.T) {
		pages, err := run(t, func(page int) txSearchPage {
			return txSearchPage{txs: 30, total: 90, first: (page - 1) * 30}
		})
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		wantPages(t, pages, 1, 2, 3)
	})

	// A repeated result is not progress. Counting results instead of distinct
	// transactions would call both of the next two queries complete.
	t.Run("the same page served twice is an error", func(t *testing.T) {
		pages, err := run(t, func(int) txSearchPage { return txSearchPage{txs: 100, total: 150, first: 0} })
		if err == nil || !strings.Contains(err.Error(), "100 of 150") {
			t.Fatalf("err = %v, want the unread results reported (100 of 150)", err)
		}
		wantPages(t, pages, 1, 2)
	})

	// Page 1 from a node that no longer has the first 30 results (it returns
	// positions 30-129 and a total of 120), page 2 from one that has all 150
	// (positions 100-149). 150 results come back, but only 120 different ones.
	t.Run("pages that overlap are not counted twice", func(t *testing.T) {
		pages, err := run(t, func(page int) txSearchPage {
			switch page {
			case 1:
				return txSearchPage{txs: 100, total: 120, first: 30}
			case 2:
				return txSearchPage{txs: 50, total: 150, first: 100}
			default:
				return txSearchPage{txs: 0, total: 150}
			}
		})
		if err == nil || !strings.Contains(err.Error(), "120 of 150") {
			t.Fatalf("err = %v, want the unread results reported (120 of 150)", err)
		}
		wantPages(t, pages, 1, 2, 3)
	})
}

// The same failure seen from the cursor, which is what loses a packet: the pass
// must report the error and leave the cursor on the range it could not read.
func TestRecoverCosmosGapToLatest_KeepsTheCursorOnARangeNotFullyRead(t *testing.T) {
	node := newPagedTxSearchNode(t, 200, func(query string, page int) txSearchPage {
		if !strings.Contains(query, "send_packet") {
			return pageOf(page, 0, 0)
		}
		if page == 1 {
			return pageOf(page, 100, 150)
		}
		return pageOf(page, 0, 150)
	})

	var s Subscriber
	cursor := uint64(100)
	var quiet uint64
	_, err := s.recoverCosmosGapToLatest(context.Background(), node.deps, services.NewBatchBuilder(),
		&cursor, map[cosmosEventKey]struct{}{}, &quiet, &cosmosLiveHealth{}, &blockRate{})
	if err == nil || !strings.Contains(err.Error(), "100 of 150") {
		t.Fatalf("err = %v, want the unread results reported (100 of 150)", err)
	}
	if cursor != 100 {
		t.Fatalf("cursor = %d, want 100: it moved past a range with unread results", cursor)
	}

	// Once the node serves the whole range, the same pass reads it and moves on.
	healthy := newPagedTxSearchNode(t, 200, func(query string, page int) txSearchPage {
		if !strings.Contains(query, "send_packet") {
			return pageOf(page, 0, 0)
		}
		if page == 1 {
			return pageOf(page, 100, 150)
		}
		return pageOf(page, 50, 150)
	})
	if _, err := s.recoverCosmosGapToLatest(context.Background(), healthy.deps, services.NewBatchBuilder(),
		&cursor, map[cosmosEventKey]struct{}{}, &quiet, &cosmosLiveHealth{}, &blockRate{}); err != nil {
		t.Fatalf("recovery pass on a consistent node: %v", err)
	}
	if want := cosmosIndexedHeight(200) + 1; cursor != want {
		t.Fatalf("cursor = %d, want %d after a full read", cursor, want)
	}
}

// A pass must not wait on a node for longer than the page cap allows, whatever
// the node reports: the cap test in cosmos_test.go covers a total that never
// runs out, and this covers the new rule not adding a way to spin.
func TestRecoverCosmosEventsForQuery_AnEmptyPageNeverLoops(t *testing.T) {
	node := newPagedTxSearchNode(t, 1000, func(_ string, page int) txSearchPage { return pageOf(page, 0, 1_000_000) })
	done := make(chan error, 1)
	go func() {
		_, err := recoverCosmosEventsForQuery(context.Background(), node.deps, services.NewBatchBuilder(),
			cometBFTSendPacketTxSearch, 1, 10, map[cosmosEventKey]struct{}{})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("err = nil, want the unread results reported")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the query kept paging on empty pages")
	}
	if got := node.requested(); len(got) != 1 {
		t.Fatalf("requested pages %v, want one request", got)
	}
}
