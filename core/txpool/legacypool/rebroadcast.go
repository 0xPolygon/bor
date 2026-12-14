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
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/event"
)

// SubscribeRebroadcastTransactionsWithAcknowledgement requires the consumer to
// acknowledge retained hashes through RebroadcastAcknowledgement.
func (pool *LegacyPool) SubscribeRebroadcastTransactionsWithAcknowledgement(ch chan<- core.StuckTxsEvent) event.Subscription {
	return pool.rebroadcastAckFeed.Subscribe(ch)
}

func (pool *LegacyPool) SetPrivateTxChecker(checker func(common.Hash) bool) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	pool.isTxPrivate = checker
}

func (pool *LegacyPool) canRebroadcast(tx *types.Transaction) bool {
	return pool.isTxPrivate == nil || !pool.isTxPrivate(tx.Hash())
}

func (pool *LegacyPool) publishRebroadcastTransactions(txs []*types.Transaction) {
	explicit := pool.rebroadcastAckFeed.Send(core.StuckTxsEvent{Txs: txs})
	legacy := pool.rebroadcastTxFeed.Send(core.StuckTxsEvent{Txs: txs})
	if explicit == 0 || legacy > 0 {
		pool.recordRebroadcastAttempts(txs)
		hashes := make([]common.Hash, len(txs))
		for i, tx := range txs {
			hashes[i] = tx.Hash()
		}
		pool.rebroadcastAcknowledgement(txs, false)(hashes)
	}
}

type rebroadcastPublication struct {
	tx        *types.Transaction
	published time.Time
}

func (pool *LegacyPool) publishTrackedRebroadcast(txs []*types.Transaction, pending map[common.Hash]rebroadcastPublication) {
	pool.mu.RLock()
	previous := pool.rebroadcastActivities(txs)
	pool.mu.RUnlock()
	pool.publishRebroadcastTransactions(txs)
	pool.mu.RLock()
	pool.recordRebroadcastPending(pending, txs, previous, pool.rebroadcastTime())
	pool.mu.RUnlock()
}

func (pool *LegacyPool) rebroadcastActivities(txs []*types.Transaction) []time.Time {
	activities := make([]time.Time, len(txs))
	for i, tx := range txs {
		activities[i] = pool.rebroadcastLastActivity(tx.Hash())
	}
	return activities
}

func (pool *LegacyPool) recordRebroadcastPending(pending map[common.Hash]rebroadcastPublication, txs []*types.Transaction, previous []time.Time, published time.Time) {
	for i, tx := range txs {
		if pool.rebroadcastLastActivity(tx.Hash()).After(previous[i]) {
			delete(pending, tx.Hash())
			continue
		}
		pending[tx.Hash()] = rebroadcastPublication{tx: tx, published: published}
	}
}

// RebroadcastAcknowledgement creates a batch-scoped callback for gossip queue
// acceptance. Selecting candidates or creating the callback does not record a
// send. Duplicate acknowledgments within a batch are ignored, including those
// from multiple peers. This is separate from the public StuckTxsEvent shape.
func (pool *LegacyPool) RebroadcastAcknowledgement(txs []*types.Transaction) func([]common.Hash) {
	return pool.rebroadcastAcknowledgement(txs, true)
}

func (pool *LegacyPool) rebroadcastAcknowledgement(txs []*types.Transaction, countMetrics bool) func([]common.Hash) {
	remaining := make(map[common.Hash]*types.Transaction, len(txs))
	for _, tx := range txs {
		remaining[tx.Hash()] = tx
	}
	return func(hashes []common.Hash) {
		pool.mu.Lock()
		defer pool.mu.Unlock()

		now := pool.rebroadcastTime()
		var count int64
		for _, hash := range hashes {
			tx := remaining[hash]
			if tx == nil {
				continue
			}
			delete(remaining, hash)
			// Removal or replacement may happen between selection and gossip.
			if pool.all.Get(hash) == tx {
				pool.lastRebroadcast[hash] = now
				count++
			}
		}
		rebroadcastTrackingGauge.Update(int64(len(pool.lastRebroadcast)))
		if countMetrics {
			rebroadcastTxMeter.Mark(count)
		}
	}
}

// Must be called with pool.mu held, alongside removal from the pool.
func (pool *LegacyPool) forgetRebroadcast(hash common.Hash) {
	delete(pool.lastRebroadcast, hash)
	delete(pool.lastRebroadcastAttempt, hash)
}

func (pool *LegacyPool) recordRebroadcastAttempts(txs []*types.Transaction) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	now := pool.rebroadcastTime()
	for _, tx := range txs {
		if pool.all.Get(tx.Hash()) == tx {
			pool.lastRebroadcastAttempt[tx.Hash()] = now
		}
	}
}
