package miner

import (
	"math/big"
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

	head := b.chain.CurrentBlock()
	child := &types.Header{ParentHash: head.Hash(), Number: new(big.Int).Add(head.Number, big.NewInt(1))}
	w.snapshotMu.Lock()
	w.snapshotBlock, w.snapshotState = types.NewBlockWithHeader(child), snapshot
	w.snapshotMu.Unlock()

	_, _, pending := w.pending()
	if pending == nil {
		t.Fatal("missing pending state")
	}
	if pending.DetachPrefetcher() != nil {
		t.Fatal("pending state shares the miner's prefetcher")
	}
	owned := snapshot.DetachPrefetcher()
	if owned == nil {
		t.Fatal("the miner's snapshot lost its prefetcher")
	}
	owned.Stop()
}
