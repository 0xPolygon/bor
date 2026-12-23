package relay

import (
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/event"
	"github.com/stretchr/testify/require"
)

// TestNewPrivateTxStore tests store initialization
func TestNewPrivateTxStore(t *testing.T) {
	t.Parallel()

	store := NewPrivateTxStore()
	if store == nil {
		t.Fatal("expected non-nil store")
	}
	defer store.Close()

	require.Empty(t, store.txs, "expected store to be empty initially")
}

// TestPrivateTxStoreOperations tests basic operations of the store
// like adding, purging and reading transactions.
func TestPrivateTxStoreOperations(t *testing.T) {
	t.Parallel()

	store := NewPrivateTxStore()
	defer store.Close()

	// Ensure store is empty initially
	require.Empty(t, store.txs, "expected store to be empty initially")

	// Add a few transactions
	hash1 := common.HexToHash("0x1")
	store.Add(hash1)
	require.Len(t, store.txs, 1, "expected store to have 1 transaction after Add")
	hash2 := common.HexToHash("0x2")
	store.Add(hash2)
	require.Len(t, store.txs, 2, "expected store to have 2 transactions after Add")
	hash3 := common.HexToHash("0x3")
	store.Add(hash3)
	require.Len(t, store.txs, 3, "expected store to have 3 transactions after Add")

	// Ensure metrics are correctly reported
	require.Equal(t, uint64(3), store.txsAdded.Load(), "expected txsAdded metric to be 3")
	require.Equal(t, uint64(0), store.txsPurged.Load(), "expected txsPurged metric to be 0")

	// Query all transactions
	require.True(t, store.IsTxPrivate(hash1), "expected hash1 to be private")
	require.True(t, store.IsTxPrivate(hash2), "expected hash2 to be private")
	require.True(t, store.IsTxPrivate(hash3), "expected hash3 to be private")
	unknownHash := common.HexToHash("0x4")
	require.False(t, store.IsTxPrivate(unknownHash), "expected unknownHash not to be private")

	// Purge
	store.Purge(hash2)
	require.Len(t, store.txs, 2, "expected store to have 2 transactions after Purge")
	require.False(t, store.IsTxPrivate(hash2), "expected hash2 not to be private after Purge")
	require.Equal(t, uint64(1), store.txsPurged.Load(), "expected txsPurged metric to be 1")

	// Purging same hash should not panic
	store.Purge(hash2)
	require.Len(t, store.txs, 2, "expected store to still have 2 transactions after purging non-existent hash")
}

// TestPrivateTxStoreConcurrentOperations tests concurrent operations on the store
func TestPrivateTxStoreConcurrentOperations(t *testing.T) {
	t.Parallel()

	store := NewPrivateTxStore()
	defer store.Close()

	var wg sync.WaitGroup
	numGoroutines := 100
	numOpsPerGoroutine := 100

	// Concurrent adds, checks, and purges
	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < numOpsPerGoroutine; j++ {
				hash := common.BigToHash(big.NewInt(int64(id*numOpsPerGoroutine + j)))

				store.Add(hash)
				require.Equal(t, true, store.IsTxPrivate(hash), "expected hash to be private after Add")
				if j%2 == 0 {
					store.Purge(hash)
					require.Equal(t, false, store.IsTxPrivate(hash), "expected hash not to be private after Purge")
				}
			}
		}(i)
	}

	wg.Wait()
	// Should not panic or race

	require.Equal(t, numGoroutines*numOpsPerGoroutine/2, len(store.txs), "expected total count of private txs to match")
}

// mockChainEventGenerator simulates chain events for testing
type mockChainEventGenerator struct {
	ch  chan core.ChainEvent
	sub *mockSubscription
}

type mockSubscription struct {
	errCh chan error
}

func (s *mockSubscription) Unsubscribe() {
	close(s.errCh)
}

func (s *mockSubscription) Err() <-chan error {
	return s.errCh
}

func newMockChainEventGenerator() *mockChainEventGenerator {
	return &mockChainEventGenerator{
		ch: make(chan core.ChainEvent, 10),
		sub: &mockSubscription{
			errCh: make(chan error),
		},
	}
}

func (m *mockChainEventGenerator) subscribe(ch chan<- core.ChainEvent) event.Subscription {
	// Forward events from our internal channel to the subscriber
	go func() {
		for event := range m.ch {
			ch <- event
		}
	}()
	return m.sub
}

