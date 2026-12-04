package services

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	relayerclient "relayer/client"

	rpchttp "github.com/cometbft/cometbft/rpc/client/http"
	channeltypesv2 "github.com/cosmos/ibc-go/v10/modules/core/04-channel/v2/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
)

// #598 item 7: these reads were bounded by a hard-coded 15s, so an operator who
// raised fetch_timeout for a slow node still lost them at 15s. The tests below
// use a node that never answers and a short configured timeout: a read that
// honours the configured value returns in about that long, and one that does not
// is still waiting when the test gives up.

// configuredFetchTimeout is far below the default, so the two cannot be confused.
const configuredFetchTimeout = 150 * time.Millisecond

// fetchTimeoutTestBound is how long a read may take before the test decides it
// ignored the configured timeout. Well above configuredFetchTimeout for a loaded
// machine, well below defaultFetchTimeout.
const fetchTimeoutTestBound = 5 * time.Second

// stalledNode accepts every request and never answers it.
func stalledNode(t *testing.T) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	return server
}

func stalledEVMEndpoint(t *testing.T, fetchTimeout time.Duration) EVMEndpoint {
	t.Helper()
	client, err := ethclient.Dial(stalledNode(t).URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	return EVMEndpoint{
		Client:       client,
		FetchTimeout: fetchTimeout,
		Contracts: EVMContracts{
			Router:        common.HexToAddress("0x1"),
			SpectreClient: common.HexToAddress("0x2"),
		},
	}
}

func stalledCosmosEndpoint(t *testing.T, fetchTimeout time.Duration) CosmosEndpoint {
	t.Helper()
	client, err := rpchttp.New(stalledNode(t).URL, "/websocket")
	if err != nil {
		t.Fatal(err)
	}
	return CosmosEndpoint{Client: client, FetchTimeout: fetchTimeout}
}

// requireBoundedByFetchTimeout runs read against a stalled node and requires it to
// fail once the configured timeout has passed, not the default.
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
		if took := time.Since(start); took < configuredFetchTimeout {
			t.Fatalf("returned after %s, before the configured timeout %s: %v", took, configuredFetchTimeout, err)
		}
	case <-time.After(fetchTimeoutTestBound):
		t.Fatalf("still waiting after %s: the read ignored the configured timeout %s",
			fetchTimeoutTestBound, configuredFetchTimeout)
	}
}

func TestEndpointFetchTimeoutBoundsShortReads(t *testing.T) {
	t.Run("HasEthIBCPathValue", func(t *testing.T) {
		evm := stalledEVMEndpoint(t, configuredFetchTimeout)
		requireBoundedByFetchTimeout(t, func(ctx context.Context) error {
			_, err := HasEthIBCPathValue(ctx, evm, []byte("path"))
			return err
		})
	})
	t.Run("HasEthPacketReceipt", func(t *testing.T) {
		evm := stalledEVMEndpoint(t, configuredFetchTimeout)
		requireBoundedByFetchTimeout(t, func(ctx context.Context) error {
			_, err := HasEthPacketReceipt(ctx, evm, channeltypesv2.Packet{DestinationClient: "client-0", Sequence: 1})
			return err
		})
	})
	t.Run("RouterPaused", func(t *testing.T) {
		evm := stalledEVMEndpoint(t, configuredFetchTimeout)
		requireBoundedByFetchTimeout(t, func(ctx context.Context) error {
			_, err := RouterPaused(ctx, evm)
			return err
		})
	})
	t.Run("CosmosClientStatus", func(t *testing.T) {
		evm := stalledEVMEndpoint(t, configuredFetchTimeout)
		requireBoundedByFetchTimeout(t, func(ctx context.Context) error {
			_, err := CosmosClientStatus(ctx, evm, "client-0")
			return err
		})
	})
	t.Run("CosmosClientExpiry", func(t *testing.T) {
		evm := stalledEVMEndpoint(t, configuredFetchTimeout)
		requireBoundedByFetchTimeout(t, func(ctx context.Context) error {
			_, _, err := CosmosClientExpiry(ctx, CosmosEndpoint{}, evm)
			return err
		})
	})
	t.Run("pinned snapshot read", func(t *testing.T) {
		evm := stalledEVMEndpoint(t, configuredFetchTimeout)
		requireBoundedByFetchTimeout(t, func(ctx context.Context) error {
			_, _, err := fetchPinnedSnapshotTime(ctx, evm)
			return err
		})
	})
	t.Run("destination head read", func(t *testing.T) {
		evm := stalledEVMEndpoint(t, configuredFetchTimeout)
		requireBoundedByFetchTimeout(t, func(ctx context.Context) error {
			_, err := readDestinationHead(ctx, evm)
			return err
		})
	})
	t.Run("WaitForCosmosCatchUp", func(t *testing.T) {
		cosmos := stalledCosmosEndpoint(t, configuredFetchTimeout)
		requireBoundedByFetchTimeout(t, func(ctx context.Context) error {
			return (&Worker{}).WaitForCosmosCatchUp(ctx, cosmos, &relayerclient.EthereumClientState{}, 0)
		})
	})
	t.Run("BuildEthClientUpdateHeaders", func(t *testing.T) {
		cosmos := stalledCosmosEndpoint(t, configuredFetchTimeout)
		requireBoundedByFetchTimeout(t, func(ctx context.Context) error {
			// The beacon URL only has to be set: the client-state read comes first.
			_, err := (&Worker{}).BuildEthClientUpdateHeaders(ctx, cosmos, EVMEndpoint{BeaconAPIURL: "http://127.0.0.1:1"}, "08-wasm-0")
			return err
		})
	})
}

