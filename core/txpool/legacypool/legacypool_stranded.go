package legacypool

import (
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/lru"
	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/metrics"
)

var (
	strandedEvictionMeter = metrics.NewRegisteredMeter("txpool/pending/stranded/eviction", nil)
	strandedRejectMeter   = metrics.NewRegisteredMeter("txpool/pending/stranded/reject", nil)
)

// strandedHead records since when the lowest-nonce pending transaction of an
// account has been unminable.
type strandedHead struct {
	nonce uint64
	since time.Time
}

// strandedState tracks accounts whose pending chain is blocked by a head that
// block producers would not include at the current base fee.
type strandedState struct {
	heads   map[common.Address]strandedHead
	evicted lru.BasicLRU[strandedKey, time.Time] // sender and nonce of evicted unminable txs
}

// strandedKey identifies an evicted transaction by sender and nonce, so any
// still-unminable transaction for the same slot is refused, not just the same
// signed transaction.
type strandedKey struct {
	addr  common.Address
	nonce uint64
}

// strandedRefuseFactor is how many stranded lifetimes an evicted transaction
// stays refused while it is still unminable. Peers that never evict keep
// re-offering stranded chains, and a longer window keeps them out of pending
// for a larger share of the time.
const strandedRefuseFactor = 2

// newStrandedState sizes the evicted-tx memory to one full pool per stranded
// lifetime of the refusal window, so entries are not dropped before the window
// ends. The LRU allocates per entry, so an unused capacity costs nothing.
func newStrandedState(config Config) strandedState {
	return strandedState{
		heads:   make(map[common.Address]strandedHead),
		evicted: lru.NewBasicLRU[strandedKey, time.Time](strandedRefuseFactor * int(config.GlobalSlots+config.GlobalQueue)),
	}
}

// unminable reports whether no block producer can include tx at the given
// base fee because its fee cap is below it. The tip is not checked: producers
// filter on their own miner.gasprice, which the pool does not know.
func unminable(tx *types.Transaction, baseFee *big.Int) bool {
	return tx.GasFeeCap().Cmp(baseFee) < 0
}

// strandedBaseFee returns the base fee of the next block, the same one the
// priced list and producers use, or nil before London. With the base fee floor
// enabled it is the floor threshold instead, so a fee rise above the floor does
// not strand transactions that will be included once it falls back.
func (pool *LegacyPool) strandedBaseFee() *big.Int {
	head := pool.currentHead.Load()
	if head == nil || head.BaseFee == nil || !pool.chainconfig.IsLondon(head.Number) {
		return nil
	}
	if pool.config.BaseFeeFloor {
		if threshold := pool.floor.threshold(head, pool.nextBaseFee(head)); threshold != nil {
			return threshold
		}
	}
	return eip1559.CalcBaseFee(pool.chainconfig, head)
}

// evictStranded drops the whole pending chain of every account whose head has
// been unminable for longer than the stranded lifetime.
//
// Must be called with pool.mu held.
func (pool *LegacyPool) evictStranded(now time.Time) {
	baseFee := pool.strandedBaseFee()
	if baseFee == nil || pool.config.StrandedLifetime == 0 {
		clear(pool.stranded.heads)
		return
	}

	for addr, list := range pool.pending {
		if !pool.strandedExpired(addr, list, baseFee, now) {
			continue
		}
		for _, tx := range list.txs.flatten() {
			if unminable(tx, baseFee) {
				pool.stranded.evicted.Add(strandedKey{addr, tx.Nonce()}, now)
			}
		}
		pool.dropPendingAccount(addr, list)
	}
	for addr := range pool.stranded.heads {
		if _, ok := pool.pending[addr]; !ok {
			delete(pool.stranded.heads, addr)
		}
	}
}

// strandedExpired updates the stranded clock of addr and reports whether its
// head has been unminable for longer than the stranded lifetime.
//
// Must be called with pool.mu held.
func (pool *LegacyPool) strandedExpired(addr common.Address, list *list, baseFee *big.Int, now time.Time) bool {
	first := list.txs.firstElement()
	if first == nil || !unminable(first, baseFee) {
		delete(pool.stranded.heads, addr)
		return false
	}
	stranded, ok := pool.stranded.heads[addr]
	if !ok || stranded.nonce != first.Nonce() {
		pool.stranded.heads[addr] = strandedHead{nonce: first.Nonce(), since: now}
		return false
	}
	return now.Sub(stranded.since) > pool.config.StrandedLifetime
}

// dropPendingAccount removes every pending transaction of addr in one pass.
// Removing them one by one via removeTx would demote the tail into the queue
// on the first removal and scan the nonce heap on each one.
//
// Must be called with pool.mu held.
func (pool *LegacyPool) dropPendingAccount(addr common.Address, list *list) {
	first := list.txs.firstElement().Nonce()
	drops := list.Cap(0)
	for _, tx := range drops {
		hash := tx.Hash()
		pool.all.Remove(hash)
		pool.forgetRebroadcast(hash)
	}
	delete(pool.pending, addr)
	pool.pendingNonces.setIfLower(addr, first)
	pool.priced.Removed(len(drops))
	pendingGauge.Dec(int64(len(drops)))
	strandedEvictionMeter.Mark(int64(len(drops)))

	if _, hasQueued := pool.queue.get(addr); !hasQueued {
		pool.reserver.Release(addr)
	}
}

// isEvictedStranded reports whether a transaction from the same sender and
// nonce was evicted as stranded within the refusal window and tx is still
// unminable, so it is refused as underpriced.
//
// Must be called with pool.mu held.
func (pool *LegacyPool) isEvictedStranded(from common.Address, tx *types.Transaction) bool {
	evictedAt, ok := pool.stranded.evicted.Peek(strandedKey{from, tx.Nonce()})
	if !ok || time.Since(evictedAt) > strandedRefuseFactor*pool.config.StrandedLifetime {
		return false
	}
	baseFee := pool.strandedBaseFee()
	if baseFee == nil || !unminable(tx, baseFee) {
		return false
	}
	strandedRejectMeter.Mark(1)
	return true
}