func (m *mockChainEventGenerator) sendEvent(event core.ChainEvent) {
	m.ch <- event
}

func (m *mockChainEventGenerator) close() {
	close(m.ch)
}

// TestPrivateTxStoreCleanup tests automatic cleanup of store on
// receiving new chain events via subscription.
func TestPrivateTxStoreCleanup(t *testing.T) {
	t.Parallel()

	store := NewPrivateTxStore()
	defer store.Close()

	// Check that there's no subscription initially
	require.Nil(t, store.chainEventSubFn, "chainEventSubFn should be nil initially")

	// Explicitly start cleanup process without setting the chain event subscription function
	err := store.cleanup()
	require.Error(t, err, "expected error when doing cleanup without chain event subscription function")

	// Create mock chain event generator
	mockGen := newMockChainEventGenerator()
	defer mockGen.close()

	// Set the chain event subscription function to start cleanup routine
	// in background.
	store.SetchainEventSubFn(mockGen.subscribe)

	// Create some mock transactions
	tx1 := types.NewTransaction(1, common.Address{}, nil, 0, nil, nil)
	tx2 := types.NewTransaction(2, common.Address{}, nil, 0, nil, nil)
	tx3 := types.NewTransaction(3, common.Address{}, nil, 0, nil, nil)
	store.Add(tx1.Hash())
	store.Add(tx2.Hash())
	store.Add(tx3.Hash())

	require.Equal(t, true, store.IsTxPrivate(tx1.Hash()), "expected tx1 to be in store")
	require.Equal(t, true, store.IsTxPrivate(tx2.Hash()), "expected tx2 to be in store")
	require.Equal(t, true, store.IsTxPrivate(tx3.Hash()), "expected tx3 to be in store")

	// Create a chain event including some transactions
	tx4 := types.NewTransaction(4, common.Address{}, nil, 0, nil, nil)
	mockGen.sendEvent(core.ChainEvent{
		Transactions: types.Transactions{tx2, tx4},
	})

	// Give the cleanup goroutine time to process
	time.Sleep(100 * time.Millisecond)

	// Confirm that tx2 is removed from the store
	require.Equal(t, false, store.IsTxPrivate(tx2.Hash()), "expected tx2 to be removed from store")
	store.mu.RLock()
	require.NotContains(t, store.firstSeen, tx2.Hash(), "expected tx2's first-seen time to be removed")
	store.mu.RUnlock()

	// Confirm that tx1 and tx3 are still present
	require.Equal(t, true, store.IsTxPrivate(tx1.Hash()), "expected tx1 to still be in store")
	require.Equal(t, true, store.IsTxPrivate(tx3.Hash()), "expected tx3 to still be in store")

	// Ensure metrics are correctly reported
	require.Equal(t, uint64(1), store.txsDeleted.Load(), "expected txsDeleted metric to be 1")
}

// TestPrivateTxStoreSweepTxPoolCheck tests that the sweep removes entries
// that are no longer in the txpool (after the grace period).
func TestPrivateTxStoreSweepTxPoolCheck(t *testing.T) {
	t.Parallel()

	store := NewPrivateTxStore()
	defer store.Close()

	hash1 := common.HexToHash("0x1") // in pool
	hash2 := common.HexToHash("0x2") // NOT in pool, past grace period
	hash3 := common.HexToHash("0x3") // NOT in pool, but too fresh (within grace period)

	store.Add(hash1)
	store.Add(hash2)
	store.Add(hash3)

	// Backdate hash1 and hash2 past the grace period
	store.mu.Lock()
	store.txs[hash1] = time.Now().Add(-(privateTxGracePeriod + time.Minute))
	store.txs[hash2] = time.Now().Add(-(privateTxGracePeriod + time.Minute))
	// hash3 stays fresh (within grace period)
	store.mu.Unlock()

	// Set txpool checker: only hash1 is in the pool
	poolSet := map[common.Hash]bool{hash1: true}
	store.SetTxPoolChecker(func(hash common.Hash) bool {
		return poolSet[hash]
	})

	// Exercise the actual sweep code path used by the background goroutine
	store.sweepOnce()

	require.True(t, store.IsTxPrivate(hash1), "hash1 should remain (still in pool)")
	require.False(t, store.IsTxPrivate(hash2), "hash2 should be removed (not in pool, past grace)")
	require.True(t, store.IsTxPrivate(hash3), "hash3 should remain (within grace period)")
	require.Equal(t, uint64(1), store.txsExpired.Load(), "expected 1 txsExpired")
}

