package miner

import (
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
)

func TestPrefetchGateDefer(t *testing.T) {
	defer SetPrefetchGate(false, 0, 0)

	env := &environment{
		header:             &types.Header{ActualTime: time.Now().Add(2 * time.Second)},
		prefetchedTxHashes: new(sync.Map),
		shadowApply:        &shadowApplyStats{},
	}
	ready, waiting := common.Hash{1}, common.Hash{2}
	env.prefetchedTxHashes.Store(ready, struct{}{})
	fresh := &txpool.LazyTransaction{Time: time.Now()}

	if env.prefetchGateDefer(fresh, waiting) {
		t.Fatal("gate off must never defer")
	}

	SetPrefetchGate(true, 300*time.Millisecond, 150*time.Millisecond)
	if env.prefetchGateDefer(fresh, ready) {
		t.Fatal("prefetched tx must not be deferred")
	}
	if !env.prefetchGateDefer(fresh, waiting) {
		t.Fatal("fresh, not-prefetched tx must be deferred")
	}
	if env.shadowApply.GateDeferred != 1 {
		t.Fatalf("deferred count %d", env.shadowApply.GateDeferred)
	}

	old := &txpool.LazyTransaction{Time: time.Now().Add(-time.Second)}
	if env.prefetchGateDefer(old, waiting) {
		t.Fatal("tx past grace must not be deferred")
	}

	env.header.ActualTime = time.Now().Add(100 * time.Millisecond)
	if env.prefetchGateDefer(fresh, waiting) {
		t.Fatal("gate must be off near the deadline")
	}

	env.prefetchedTxHashes = nil
	env.header.ActualTime = time.Now().Add(2 * time.Second)
	if env.prefetchGateDefer(fresh, waiting) {
		t.Fatal("no prefetch set (prefetch off) must not defer")
	}
}
