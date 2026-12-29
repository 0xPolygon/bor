// Copyright 2026 The go-ethereum Authors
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

package legacypool

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
)

func TestRebroadcastRetriesOnNextTick(t *testing.T) {
	for _, mode := range []string{"refused", "accepted", "acknowledgement only", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			for _, delay := range []time.Duration{5 * time.Millisecond, 35*time.Second + 5*time.Millisecond} {
				t.Run(delay.String(), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) { testRebroadcastTick(t, mode, delay) })
				})
			}
		})
	}
}

func TestRebroadcastMissedTickPublishesOverflow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		interval := 30 * time.Second
		pool, key, from, first := setupRebroadcastTest(t, interval, 10*time.Minute, 1)
		defer pool.Close()
		second := pricedTransaction(1, 100000, first.GasPrice(), key)
		require.NoError(t, pool.addRemoteSync(second))
		third := pricedTransaction(2, 100000, first.GasPrice(), key)
		require.NoError(t, pool.addRemoteSync(third))

		ch := make(chan core.StuckTxsEvent)
		sub := pool.SubscribeRebroadcastTransactionsWithAcknowledgement(ch)
		defer sub.Unsubscribe()
		pool.mu.Lock()
		setTxAge(pool, from, time.Minute)
		pool.mu.Unlock()

		time.Sleep(2*interval + 5*time.Millisecond)
		pool.mu.RLock()
		firstTick := pool.rebroadcastTick
		pool.mu.RUnlock()
		firstBatch := <-ch
		require.Equal(t, []*types.Transaction{first}, firstBatch.Txs)
		pool.RebroadcastAttempt(firstBatch.Txs)([]common.Hash{first.Hash()})
		synctest.Wait()
		pool.mu.RLock()
		require.Equal(t, firstTick.Add(interval), pool.rebroadcastTick)
		pool.mu.RUnlock()

		time.Sleep(interval + 5*time.Millisecond)
		secondBatch := <-ch
		require.Equal(t, []*types.Transaction{second}, secondBatch.Txs)
		pool.RebroadcastAttempt(secondBatch.Txs)([]common.Hash{second.Hash()})
		synctest.Wait()
		pool.mu.RLock()
		require.Equal(t, firstTick.Add(2*interval), pool.rebroadcastTick)
		pool.mu.RUnlock()
		select {
		case thirdBatch := <-ch:
			require.Equal(t, []*types.Transaction{third}, thirdBatch.Txs)
		default:
			t.Fatal("remaining overflow transaction was not published")
		}
	})
}

func TestRebroadcastUnacknowledgedPublicationKeepsPriority(t *testing.T) {
	pool, key, from, first := setupRebroadcastTest(t, 30*time.Second, 10*time.Minute, 1)
	defer pool.Close()
	second := pricedTransaction(1, 100000, first.GasPrice(), key)
	require.NoError(t, pool.addRemoteSync(second))
	third := pricedTransaction(2, 100000, first.GasPrice(), key)
	require.NoError(t, pool.addRemoteSync(third))
	pending := map[common.Hash]rebroadcastPublication{
		first.Hash(): {tx: first, published: time.Now().Add(-31 * time.Second)},
	}

	pool.mu.Lock()
	setTxAge(pool, from, time.Minute)
	selected := pool.identifyStuckTransactionsPending(pending)
	pool.mu.Unlock()
	require.Equal(t, []*types.Transaction{first}, selected)
}

func TestRecordRebroadcastPendingRetainsOutstandingEntries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		interval := 30 * time.Second
		now := time.Now()
		due := types.NewTx(&types.LegacyTx{Nonce: 1})
		fresh := types.NewTx(&types.LegacyTx{Nonce: 2})
		current := types.NewTx(&types.LegacyTx{Nonce: 3})
		pending := map[common.Hash]rebroadcastPublication{
			due.Hash():   {tx: due, published: now.Add(-interval)},
			fresh.Hash(): {tx: fresh, published: now.Add(-interval + time.Nanosecond)},
		}
		pool := new(LegacyPool)

		pool.recordRebroadcastPending(pending, []*types.Transaction{current}, now)

		require.Equal(t, now.Add(-interval), pending[due.Hash()].published)
		require.Equal(t, now.Add(-interval+time.Nanosecond), pending[fresh.Hash()].published)
		require.Equal(t, now, pending[current.Hash()].published)
	})
}

func TestRecordRebroadcastPendingRetainsCurrentBatchAfterDelayedCallback(t *testing.T) {
	tx := types.NewTx(&types.LegacyTx{Nonce: 1})
	pool := &LegacyPool{lastRebroadcastAttempt: make(map[common.Hash]time.Time)}
	pool.lastRebroadcastAttempt[tx.Hash()] = time.Now()
	pending := map[common.Hash]rebroadcastPublication{
		tx.Hash(): {tx: tx, published: time.Now().Add(-time.Hour)},
	}
	published := time.Now().Add(time.Hour)

	pool.recordRebroadcastPending(pending, []*types.Transaction{tx}, published)
	require.Equal(t, rebroadcastPublication{tx: tx, published: published}, pending[tx.Hash()])
}

