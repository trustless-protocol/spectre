package client_test

import (
	"encoding/hex"
	"strings"
	"testing"

	"relayer/client"
	"relayer/client/beacontest"
)

// gloasSpec is a chain whose Fulu fork is at genesis and whose Gloas fork is at
// gloasEpoch.
func gloasSpec(gloasEpoch uint64) beacontest.Spec {
	spec := beacontest.ElectraSpec()
	spec.Forks.Fulu = client.Fork{Epoch: 0, Version: "0x06000000"}
	spec.Forks.Gloas = client.Fork{Epoch: gloasEpoch, Version: "0x07000000"}
	return spec
}

// refused fails unless err mentions want.
func refused(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v; want a refusal mentioning %q", err, want)
	}
}

func TestVerifyBootstrap(t *testing.T) {
	verify := func(chain *beacontest.Chain) error {
		return client.VerifyBootstrap(chain.Spec.ClientState(chain.CheckpointSlot), &chain.Bootstrap, chain.CheckpointRoot)
	}

	t.Run("a bootstrap that belongs to its block", func(t *testing.T) {
		for name, chain := range map[string]*beacontest.Chain{
			"electra":                     beacontest.NewChain(t, beacontest.ElectraSpec(), beacontest.Options{}),
			"gloas":                       beacontest.NewChain(t, gloasSpec(0), beacontest.Options{}),
			"gloas format, before gloas":  beacontest.NewChain(t, gloasSpec(1000), beacontest.Options{GloasFormat: true}),
			"electra, another checkpoint": beacontest.NewChain(t, beacontest.ElectraSpec(), beacontest.Options{CheckpointSlot: 8192}),
		} {
			if err := verify(chain); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}
	})

	t.Run("a bootstrap served for another block", func(t *testing.T) {
		chain := beacontest.NewChain(t, beacontest.ElectraSpec(), beacontest.Options{})
		other := beacontest.NewChain(t, beacontest.ElectraSpec(), beacontest.Options{CheckpointSlot: 96})
		refused(t, client.VerifyBootstrap(chain.Spec.ClientState(64), &chain.Bootstrap, other.CheckpointRoot),
			"not to the block root "+other.CheckpointRoot)
	})

	t.Run("an execution header the block does not carry", func(t *testing.T) {
		chain := beacontest.NewChain(t, beacontest.ElectraSpec(), beacontest.Options{})
		forged := *chain.Bootstrap.Data.Header.Execution
		forged.StateRoot = "0x" + strings.Repeat("66", 32)
		chain.Bootstrap.Data.Header.Execution = &forged
		refused(t, verify(chain), "the execution payload header is not proven against the body root")
	})

	t.Run("an execution block hash the block does not carry", func(t *testing.T) {
		chain := beacontest.NewChain(t, gloasSpec(0), beacontest.Options{})
		chain.Bootstrap.Data.Header.ExecutionBlockHash = "0x" + strings.Repeat("66", 32)
		refused(t, verify(chain), "the execution block hash is not proven against the body root")
	})

	t.Run("a Gloas-format branch checked at the Gloas index before Gloas", func(t *testing.T) {
		// The same header is only valid with the Deneb index: a client state that
		// puts Gloas at genesis checks it against the Gloas one.
		chain := beacontest.NewChain(t, gloasSpec(1000), beacontest.Options{GloasFormat: true})
		refused(t, client.VerifyBootstrap(gloasSpec(0).ClientState(64), &chain.Bootstrap, chain.CheckpointRoot),
			"the execution block hash is not proven")
	})

	t.Run("a full execution payload header from Gloas on", func(t *testing.T) {
		chain := beacontest.NewChain(t, gloasSpec(0), beacontest.Options{})
		header := &chain.Bootstrap.Data.Header
		header.Execution = beacontest.ExecutionPayloadHeader(chain.Execution)
		header.ExecutionBlockHash = ""
		header.ExecutionBranch = header.ExecutionBranch[:4]
		refused(t, verify(chain), "carries a full execution payload header")
	})

	t.Run("an execution branch of another length", func(t *testing.T) {
		chain := beacontest.NewChain(t, beacontest.ElectraSpec(), beacontest.Options{})
		chain.Bootstrap.Data.Header.ExecutionBranch = chain.Bootstrap.Data.Header.ExecutionBranch[1:]
		refused(t, verify(chain), "the execution branch has 3 nodes, not 4")
	})

	t.Run("a header with both execution forms", func(t *testing.T) {
		chain := beacontest.NewChain(t, beacontest.ElectraSpec(), beacontest.Options{})
		chain.Bootstrap.Data.Header.ExecutionBlockHash = chain.Bootstrap.Data.Header.Execution.BlockHash
		refused(t, verify(chain), "exactly one of execution and execution_block_hash")
	})

	t.Run("a sync committee the state does not hold", func(t *testing.T) {
		for name, change := range map[string]func(*client.SyncCommittee){
			"a member's key": func(c *client.SyncCommittee) {
				c.Pubkeys[3] = c.Pubkeys[4]
			},
			"the aggregate key": func(c *client.SyncCommittee) {
				c.AggregatePubkey = c.Pubkeys[0]
			},
		} {
			chain := beacontest.NewChain(t, beacontest.ElectraSpec(), beacontest.Options{})
			change(&chain.Bootstrap.Data.CurrentSyncCommittee)
			err := verify(chain)
			if err == nil || !strings.Contains(err.Error(), "the current sync committee is not proven against the bootstrap header's state root") {
				t.Errorf("%s: err = %v; want the committee refused", name, err)
			}
		}
	})

	t.Run("a sync committee branch of another state", func(t *testing.T) {
		chain := beacontest.NewChain(t, beacontest.ElectraSpec(), beacontest.Options{})
		chain.Bootstrap.Data.CurrentSyncCommitteeBranch[2] = "0x" + strings.Repeat("77", 32)
		refused(t, verify(chain), "the current sync committee is not proven")
	})

	// A Gloas checkpoint passes above only with the Gloas index; an Electra one
	// must not pass with it.
	t.Run("a sync committee proven at the Gloas index before Gloas", func(t *testing.T) {
		chain := beacontest.NewChain(t, beacontest.ElectraSpec(), beacontest.Options{})
		leaf, err := chain.Bootstrap.Data.CurrentSyncCommittee.HashTreeRoot()
		if err != nil {
			t.Fatal(err)
		}
		branch, stateRoot := beacontest.Branch(leaf, 2945, "gloas state", 0)
		header := &chain.Bootstrap.Data.Header.Beacon
		header.StateRoot = "0x" + hex.EncodeToString(stateRoot[:])
		chain.Bootstrap.Data.CurrentSyncCommitteeBranch = branch
		root, err := header.HashTreeRoot()
		if err != nil {
			t.Fatal(err)
		}
		refused(t, client.VerifyBootstrap(chain.Spec.ClientState(64), &chain.Bootstrap, "0x"+hex.EncodeToString(root[:])),
			"the current sync committee is not proven")
	})

	t.Run("a sync committee of another size", func(t *testing.T) {
		chain := beacontest.NewChain(t, beacontest.ElectraSpec(), beacontest.Options{})
		committee := &chain.Bootstrap.Data.CurrentSyncCommittee
		committee.Pubkeys = committee.Pubkeys[:7]
		refused(t, verify(chain), "the current sync committee has 7 members, not the chain's 8")
	})

	t.Run("a checkpoint before Electra", func(t *testing.T) {
		spec := beacontest.ElectraSpec()
		chain := beacontest.NewChain(t, spec, beacontest.Options{})
		spec.Forks.Electra.Epoch = 10
		refused(t, client.VerifyBootstrap(spec.ClientState(64), &chain.Bootstrap, chain.CheckpointRoot),
			"before the Electra fork at epoch 10")
	})
}