// The timeout scans are Services methods and take the budget from the config the
// Services was built with, like the adapter_api.go reads beside them.
func TestServicesFetchTimeoutBoundsTheTimeoutScan(t *testing.T) {
	cfg := DefaultConfig()
	cfg.FetchTimeout = configuredFetchTimeout
	packet := channeltypesv2.Packet{
		SourceClient:      "07-tendermint-0",
		DestinationClient: "client-0",
		Sequence:          1,
		TimeoutTimestamp:  1,
		// A port the relayer serves: the scan drops a packet from any other port
		// before it reads anything.
		Payloads: []channeltypesv2.Payload{{SourcePort: "transfer", DestinationPort: "transfer"}},
	}

	t.Run("non-membership proof", func(t *testing.T) {
		svc := New(nil, nil, cfg)
		// No budget on the endpoint: this read must not depend on it.
		evm := stalledEVMEndpoint(t, 0)
		requireBoundedByFetchTimeout(t, func(ctx context.Context) error {
			_, err := svc.buildCosmosTimeoutMsg(ctx, evm, packet, &relayerclient.EthereumClientState{})
			return err
		})
	})

	t.Run("destination header", func(t *testing.T) {
		svc := New(nil, nil, cfg)
		svc.TrackCosmosPending(packet, 100)
		evm := stalledEVMEndpoint(t, 0)
		start := time.Now()
		done := make(chan struct{})
		go func() {
			defer close(done)
			svc.scanForCosmosTimeouts(context.Background(), CosmosEndpoint{}, evm, "08-wasm-0")
		}()
		select {
		case <-done:
			if took := time.Since(start); took < configuredFetchTimeout {
				t.Fatalf("the scan returned after %s without waiting for the header read", took)
			}
		case <-time.After(fetchTimeoutTestBound):
			t.Fatalf("the scan is still waiting after %s: its header read ignored the configured timeout %s",
				fetchTimeoutTestBound, configuredFetchTimeout)
		}
	})
}

func TestFetchCtx(t *testing.T) {
	deadlineIn := func(t *testing.T, timeout time.Duration) time.Duration {
		t.Helper()
		ctx, cancel := fetchCtx(context.Background(), timeout)
		defer cancel()
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Fatal("fetchCtx returned a context with no deadline")
		}
		return time.Until(deadline)
	}
	near := func(got, want time.Duration) bool { return got > want-2*time.Second && got <= want }

	// A value above the default is what the issue is about: it must not be capped.
	if got := deadlineIn(t, 90*time.Second); !near(got, 90*time.Second) {
		t.Fatalf("deadline in %s for a 90s fetch timeout", got)
	}
	if got := deadlineIn(t, 3*time.Second); !near(got, 3*time.Second) {
		t.Fatalf("deadline in %s for a 3s fetch timeout", got)
	}
	for _, unset := range []time.Duration{0, -time.Second} {
		if got := deadlineIn(t, unset); !near(got, defaultFetchTimeout) {
			t.Fatalf("deadline in %s for fetch timeout %s, want the default %s", got, unset, defaultFetchTimeout)
		}
	}
}