// TestPrivateTxStoreSweepTTL tests that the sweep goroutine removes entries
// older than the TTL.
func TestPrivateTxStoreSweepTTL(t *testing.T) {
	t.Parallel()

	store := NewPrivateTxStore()
	defer store.Close()

	hash1 := common.HexToHash("0x1")
	hash2 := common.HexToHash("0x2")
	hash3 := common.HexToHash("0x3")

	store.Add(hash1)
	store.Add(hash2)
	store.Add(hash3)

	// Manually backdate hash1 and hash2 to be older than TTL
	store.mu.Lock()
	store.txs[hash1] = time.Now().Add(-(privateTxTTL + time.Minute))
	store.txs[hash2] = time.Now().Add(-(privateTxTTL + 2*time.Minute))
	// hash3 stays fresh
	store.mu.Unlock()

	// Exercise the actual sweep code path used by the background goroutine
	store.sweepOnce()

	require.False(t, store.IsTxPrivate(hash1), "hash1 should be removed after TTL")
	require.False(t, store.IsTxPrivate(hash2), "hash2 should be removed after TTL")
	require.True(t, store.IsTxPrivate(hash3), "hash3 should still be present (not expired)")
	require.Equal(t, uint64(2), store.txsExpired.Load(), "expected 2 txsExpired")
}

// TestPrivateTxStoreSweepTTLRetained checks that the hard TTL does not release a
// transaction the pool or local tracker still holds, up to privateTxMaxAge from
// when it was first added, however often it is resubmitted.
func TestPrivateTxStoreSweepTTLRetained(t *testing.T) {
	t.Parallel()

	store := NewPrivateTxStore()
	defer store.Close()

	held := common.HexToHash("0x1")
	heldAtMaxAge := common.HexToHash("0x2")
	heldTooLong := common.HexToHash("0x3")
	released := common.HexToHash("0x4")
	atGrace := common.HexToHash("0x5")
	store.SetTxPoolChecker(func(hash common.Hash) bool { return hash != released && hash != atGrace })

	now := time.Now()
	store.mu.Lock()
	store.txs[held] = now.Add(-(privateTxTTL + time.Minute))
	store.firstSeen[heldAtMaxAge] = now.Add(-privateTxMaxAge)
	store.firstSeen[heldTooLong] = now.Add(-(privateTxMaxAge + time.Nanosecond))
	store.txs[released] = now.Add(-(privateTxTTL + time.Minute))
	store.txs[atGrace] = now.Add(-privateTxGracePeriod)
	store.mu.Unlock()

	// Resubmitting refreshes the last-updated time but keeps the first-added one.
	store.Add(heldAtMaxAge)
	store.Add(heldTooLong)
	require.Equal(t, now.Add(-(privateTxMaxAge + time.Nanosecond)), store.firstSeen[heldTooLong])

	store.sweepAt(now)

	require.True(t, store.IsTxPrivate(held), "a held transaction must stay private past the hard TTL")
	require.True(t, store.IsTxPrivate(heldAtMaxAge), "a held transaction stays private up to privateTxMaxAge")
	require.False(t, store.IsTxPrivate(heldTooLong), "resubmission must not extend privateTxMaxAge")
	require.False(t, store.IsTxPrivate(released), "a released transaction must be removed after the hard TTL")
	require.True(t, store.IsTxPrivate(atGrace), "a released transaction is kept up to the grace period")
	require.NotContains(t, store.firstSeen, heldTooLong)

	store.Purge(heldAtMaxAge)
	require.NotContains(t, store.firstSeen, heldAtMaxAge)
}

