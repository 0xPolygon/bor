package relay

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
)

const (
	privateTxTTL         = 10 * time.Minute // hard TTL for relayed transactions and those the pool and tracker no longer hold
	privateTxMaxAge      = 3 * time.Hour    // remove tx from store after this duration regardless
	privateTxGracePeriod = 2 * time.Minute  // min age before txpool presence check applies
	sweepInterval        = 1 * time.Minute  // how often the sweep goroutine runs
)

var privateTxStoreSizeGauge = metrics.NewRegisteredGauge("relay/privatetx/store/size", nil)

type PrivateTxGetter interface {
	IsTxPrivate(hash common.Hash) bool
}

type PrivateTxSetter interface {
	Add(hash common.Hash)
	Purge(hash common.Hash)
}

// TxPoolChecker reports whether the pool or local tracker retains a transaction.
type TxPoolChecker func(hash common.Hash) bool

type PrivateTxStore struct {
	txs       map[common.Hash]time.Time // tx hash to last updated time
	firstSeen map[common.Hash]time.Time // tx hash to first added time, for privateTxMaxAge
	mu        sync.RWMutex

	chainEventSubFn func(ch chan<- core.ChainEvent) event.Subscription
	txPoolChecker   TxPoolChecker
	// releaseAtTTL drops markers past privateTxTTL even while the transaction
	// is held. Relays set it: once a block producer drops a relayed
	// transaction, nothing resends it, so public gossip is its way in.
	releaseAtTTL bool

	// metrics
	txsAdded   atomic.Uint64
	txsPurged  atomic.Uint64 // deleted by an explicit call
	txsDeleted atomic.Uint64 // deleted because tx got included
	txsExpired atomic.Uint64 // deleted by sweep (txpool eviction or TTL)

	closeCh chan struct{}
}

func NewPrivateTxStore() *PrivateTxStore {
	store := &PrivateTxStore{
		txs:       make(map[common.Hash]time.Time),
		firstSeen: make(map[common.Hash]time.Time),
		closeCh:   make(chan struct{}),
	}
	go store.report()
	go store.sweep()
	return store
}

func (s *PrivateTxStore) Add(hash common.Hash) {
	s.mark(hash)
}

// mark reports whether the marker existed at the instant of refresh.
func (s *PrivateTxStore) mark(hash common.Hash) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	s.txs[hash] = now
	_, existed := s.firstSeen[hash]
	if !existed {
		s.firstSeen[hash] = now
	}
	s.txsAdded.Add(1)
	return existed
}

func (s *PrivateTxStore) Purge(hash common.Hash) {
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.txs, hash)
	delete(s.firstSeen, hash)
	s.txsPurged.Add(1)
}

func (s *PrivateTxStore) IsTxPrivate(hash common.Hash) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if _, ok := s.txs[hash]; ok {
		return true
	}

	return false
}

func (s *PrivateTxStore) cleanupLoop() {
	for {
		if err := s.cleanup(); err != nil {
			log.Debug("Error cleaning up private tx store, restarting", "err", err)
			select {
			case <-s.closeCh:
				return
			case <-time.After(time.Second):
			}
		} else {
			break
		}
	}
}

func (s *PrivateTxStore) cleanup() error {
	if s.chainEventSubFn == nil {
		return fmt.Errorf("private tx store: chain event subscription not set")
	}

	var chainEventCh = make(chan core.ChainEvent)
	chainEventSub := s.chainEventSubFn(chainEventCh)

	for {
		select {
		case event := <-chainEventCh:
			s.mu.Lock()
			deleted := uint64(0)
			for _, tx := range event.Transactions {
				if _, exists := s.txs[tx.Hash()]; exists {
					deleted++
					delete(s.txs, tx.Hash())
					delete(s.firstSeen, tx.Hash())
				}
			}
			s.txsDeleted.Add(deleted)
			s.mu.Unlock()
		case err := <-chainEventSub.Err():
			return err
		case <-s.closeCh:
			chainEventSub.Unsubscribe()
			return nil
		}
	}
}

func (s *PrivateTxStore) SetchainEventSubFn(fn func(ch chan<- core.ChainEvent) event.Subscription) {
	if fn != nil && s.chainEventSubFn == nil {
		s.chainEventSubFn = fn
		go s.cleanupLoop()
	}
}

func (s *PrivateTxStore) SetTxPoolChecker(checker TxPoolChecker) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.txPoolChecker = checker
}

// ReleaseAtTTL makes the sweep remove markers past privateTxTTL even while the
// local txpool or tracker holds the transaction, as relays need.
func (s *PrivateTxStore) ReleaseAtTTL() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.releaseAtTTL = true
}