// The structural half. Every site fixed here had the same shape -- the default
// passed where the configured value belonged -- and a behavioural test only
// covers the sites it happens to reach. The default is fetchCtx's own fallback
// and has no other use, so naming it anywhere else in this package is that bug.
func TestDefaultFetchTimeoutIsOnlyTheFallback(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 10 {
		t.Fatalf("found %d Go files in the services package; this guard is not scanning it", len(files))
	}
	scanned := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") || file == "rpcctx.go" {
			continue
		}
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		scanned++
		for i, line := range strings.Split(string(src), "\n") {
			if strings.Contains(line, "defaultFetchTimeout") {
				t.Errorf("%s:%d passes the default fetch timeout; use the configured one "+
					"(the endpoint's FetchTimeout, or the Services config's): %s", file, i+1, strings.TrimSpace(line))
			}
		}
	}
	if scanned == 0 {
		t.Fatal("no source file was scanned")
	}
	if src, err := os.ReadFile("rpcctx.go"); err != nil || !strings.Contains(string(src), "defaultFetchTimeout") {
		t.Fatalf("rpcctx.go no longer defines defaultFetchTimeout (read error: %v); this guard is pinned to that name", err)
	}
}

// The same guard for the other shape. The adapters fixed in #598 item 7 did not
// name the default; they wrote context.WithTimeout(ctx, 15*time.Second). A
// literal 15s bound is allowed only on the reads below, which are not reads
// against a chain's RPC node, with the exact number of them per function, so a
// new one fails here and has to say why it is not a fetch_timeout read.
var literalFifteenSecondReads = map[string]int{
	// Beacon API reads: not in #598 item 7, and fetch_timeout has never
	// reached them.
	"services/beacon.go buildEthClientUpdateHeadersWithPeriodCrossing": 1,
	"services/beacon.go syncCommitteeForPeriod":                        3,
	"services/beacon.go resolveBootstrapCheckpoint":                    2,
	"services/client.go CreateEthClient":                               5,
	"services/client.go BuildEthClientUpdateHeaders":                   1,
	"chain/evm/source.go finalizedExecBlock":                           1,
	// An attestor read, not a read against the L2 node.
	"chain/l2rollup/source.go RelayableHeight": 1,
}

func TestShortReadsDoNotHardCodeFifteenSeconds(t *testing.T) {
	isFifteenSeconds := func(e ast.Expr) bool {
		b, ok := e.(*ast.BinaryExpr)
		if !ok || b.Op != token.MUL {
			return false
		}
		fifteen := func(x ast.Expr) bool { l, ok := x.(*ast.BasicLit); return ok && l.Value == "15" }
		second := func(x ast.Expr) bool {
			sel, ok := x.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Second" {
				return false
			}
			pkg, ok := sel.X.(*ast.Ident)
			return ok && pkg.Name == "time"
		}
		return (fifteen(b.X) && second(b.Y)) || (second(b.X) && fifteen(b.Y))
	}

	found := map[string]int{}
	scanned := 0
	for _, dir := range []string{"../services", "../chain", "../subscriber"} {
		err := filepath.WalkDir(dir, func(file string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(file, ".go") || strings.HasSuffix(file, "_test.go") {
				return err
			}
			rel, err := filepath.Rel("..", file)
			if err != nil {
				return err
			}
			fset := token.NewFileSet()
			parsed, err := parser.ParseFile(fset, file, nil, 0)
			if err != nil {
				return err
			}
			scanned++
			for _, decl := range parsed.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok {
					continue
				}
				key := filepath.ToSlash(rel) + " " + fn.Name.Name
				ast.Inspect(fn, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok || len(call.Args) != 2 {
						return true
					}
					if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "WithTimeout" && isFifteenSeconds(call.Args[1]) {
						found[key]++
						if found[key] > literalFifteenSecondReads[key] {
							t.Errorf("%s:%d bounds a read with a literal 15s; use the endpoint's FetchCtx, "+
								"or list it in literalFifteenSecondReads with the reason it is not a fetch_timeout read",
								rel, fset.Position(call.Pos()).Line)
						}
					}
					return true
				})
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if scanned < 50 {
		t.Fatalf("scanned %d Go files under services, chain and subscriber; this guard is not reading them", scanned)
	}
	for key, want := range literalFifteenSecondReads {
		if found[key] < want {
			t.Errorf("%s: %d literal 15s bounds listed, %d found; shrink literalFifteenSecondReads", key, want, found[key])
		}
	}
}
