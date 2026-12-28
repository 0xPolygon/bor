package miner

import (
	"testing"

	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
)

// The pending state goes to RPC callers and must not share the miner's trie
// prefetcher.
func TestPendingStateDoesNotShareThePrefetcher(t *testing.T) {
	t.Parallel()

	w, b, _ := newSequencerTestWorker(t)

	snapshot, err := state.New(b.chain.CurrentBlock().Root, b.chain.StateCache())
	if err != nil {
		t.Fatal(err)
	}
	snapshot.StartPrefetcher("test", nil, nil)

	w.snapshotMu.Lock()
	w.snapshotBlock, w.snapshotState = types.NewBlockWithHeader(b.chain.CurrentBlock()), snapshot
	w.snapshotMu.Unlock()

	_, _, pending := w.pending()
	if pending.DetachPrefetcher() != nil {
		t.Fatal("pending state shares the miner's prefetcher")
	}
	owned := snapshot.DetachPrefetcher()
	if owned == nil {
		t.Fatal("the miner's snapshot lost its prefetcher")
	}
	owned.Stop()
}