// sweep periodically removes stale entries from the store. An entry is removed
// when it is older than privateTxGracePeriod and is no longer retained by either
// the local txpool or the local transaction tracker, or when it exceeds the hard
// TTL and is not retained or the store releases markers at the TTL, or
// unconditionally once it exceeds privateTxMaxAge.
func (s *PrivateTxStore) sweep() {
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			s.sweepOnce()
		case <-s.closeCh:
			return
		}
	}
}

// sweepOnce performs one pass of the sweep logic. Extracted from sweep so tests
// can invoke the real eviction logic deterministically without waiting on a ticker.
// The work is performed in three phases to minimise lock contention.
func (s *PrivateTxStore) sweepOnce() {
	s.sweepAt(time.Now())
}

// shouldSweep reports whether the marker for hash, last added at addedAt and
// first added at firstSeen, should be removed as of now. holdPastTTL reports
// whether a held marker may outlive privateTxTTL.
func shouldSweep(checker TxPoolChecker, hash common.Hash, addedAt, firstSeen, now time.Time, holdPastTTL bool) bool {
	age := now.Sub(addedAt)
	switch {
	case now.Sub(firstSeen) > privateTxMaxAge:
		// Resubmissions refresh addedAt, so the cap uses the first-added time.
		return true
	case age > privateTxTTL:
		// Past the hard TTL, keep the marker only while the pool or local
		// tracker still holds the transaction, unless the store releases
		// markers at the TTL.
		return !holdPastTTL || checker == nil || !checker(hash)
	default:
		// Within the TTL, remove it once the pool and tracker have dropped the
		// transaction and the grace period has elapsed.
		return age > privateTxGracePeriod && checker != nil && !checker(hash)
	}
}

// stillExpired reports, with s.mu held, whether a marker chosen from a snapshot
// taken at addedAt should still be removed. A marker refreshed since then is
// kept unless its first add is past privateTxMaxAge; one purged and re-added has
// a new first-added time.
func (s *PrivateTxStore) stillExpired(hash common.Hash, addedAt, now time.Time) bool {
	cur, ok := s.txs[hash]
	if !ok {
		return false
	}
	return cur.Equal(addedAt) || now.Sub(s.firstAdded(hash, cur)) > privateTxMaxAge
}

// firstAdded returns when hash was first added, with s.mu held, falling back to
// updated for an entry without a recorded first-added time.
func (s *PrivateTxStore) firstAdded(hash common.Hash, updated time.Time) time.Time {
	if first, ok := s.firstSeen[hash]; ok {
		return first
	}
	return updated
}

// sweepAt runs one sweep pass as of now.
func (s *PrivateTxStore) sweepAt(now time.Time) {
	type entry struct {
		hash      common.Hash
		addedAt   time.Time
		firstSeen time.Time
	}

	// Snapshot under the read lock.
	s.mu.RLock()
	checker, holdPastTTL := s.txPoolChecker, !s.releaseAtTTL
	entries := make([]entry, 0, len(s.txs))
	for h, t := range s.txs {
		entries = append(entries, entry{h, t, s.firstAdded(h, t)})
	}
	s.mu.RUnlock()

	// Filter transactions without holding lock.
	toDelete := make([]entry, 0)
	for _, entry := range entries {
		if shouldSweep(checker, entry.hash, entry.addedAt, entry.firstSeen, now, holdPastTTL) {
			toDelete = append(toDelete, entry)
		}
	}
	if len(toDelete) == 0 {
		return
	}

	// Delete the entries under write lock, re-checking them since the snapshot.
	expired := uint64(0)
	s.mu.Lock()
	for _, entry := range toDelete {
		if s.stillExpired(entry.hash, entry.addedAt, now) {
			delete(s.txs, entry.hash)
			delete(s.firstSeen, entry.hash)
			expired++
		}
	}
	s.mu.Unlock()
	s.txsExpired.Add(expired)
}

func (s *PrivateTxStore) report() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			s.mu.RLock()
			storeSize := len(s.txs)
			s.mu.RUnlock()
			privateTxStoreSizeGauge.Update(int64(storeSize))
			log.Info("[private-tx-store] stats", "len", storeSize, "added", s.txsAdded.Load(), "purged", s.txsPurged.Load(), "deleted", s.txsDeleted.Load(), "expired", s.txsExpired.Load())
			s.txsAdded.Store(0)
			s.txsPurged.Store(0)
			s.txsDeleted.Store(0)
			s.txsExpired.Store(0)
		case <-s.closeCh:
			return
		}
	}
}

func (s *PrivateTxStore) Close() {
	close(s.closeCh)
}
