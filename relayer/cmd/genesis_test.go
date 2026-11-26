package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"

	"relayer/client/clienttest"
	"relayer/rpcmock"
)

// TestGenesis_RunsWithoutADotEnvFile is step 3 of "Pinning the trust root" in
// docs/runbooks/PRODUCTION_DEPLOYMENT.md: someone else runs genesis against their
// own node, from a directory with no .env file, with TENDERMINT_RPC_URL set in the
// environment, and gets the trust root to compare.
func TestGenesis_RunsWithoutADotEnvFile(t *testing.T) {
	const height = int64(10)
	chain := clienttest.NewSignedChain(t, "trust-root-1", height, "real")
	node := rpcmock.NewCosmosNode(t)
	clienttest.ServeSignedChain(node, chain, 21*24*time.Hour)
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("TENDERMINT_RPC_URL", node.URL())
	out := filepath.Join(dir, "genesis.json")

	cmd := Genesis(zap.NewNop())
	cmd.SetArgs([]string{"--" + flagTrustedBlock, fmt.Sprint(height), "--" + flagOutput, "file", "--" + flagOutputPath, out})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("genesis without a .env file: %v", err)
	}

	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read the genesis output: %v", err)
	}
	var genesis struct {
		TrustRoot struct {
			Height    uint64
			BlockHash string
		}
	}
	if err := json.Unmarshal(data, &genesis); err != nil {
		t.Fatalf("decode the genesis output: %v", err)
	}
	wantHash := fmt.Sprintf("0x%x", []byte(chain.Header.Hash()))
	if genesis.TrustRoot.Height != uint64(height) || genesis.TrustRoot.BlockHash != wantHash {
		t.Fatalf("trust root = %+v; want height %d, block hash %s", genesis.TrustRoot, height, wantHash)
	}
}