func TestPruneRebroadcastPendingAfterCallbackOrRemoval(t *testing.T) {
	pool, _, _, tx := setupRebroadcastTest(t, time.Hour, 2*time.Hour, 1)
	defer pool.Close()
	published := time.Now()
	removed := types.NewTx(&types.LegacyTx{Nonce: 2})
	pending := map[common.Hash]rebroadcastPublication{
		tx.Hash():      {tx: tx, published: published},
		removed.Hash(): {tx: removed, published: published},
	}

	pool.mu.Lock()
	pool.pruneRebroadcastPending(pending)
	pool.mu.Unlock()
	require.Equal(t, published, pending[tx.Hash()].published)
	require.NotContains(t, pending, removed.Hash())
	pool.mu.Lock()
	pool.lastRebroadcastAttempt[tx.Hash()] = published
	pool.pruneRebroadcastPending(pending)
	pool.mu.Unlock()
	require.Equal(t, published, pending[tx.Hash()].published)
	pool.mu.Lock()
	pool.removeTx(tx.Hash(), true, true)
	pool.pruneRebroadcastPending(pending)
	pool.mu.Unlock()
	require.Empty(t, pending)
}

func TestRebroadcastTimeAtUsesPublicationTick(t *testing.T) {
	interval := 30 * time.Second
	tick := time.Unix(1_000, 0)
	published := tick.Add(interval - time.Nanosecond)

	require.Equal(t, tick, rebroadcastTimeAt(published, tick, interval))
	require.Equal(t, tick.Add(interval), rebroadcastTimeAt(published.Add(time.Nanosecond), tick, interval))
}

func TestPruneRebroadcastPendingAfterSameHashReadd(t *testing.T) {
	pool, _, from, tx := setupRebroadcastTest(t, time.Hour, 2*time.Hour, 1)
	defer pool.Close()
	pending := map[common.Hash]rebroadcastPublication{
		tx.Hash(): {tx: tx, published: time.Now()},
	}
	encoded, err := tx.MarshalBinary()
	require.NoError(t, err)
	readded := new(types.Transaction)
	require.NoError(t, readded.UnmarshalBinary(encoded))
	require.NotSame(t, tx, readded)

	pool.mu.Lock()
	pool.removeTx(tx.Hash(), true, true)
	pool.mu.Unlock()
	require.NoError(t, pool.addRemoteSync(readded))
	pool.mu.Lock()
	setTxAge(pool, from, 2*time.Hour)
	pool.identifyStuckTransactionsPending(pending)
	pool.mu.Unlock()
	require.NotContains(t, pending, tx.Hash())
}

func testRebroadcastTick(t *testing.T, mode string, delay time.Duration) {
	t.Helper()
	interval := 30 * time.Second
	pool, _, from, tx := setupRebroadcastTest(t, interval, 10*time.Minute, 100)
	defer pool.Close()
	ch := make(chan core.StuckTxsEvent)
	subscribe := pool.SubscribeRebroadcastTransactionsWithAcknowledgement
	if mode == "legacy" {
		subscribe = pool.SubscribeRebroadcastTransactions
	}
	sub := subscribe(ch)
	defer sub.Unsubscribe()
	pool.mu.Lock()
	setTxAge(pool, from, time.Minute)
	pool.mu.Unlock()
	for range 3 {
		// Model selection/feed/handler work, including a missed ticker delivery.
		time.Sleep(interval + delay)
		batch := <-ch
		require.Len(t, batch.Txs, 1)
		require.Same(t, tx, batch.Txs[0])
		// Let the publisher handle any tick buffered while delivery blocked.
		synctest.Wait()
		if mode != "legacy" && mode != "acknowledgement only" {
			pool.RebroadcastAttempt(batch.Txs)([]common.Hash{tx.Hash()})
		}
		if mode == "accepted" || mode == "acknowledgement only" {
			pool.RebroadcastAcknowledgement(batch.Txs)([]common.Hash{tx.Hash()})
		}
		synctest.Wait()
		time.Sleep(interval - delay%interval - time.Nanosecond)
		synctest.Wait()
		select {
		case <-ch:
			t.Fatal("delayed reports must not allow an immediate retry of a missed tick")
		default:
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		select {
		case batch = <-ch:
			require.Len(t, batch.Txs, 1, "retry must happen on the next tick")
		default:
			t.Fatal("retry skipped the next scheduled tick after a delayed queue report")
		}
		synctest.Wait()
	}
}

func TestRebroadcastAccountingBeforeFirstTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool, _, _, tx := setupRebroadcastTest(t, 30*time.Second, time.Minute, 100)
		defer pool.Close()
		txs := []*types.Transaction{tx}
		attempt, acknowledge := pool.RebroadcastAttempt(txs), pool.RebroadcastAcknowledgement(txs)
		time.Sleep(5 * time.Millisecond)
		now := time.Now()
		attempt([]common.Hash{tx.Hash()})
		acknowledge([]common.Hash{tx.Hash()})
		pool.mu.RLock()
		defer pool.mu.RUnlock()
		require.True(t, pool.rebroadcastTick.IsZero())
		require.Equal(t, now, pool.lastRebroadcastAttempt[tx.Hash()])
		require.Equal(t, now, pool.lastRebroadcast[tx.Hash()])
	})
}