// TestPrivateTxStoreSweepCapIgnoresRefresh checks that a retry between the
// sweep's snapshot and its delete phase can't keep a marker past privateTxMaxAge,
// while a marker purged and re-added in that window is kept.
func TestPrivateTxStoreSweepCapIgnoresRefresh(t *testing.T) {
	t.Parallel()

	store := NewPrivateTxStore()
	defer store.Close()

	refreshed := common.HexToHash("0x1")
	readded := common.HexToHash("0x2")
	atCap := common.HexToHash("0x3")
	purged := common.HexToHash("0x4")
	trigger := common.HexToHash("0x5")

	now := time.Now()
	store.mu.Lock()
	for _, hash := range []common.Hash{refreshed, readded} {
		store.txs[hash] = now.Add(-time.Minute)
		store.firstSeen[hash] = now.Add(-(privateTxMaxAge + time.Minute))
	}
	// Dropped by the pool, so chosen for removal, but refreshed before deletion
	// exactly at privateTxMaxAge.
	store.txs[atCap] = now.Add(-(privateTxGracePeriod + time.Minute))
	store.firstSeen[atCap] = now.Add(-privateTxMaxAge)
	store.txs[purged] = now.Add(-(privateTxGracePeriod + time.Minute))
	store.txs[trigger] = now.Add(-(privateTxGracePeriod + time.Minute))
	store.mu.Unlock()

	// The checker runs after the snapshot and before the delete phase.
	store.SetTxPoolChecker(func(hash common.Hash) bool {
		if hash == trigger {
			store.Add(refreshed)
			store.Purge(readded)
			store.Add(readded)
			store.Add(atCap)
			store.Purge(purged)
		}
		return hash != atCap && hash != purged
	})
	store.sweepAt(now)

	require.False(t, store.IsTxPrivate(refreshed), "a retry must not keep a marker past privateTxMaxAge")
	require.True(t, store.IsTxPrivate(readded), "a re-added marker starts a new privateTxMaxAge")
	require.True(t, store.IsTxPrivate(atCap), "a refreshed marker is kept up to privateTxMaxAge")
	require.True(t, store.IsTxPrivate(trigger))
	require.Equal(t, uint64(1), store.txsExpired.Load(), "only the capped marker expires; the purged one is already gone")
}

// TestPrivateTxStoreSetTxPoolChecker tests the SetTxPoolChecker method.
func TestPrivateTxStoreSetTxPoolChecker(t *testing.T) {
	t.Parallel()

	store := NewPrivateTxStore()
	defer store.Close()

	require.Nil(t, store.txPoolChecker, "txPoolChecker should be nil initially")

	checker := func(hash common.Hash) bool { return true }
	store.SetTxPoolChecker(checker)
	require.NotNil(t, store.txPoolChecker, "txPoolChecker should be set after calling SetTxPoolChecker")
}

// TestPrivateTxStoreReleaseAtTTL checks that a relay's store releases held
// markers at the hard TTL, while a block producer's store keeps them.
func TestPrivateTxStoreReleaseAtTTL(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		relay     bool
		wantHeld  bool
		wantAtTTL bool
	}{
		{"relay", true, false, true},
		{"block producer", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rs := Init(false, tc.relay, false, !tc.relay, nil)
			defer rs.Close()
			store := rs.privateTxStore
			store.SetTxPoolChecker(func(common.Hash) bool { return true })

			pastTTL := common.HexToHash("0x1")
			atTTL := common.HexToHash("0x2")
			now := time.Now()
			store.mu.Lock()
			store.txs[pastTTL] = now.Add(-(privateTxTTL + time.Minute))
			store.txs[atTTL] = now.Add(-privateTxTTL)
			store.mu.Unlock()

			store.sweepAt(now)

			require.Equal(t, tc.wantHeld, store.IsTxPrivate(pastTTL))
			require.Equal(t, tc.wantAtTTL, store.IsTxPrivate(atTTL))
		})
	}
}

// TestPrivateTxStoreAddRecordsFirstSeen checks that the first Add records the
// first-added time and a later Add keeps it, so the cap applies from the first
// submission.
func TestPrivateTxStoreAddRecordsFirstSeen(t *testing.T) {
	t.Parallel()

	store := NewPrivateTxStore()
	defer store.Close()
	store.SetTxPoolChecker(func(common.Hash) bool { return true })

	hash := common.HexToHash("0x1")
	store.Add(hash)
	store.mu.RLock()
	first, ok := store.firstSeen[hash]
	store.mu.RUnlock()
	require.True(t, ok, "the first add records the first-added time")

	store.Add(hash)
	store.sweepAt(first.Add(privateTxMaxAge + time.Second))
	require.False(t, store.IsTxPrivate(hash), "a refresh must not restart the cap")
}
