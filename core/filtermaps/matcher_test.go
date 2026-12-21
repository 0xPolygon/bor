// Copyright 2024 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package filtermaps

import (
	crand "crypto/rand"
	"math/rand"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

func TestMatcher(t *testing.T) {
	ts := newTestSetup(t)
	defer ts.close()

	ts.chain.addBlocks(100, 10, 10, 4, true)
	ts.setHistory(0, false)
	ts.fm.WaitIdle()

	for i := 0; i < 2000; i++ {
		bhash := ts.chain.canonical[rand.Intn(len(ts.chain.canonical))]
		receipts := ts.chain.receipts[bhash]
		if len(receipts) == 0 {
			continue
		}
		receipt := receipts[rand.Intn(len(receipts))]
		if len(receipt.Logs) == 0 {
			continue
		}
		log := receipt.Logs[rand.Intn(len(receipt.Logs))]
		var ok bool
		addresses := make([]common.Address, rand.Intn(3))
		for i := range addresses {
			crand.Read(addresses[i][:])
		}
		if len(addresses) > 0 {
			addresses[rand.Intn(len(addresses))] = log.Address
			ok = true
		}
		topics := make([][]common.Hash, rand.Intn(len(log.Topics)+1))
		for j := range topics {
			topics[j] = make([]common.Hash, rand.Intn(3))
			for i := range topics[j] {
				crand.Read(topics[j][i][:])
			}
			if len(topics[j]) > 0 {
				topics[j][rand.Intn(len(topics[j]))] = log.Topics[j]
				ok = true
			}
		}
		if !ok {
			continue // cannot search for match-all pattern
		}
		mb := ts.fm.NewMatcherBackend()
		logs, err := GetPotentialMatches(t.Context(), mb, 0, 1000, addresses, topics)
		mb.Close()
		if err != nil {
			t.Fatalf("Log search error: %v", err)
		}
		var found bool
		for _, l := range logs {
			if l == log {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("Log search did not return expected log (addresses: %v, topics: %v, expected log: %v)", addresses, topics, *log)
		}
	}
}

// TestMatcherDuringHeadMapRewrite checks that a search for the last fully
// indexed block returns its logs while the head map is being re-rendered.
//
// When the block after the last fully indexed one starts in an already rendered
// map and continues in the head map, adding a new head block makes the renderer
// rewrite the head map. While it does that, the indexed range temporarily ends
// at the last block of the previous map, and writeFinishedMaps releases
// indexLock between row batches. A search that runs in this window must still
// find the logs of the last indexed block, because that block stays in the
// valid range reported to the matcher, so an empty result would be accepted.
func TestMatcherDuringHeadMapRewrite(t *testing.T) {
	ts := newTestSetup(t)
	// More rows per map than rowsPerBatch, so that writeFinishedMaps releases
	// indexLock in the middle of writing a map.
	ts.params.logMapHeight = 11
	ts.params.logValuesPerMap = 12
	ts.params.deriveFields()
	defer ts.close()

	ts.chain.addBlocks(20, 10, 3, 2, false)
	ts.setHistory(0, false)
	ts.fm.WaitIdle()

	// Add a block with more log values (400*4*4 = 6400) than a single map can
	// hold (4096), so it crosses a map boundary and becomes the head block.
	ts.chain.addBlocks(1, 400, 4, 3, false)
	ts.fm.WaitIdle()

	head := ts.chain.CurrentBlock().Number.Uint64()
	searchBlock := head - 1
	receipts := ts.chain.receipts[ts.chain.canonical[searchBlock]]
	if len(receipts) == 0 || len(receipts[0].Logs) == 0 {
		t.Fatalf("no logs in block %d", searchBlock)
	}
	log := receipts[0].Logs[0]

	mb := ts.fm.NewMatcherBackend()
	defer mb.Close()

	if _, err := mb.SyncLogIndex(t.Context()); err != nil {
		t.Fatalf("SyncLogIndex error: %v", err)
	}

	// Pause the indexer while the temporary range is set, in the middle of the
	// head map rewrite. The hook never blocks after the test returns: pausedCh
	// is buffered and resumeCh is always closed, so the indexer can shut down
	// even if the test fails before the pause.
	pausedCh, resumeCh := make(chan struct{}, 1), make(chan struct{})
	resume := sync.OnceFunc(func() { close(resumeCh) })
	defer resume()
	armed := true
	ts.fm.testProcessEventsHook = func() {
		if !armed || !ts.fm.hasTempRange {
			return
		}
		armed = false
		pausedCh <- struct{}{}
		<-resumeCh
	}
	// Add a new head block with enough log values (120*4*4 = 1920) to change
	// more than rowsPerBatch rows of the head map, so the rewrite releases
	// indexLock while the temporary range is set.
	ts.chain.addBlocks(1, 120, 4, 3, false)

	select {
	case <-pausedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("indexer did not pause during the head map rewrite")
	}
	logs, err := GetPotentialMatches(t.Context(), mb, searchBlock, searchBlock, []common.Address{log.Address}, nil)
	resume()
	if err != nil {
		t.Fatalf("Log search error: %v", err)
	}

	sr, err := mb.SyncLogIndex(t.Context())
	if err != nil {
		t.Fatalf("SyncLogIndex error: %v", err)
	}
	if !sr.ValidBlocks.Includes(searchBlock) {
		t.Fatalf("block %d not in valid range %v, the search result would be discarded", searchBlock, sr.ValidBlocks)
	}

	var found bool
	for _, l := range logs {
		if l == log {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("search for block %d returned %d logs, expected log not found: %v", searchBlock, len(logs), *log)
	}
}

// TestGetLogByLvIndexReadsReceiptsWithoutIndexLock checks that log lookups read
// block receipts after releasing indexLock, so that eth_getLogs does not hold
// back the map renderer while deriving receipt fields.
func TestGetLogByLvIndexReadsReceiptsWithoutIndexLock(t *testing.T) {
	ts := newTestSetup(t)
	defer ts.close()

	ts.chain.addBlocks(10, 10, 10, 4, true)
	ts.setHistory(0, false)
	ts.fm.WaitIdle()

	mb := ts.fm.NewMatcherBackend()
	defer mb.Close()

	var lockedReads int
	ts.chain.lock.Lock()
	ts.chain.receiptsHook = func() {
		if !ts.fm.indexLock.sem.TryAcquire(maxIndexReaders) {
			lockedReads++
			return
		}
		ts.fm.indexLock.sem.Release(maxIndexReaders)
	}
	ts.chain.lock.Unlock()

	var found bool
	for number := range ts.chain.CurrentBlock().Number.Uint64() + 1 {
		lvIndex, err := mb.GetBlockLvPointer(t.Context(), number)
		if err != nil {
			t.Fatalf("GetBlockLvPointer(%d) error: %v", number, err)
		}
		log, err := mb.GetLogByLvIndex(t.Context(), lvIndex)
		if err != nil {
			t.Fatalf("GetLogByLvIndex(%d) error: %v", lvIndex, err)
		}
		found = found || log != nil
	}
	if !found {
		t.Fatal("no logs found")
	}
	if lockedReads != 0 {
		t.Fatalf("%d receipt reads happened while indexLock was held", lockedReads)
	}
}

// TestChainViewBlockHashAfterReorg checks that a chain view keeps resolving its
// own blocks after the chain reorgs, so receipts read through a view captured
// under indexLock belong to the blocks that were indexed.
func TestChainViewBlockHashAfterReorg(t *testing.T) {
	ts := newTestSetup(t)
	defer ts.close()

	ts.chain.addBlocks(20, 2, 2, 2, true)
	oldChain := ts.chain.getCanonicalChain()
	view := NewChainView(ts.chain, 20, oldChain[20])

	ts.chain.setHead(10)
	ts.chain.addBlocks(15, 2, 2, 2, true)
	if ts.chain.GetCanonicalHash(15) == oldChain[15] {
		t.Fatal("reorg did not replace block 15")
	}
	for _, number := range []uint64{5, 10, 11, 15, 19} {
		if got := view.BlockHash(number); got != oldChain[number] {
			t.Errorf("block %d: got hash %x, want %x", number, got, oldChain[number])
		}
	}

	// A view whose reorged-out headers are gone cannot resolve its blocks.
	midChain := ts.chain.getCanonicalChain()
	staleView := NewChainView(ts.chain, 25, midChain[25])
	ts.chain.setHead(10)
	ts.chain.addBlocks(15, 2, 2, 2, true)
	ts.chain.lock.Lock()
	for _, hash := range midChain[11:] {
		delete(ts.chain.blocks, hash)
	}
	ts.chain.lock.Unlock()
	if got := staleView.BlockHash(5); got != (common.Hash{}) {
		t.Errorf("stale view block 5: got hash %x, want empty hash", got)
	}
}

// TestGetLogByLvIndexOutsideIndexedRange checks that a log value index past the
// indexed range returns no log and no error, without reading any receipts.
func TestGetLogByLvIndexOutsideIndexedRange(t *testing.T) {
	ts := newTestSetup(t)
	defer ts.close()

	ts.chain.addBlocks(10, 10, 10, 4, true)
	ts.setHistory(0, false)
	ts.fm.WaitIdle()

	mb := ts.fm.NewMatcherBackend()
	defer mb.Close()

	var reads int
	ts.chain.lock.Lock()
	ts.chain.receiptsHook = func() { reads++ }
	ts.chain.lock.Unlock()

	lvIndex := uint64(ts.fm.indexedRange.maps.AfterLast()) << ts.fm.logValuesPerMap
	log, err := mb.GetLogByLvIndex(t.Context(), lvIndex)
	if log != nil || err != nil {
		t.Fatalf("GetLogByLvIndex(%d) = %v, %v; want nil, nil", lvIndex, log, err)
	}
	if reads != 0 {
		t.Fatalf("%d receipt reads for an index outside the indexed range", reads)
	}
}

// TestGetLogByLvIndexMissingReceipts checks that a lookup in a block whose
// receipts are unavailable returns an error instead of no log.
func TestGetLogByLvIndexMissingReceipts(t *testing.T) {
	ts := newTestSetup(t)
	defer ts.close()

	ts.chain.addBlocks(10, 10, 10, 4, true)
	ts.setHistory(0, false)
	ts.fm.WaitIdle()

	mb := ts.fm.NewMatcherBackend()
	defer mb.Close()

	const number = 5
	lvIndex, err := mb.GetBlockLvPointer(t.Context(), number)
	if err != nil {
		t.Fatalf("GetBlockLvPointer(%d) error: %v", number, err)
	}
	ts.chain.lock.Lock()
	delete(ts.chain.receipts, ts.chain.canonical[number])
	ts.chain.lock.Unlock()

	if log, err := mb.GetLogByLvIndex(t.Context(), lvIndex); err == nil {
		t.Fatalf("GetLogByLvIndex(%d) = %v, nil; want an error", lvIndex, log)
	}
}
