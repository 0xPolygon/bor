package bor

import (
	"context"
	"errors"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/stretchr/testify/require"
)

type getCountingDB struct {
	ethdb.KeyValueStore
	gets int
}

type instrumentedSpanRangeDB struct {
	ethdb.KeyValueStore
	mu        sync.Mutex
	puts      int
	putErr    error
	putBlock  <-chan struct{}
	putEnter  chan struct{}
	deleteErr error
}

func (db *instrumentedSpanRangeDB) Put(key, value []byte) error {
	db.mu.Lock()
	db.puts++
	if db.putErr != nil {
		err := db.putErr
		db.putErr = nil
		db.mu.Unlock()
		return err
	}
	block := db.putBlock
	entered := db.putEnter
	db.putBlock = nil
	db.putEnter = nil
	db.mu.Unlock()
	if entered != nil {
		close(entered)
	}
	if block != nil {
		<-block
	}
	return db.KeyValueStore.Put(key, value)
}

func (db *instrumentedSpanRangeDB) Delete(key []byte) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.deleteErr != nil {
		return db.deleteErr
	}
	return db.KeyValueStore.Delete(key)
}

func (db *instrumentedSpanRangeDB) putCount() int {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.puts
}

func (db *instrumentedSpanRangeDB) failNextPut(err error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.putErr = err
}

func (db *instrumentedSpanRangeDB) blockNextPut(block <-chan struct{}) <-chan struct{} {
	db.mu.Lock()
	defer db.mu.Unlock()
	entered := make(chan struct{})
	db.putBlock = block
	db.putEnter = entered
	return entered
}

func spanRangePersistenceState(store *SpanStore) (uint64, bool) {
	store.rangePersistMu.Lock()
	defer store.rangePersistMu.Unlock()
	return store.persistedRangeLatest, store.retryRangePersistence
}

func lastSpanRangePersistenceLog(store *SpanStore) time.Time {
	store.rangePersistLogMu.Lock()
	defer store.rangePersistLogMu.Unlock()
	return store.lastRangePersistLog
}

func (db *getCountingDB) Get(key []byte) ([]byte, error) {
	db.gets++
	return db.KeyValueStore.Get(key)
}

func validTestSpanRangePayload() spanRangeSnapshotPayload {
	return spanRangeSnapshotPayload{
		Version:  spanRangeSnapshotVersion,
		ChainID:  "1337",
		RioBlock: "300",
		LatestID: 3,
		Ranges: []persistedSpanRange{
			{ID: 2, Start: 256, End: 319},
			{ID: 3, Start: 300, End: 363},
		},
	}
}

func encodeTestSpanRangeSnapshot(t *testing.T, payload spanRangeSnapshotPayload) []byte {
	t.Helper()
	checksum, err := spanRangeSnapshotChecksum(payload)
	require.NoError(t, err)
	blob, err := rlp.EncodeToBytes(spanRangeSnapshot{Payload: payload, Checksum: checksum})
	require.NoError(t, err)
	return blob
}

func TestSpanRangePersistenceRestoresAndWarmsIncrementally(t *testing.T) {
	ranges := contiguousRanges(5, 64)
	rio := ranges[3].start
	db := rawdb.NewMemoryDatabase()

	firstClient := newCountingClient(ranges[:5], 0)
	first := NewSpanStore(firstClient, nil, "1337", new(big.Int).SetUint64(rio))
	first.setSpanRangeDatabase(db)
	require.True(t, first.warmSpanRanges(t.Context()))
	require.Positive(t, firstClient.totalCalls())
	first.Close()

	unchangedClient := newCountingClient(ranges[:5], 0)
	unchanged := NewSpanStore(unchangedClient, nil, "1337", new(big.Int).SetUint64(rio))
	unchanged.setSpanRangeDatabase(db)
	require.True(t, unchanged.warmSpanRanges(t.Context()))
	unchanged.Close()
	require.Zero(t, unchangedClient.totalCalls(), "an unchanged restart should not refetch span ranges")

	restartClient := newCountingClient(ranges, 0)
	restarted := NewSpanStore(restartClient, nil, "1337", new(big.Int).SetUint64(rio))
	restarted.setSpanRangeDatabase(db)
	require.True(t, restarted.warmSpanRanges(t.Context()))
	defer restarted.Close()
	require.Equal(t, 1, restartClient.totalCalls(), "only the saved tip validation should be fetched")

	latest, err := restarted.getLatestSpan(t.Context())
	require.NoError(t, err)
	for _, id := range []uint64{3, 4, 5} {
		for _, block := range []uint64{ranges[id].start - 1, ranges[id].start, ranges[id].start + 1} {
			want, ok := highestContaining(ranges, block)
			require.True(t, ok)
			got, err := restarted.spanIdContaining(t.Context(), block, latest)
			require.NoError(t, err, "span %d block %d", id, block)
			require.Equal(t, want, got, "span %d block %d", id, block)
		}
	}
}

func TestSpanRangePersistenceSavesRangesLearnedAfterWarmup(t *testing.T) {
	ranges := contiguousRanges(5, 64)
	rio := ranges[3].start
	db := rawdb.NewMemoryDatabase()
	first := NewSpanStore(newCountingClient(ranges[:5], 0), nil, "1337", new(big.Int).SetUint64(rio))
	first.setSpanRangeDatabase(db)
	require.True(t, first.warmSpanRanges(t.Context()))
	first.stopPollLoop()
	first.setHeimdallClient(newCountingClient(ranges, 0))
	require.NoError(t, first.updateLatestSpan(t.Context()))
	require.Eventually(t, func() bool {
		latest, _ := spanRangePersistenceState(first)
		return latest == 5
	}, time.Second, 10*time.Millisecond)
	first.Close()

	restartClient := newCountingClient(ranges, 0)
	restarted := NewSpanStore(restartClient, nil, "1337", new(big.Int).SetUint64(rio))
	restarted.setSpanRangeDatabase(db)
	require.True(t, restarted.warmSpanRanges(t.Context()))
	require.Zero(t, restartClient.totalCalls())
	restarted.Close()
}

func TestSpanRangePersistenceFillsLatestSpanGap(t *testing.T) {
	ranges := contiguousRanges(6, 64)
	rio := ranges[3].start
	db := rawdb.NewMemoryDatabase()
	store := NewSpanStore(newCountingClient(ranges[:5], 0), nil, "1337", new(big.Int).SetUint64(rio))
	store.stopPollLoop()
	store.setSpanRangeDatabase(db)
	require.True(t, store.warmSpanRanges(t.Context()))

	advancedClient := newCountingClient(ranges, 0)
	store.setHeimdallClient(advancedClient)
	require.NoError(t, store.updateLatestSpan(t.Context()))
	require.Eventually(t, func() bool {
		latest, _ := spanRangePersistenceState(store)
		return latest == 6 && advancedClient.callsFor(5) == 1
	}, time.Second, 10*time.Millisecond)
	require.Equal(t, 1, advancedClient.callsFor(5), "the skipped range should be indexed before persistence")
	require.Equal(t, 1, advancedClient.totalCalls(), "only skipped ranges should be fetched")
	store.Close()

	restartClient := newCountingClient(ranges, 0)
	restarted := NewSpanStore(restartClient, nil, "1337", new(big.Int).SetUint64(rio))
	restarted.setSpanRangeDatabase(db)
	require.True(t, restarted.warmSpanRanges(t.Context()))
	require.Zero(t, restartClient.totalCalls())
	restarted.Close()
}

func TestSpanRangePersistenceGapFetchDoesNotBlockLatestRefresh(t *testing.T) {
	ranges := contiguousRanges(6, 64)
	rio := ranges[3].start
	store := NewSpanStore(newCountingClient(ranges[:5], 0), nil, "1337", new(big.Int).SetUint64(rio))
	store.stopPollLoop()
	store.setSpanRangeDatabase(rawdb.NewMemoryDatabase())
	require.True(t, store.warmSpanRanges(t.Context()))

	advancedClient := newCountingClient(ranges, 10*time.Second)
	advancedClient.entered = make(chan struct{})
	store.setHeimdallClient(advancedClient)
	started := time.Now()
	require.NoError(t, store.updateLatestSpan(t.Context()))
	require.Less(t, time.Since(started), 100*time.Millisecond)
	select {
	case <-advancedClient.entered:
	case <-time.After(time.Second):
		t.Fatal("persistence worker did not start the gap fetch")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	require.NoError(t, store.updateLatestSpan(ctx))
	store.Close()
}

func TestSpanRangePersistenceWriteDoesNotBlockLatestRefresh(t *testing.T) {
	ranges := contiguousRanges(5, 64)
	rio := ranges[3].start
	db := &instrumentedSpanRangeDB{KeyValueStore: rawdb.NewMemoryDatabase()}
	store := NewSpanStore(newCountingClient(ranges[:5], 0), nil, "1337", new(big.Int).SetUint64(rio))
	store.stopPollLoop()
	store.setSpanRangeDatabase(db)
	require.True(t, store.warmSpanRanges(t.Context()))

	writeBlock := make(chan struct{})
	writeEntered := db.blockNextPut(writeBlock)
	store.setHeimdallClient(newCountingClient(ranges, 0))
	require.NoError(t, store.updateLatestSpan(t.Context()))
	select {
	case <-writeEntered:
	case <-time.After(time.Second):
		t.Fatal("persistence worker did not start the database write")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	require.NoError(t, store.updateLatestSpan(ctx))
	require.Less(t, time.Since(started), 100*time.Millisecond)
	close(writeBlock)
	require.Eventually(t, func() bool {
		latest, _ := spanRangePersistenceState(store)
		return latest == 5
	}, time.Second, 10*time.Millisecond)
	store.Close()
}

func TestSpanRangePersistenceRetriesLatestSpanGap(t *testing.T) {
	ranges := contiguousRanges(6, 64)
	rio := ranges[3].start
	db := rawdb.NewMemoryDatabase()
	store := NewSpanStore(newCountingClient(ranges[:5], 0), nil, "1337", new(big.Int).SetUint64(rio))
	store.stopPollLoop()
	store.setSpanRangeDatabase(db)
	require.True(t, store.warmSpanRanges(t.Context()))

	advancedClient := newCountingClient(ranges, 0)
	advancedClient.fail = map[uint64]bool{5: true}
	store.setHeimdallClient(advancedClient)
	require.NoError(t, store.updateLatestSpan(t.Context()))
	require.Eventually(t, func() bool {
		_, retry := spanRangePersistenceState(store)
		return retry && !lastSpanRangePersistenceLog(store).IsZero()
	}, time.Second, 10*time.Millisecond)
	advancedClient.mu.Lock()
	advancedClient.fail[5] = false
	advancedClient.mu.Unlock()
	require.NoError(t, store.updateLatestSpan(t.Context()))
	require.Eventually(t, func() bool {
		latest, retry := spanRangePersistenceState(store)
		return latest == 6 && !retry && advancedClient.callsFor(5) == 2
	}, time.Second, 10*time.Millisecond)
	require.Equal(t, 2, advancedClient.callsFor(5))
	store.Close()

	restartClient := newCountingClient(ranges, 0)
	restarted := NewSpanStore(restartClient, nil, "1337", new(big.Int).SetUint64(rio))
	restarted.setSpanRangeDatabase(db)
	require.True(t, restarted.warmSpanRanges(t.Context()))
	require.Zero(t, restartClient.totalCalls())
	restarted.Close()
}

func TestSpanRangePersistenceRateLimitsErrors(t *testing.T) {
	store := NewSpanStore(nil, nil, "1337", big.NewInt(300))
	defer store.Close()
	store.logRangePersistenceError(errors.New("first"))
	firstLog := lastSpanRangePersistenceLog(store)
	require.False(t, firstLog.IsZero())
	store.logRangePersistenceError(errors.New("second"))
	require.Equal(t, firstLog, lastSpanRangePersistenceLog(store))
}

func TestSpanRangePersistenceKeepsRetryAcrossLaggingLatest(t *testing.T) {
	ranges := contiguousRanges(5, 64)
	rio := ranges[3].start
	db := &instrumentedSpanRangeDB{KeyValueStore: rawdb.NewMemoryDatabase()}
	store := NewSpanStore(newCountingClient(ranges[:5], 0), nil, "1337", new(big.Int).SetUint64(rio))
	store.stopPollLoop()
	store.setSpanRangeDatabase(db)
	require.True(t, store.warmSpanRanges(t.Context()))

	db.failNextPut(errors.New("transient write failure"))
	store.setHeimdallClient(newCountingClient(ranges, 0))
	require.NoError(t, store.updateLatestSpan(t.Context()))
	require.Eventually(t, func() bool {
		_, retry := spanRangePersistenceState(store)
		return retry && db.putCount() == 2
	}, time.Second, 10*time.Millisecond)

	store.setHeimdallClient(newCountingClient(ranges[:5], 0))
	require.NoError(t, store.updateLatestSpan(t.Context()))
	require.Eventually(t, func() bool {
		latest, retry := spanRangePersistenceState(store)
		return latest == 5 && !retry && db.putCount() == 3
	}, time.Second, 10*time.Millisecond, "a lagging response must not lower the queued persistence target")
	store.Close()
}

func TestSpanRangePersistencePlan(t *testing.T) {
	tests := []struct {
		name         string
		latestID     uint64
		persisted    uint64
		attempted    uint64
		hasPersisted bool
		hasAttempted bool
		retrying     bool
		wantPersist  bool
		wantGapBase  uint64
		wantFillGap  bool
	}{
		{name: "disabled", latestID: 5},
		{name: "at persisted tip", latestID: 4, persisted: 4, hasPersisted: true, retrying: true},
		{name: "already attempted latest", latestID: 5, persisted: 4, attempted: 5, hasPersisted: true, hasAttempted: true},
		{name: "new persisted range", latestID: 5, persisted: 4, attempted: 4, hasPersisted: true, hasAttempted: true, wantPersist: true, wantGapBase: 4, wantFillGap: true},
		{name: "retry initial write", latestID: 6, attempted: 4, hasAttempted: true, retrying: true, wantPersist: true, wantGapBase: 4, wantFillGap: true},
		{name: "retry without attempt", latestID: 1, retrying: true, wantPersist: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := NewSpanStore(nil, nil, "1337", big.NewInt(300))
			defer store.Close()
			store.persistedRangeLatest = test.persisted
			store.attemptedRangeLatest = test.attempted
			store.hasPersistedRanges = test.hasPersisted
			store.hasAttemptedRangeLatest = test.hasAttempted
			store.retryRangePersistence = test.retrying
			persist, gapBase, fillGap := store.latestRangePersistencePlan(test.latestID)
			require.Equal(t, test.wantPersist, persist)
			require.Equal(t, test.wantGapBase, gapBase)
			require.Equal(t, test.wantFillGap, fillGap)
		})
	}
}

func TestSpanRangePersistenceSkipsAlreadyPersistedLatest(t *testing.T) {
	ranges := contiguousRanges(5, 64)
	rio := ranges[3].start
	db := &instrumentedSpanRangeDB{KeyValueStore: rawdb.NewMemoryDatabase()}
	store := NewSpanStore(newCountingClient(ranges, 0), nil, "1337", new(big.Int).SetUint64(rio))
	store.setSpanRangeDatabase(db)
	require.True(t, store.warmSpanRanges(t.Context()))
	require.Equal(t, 1, db.putCount())
	require.NoError(t, store.persistSpanRangeSnapshot(uint64(len(ranges)-1)))
	require.Equal(t, 1, db.putCount())
	store.Close()
}

func TestSpanRangePersistenceRetriesFailedInitialWrite(t *testing.T) {
	ranges := contiguousRanges(6, 64)
	rio := ranges[3].start
	db := &instrumentedSpanRangeDB{
		KeyValueStore: rawdb.NewMemoryDatabase(),
		putErr:        errors.New("transient write failure"),
	}
	store := NewSpanStore(newCountingClient(ranges[:5], 0), nil, "1337", new(big.Int).SetUint64(rio))
	store.stopPollLoop()
	store.setSpanRangeDatabase(db)
	require.True(t, store.warmSpanRanges(t.Context()))
	require.Equal(t, 1, db.putCount())
	_, retry := spanRangePersistenceState(store)
	require.True(t, retry)

	store.setHeimdallClient(newCountingClient(ranges[:6], 0))
	require.NoError(t, store.updateLatestSpan(t.Context()))
	require.Eventually(t, func() bool { return db.putCount() == 2 }, time.Second, 10*time.Millisecond, "the next latest-span refresh should retry the failed write")
	store.Close()

	restartClient := newCountingClient(ranges[:6], 0)
	restarted := NewSpanStore(restartClient, nil, "1337", new(big.Int).SetUint64(rio))
	restarted.setSpanRangeDatabase(db)
	require.True(t, restarted.warmSpanRanges(t.Context()))
	require.Zero(t, restartClient.totalCalls())
	restarted.Close()
}

func TestSpanRangePersistenceFillsGapAfterFailedInitialWrite(t *testing.T) {
	ranges := contiguousRanges(6, 64)
	rio := ranges[3].start
	db := &instrumentedSpanRangeDB{
		KeyValueStore: rawdb.NewMemoryDatabase(),
		putErr:        errors.New("transient write failure"),
	}
	store := NewSpanStore(newCountingClient(ranges[:5], 0), nil, "1337", new(big.Int).SetUint64(rio))
	store.stopPollLoop()
	store.setSpanRangeDatabase(db)
	require.True(t, store.warmSpanRanges(t.Context()))
	_, retry := spanRangePersistenceState(store)
	require.True(t, retry)

	advancedClient := newCountingClient(ranges, 0)
	store.setHeimdallClient(advancedClient)
	require.NoError(t, store.updateLatestSpan(t.Context()))
	require.Eventually(t, func() bool {
		latest, _ := spanRangePersistenceState(store)
		return latest == 6 && db.putCount() == 2
	}, time.Second, 10*time.Millisecond)
	require.Equal(t, 1, advancedClient.callsFor(5))
	require.Equal(t, 2, db.putCount())
	store.Close()

	restartClient := newCountingClient(ranges, 0)
	restarted := NewSpanStore(restartClient, nil, "1337", new(big.Int).SetUint64(rio))
	restarted.setSpanRangeDatabase(db)
	require.True(t, restarted.warmSpanRanges(t.Context()))
	require.Zero(t, restartClient.totalCalls())
	restarted.Close()
}

func TestSpanRangePersistenceIndexesCachedLatestDuringWarmup(t *testing.T) {
	ranges := contiguousRanges(5, 64)
	rio := ranges[3].start
	client := newCountingClient(ranges, 0)
	store := NewSpanStore(nil, nil, "1337", new(big.Int).SetUint64(rio))
	store.latestSpanCache.Store(client.latestSpan)
	store.setHeimdallClient(client)
	store.setSpanRangeDatabase(rawdb.NewMemoryDatabase())
	require.True(t, store.warmSpanRanges(t.Context()))
	require.Equal(t, 3, client.totalCalls())
	store.Close()
}

func TestSpanRangePersistenceStaysDisabledWithoutDatabase(t *testing.T) {
	store := NewSpanStore(nil, nil, "1337", big.NewInt(300))
	store.indexLatestSpanRange(makeTestSpan(3, 300, 363, "0x0000000000000000000000000000000000001003"))
	require.Empty(t, store.spanRanges)
	store.Close()
}

func TestSpanRangePersistenceRestoresWithRioAtGenesis(t *testing.T) {
	ranges := contiguousRanges(5, 64)
	db := rawdb.NewMemoryDatabase()
	firstClient := newCountingClient(ranges, 0)
	first := NewSpanStore(firstClient, nil, "1337", new(big.Int))
	first.setSpanRangeDatabase(db)
	require.True(t, first.warmSpanRanges(t.Context()))
	require.Equal(t, len(ranges)-1, firstClient.totalCalls())
	first.Close()

	restartClient := newCountingClient(ranges, 0)
	restarted := NewSpanStore(restartClient, nil, "1337", new(big.Int))
	restarted.setSpanRangeDatabase(db)
	require.True(t, restarted.warmSpanRanges(t.Context()))
	require.Zero(t, restartClient.totalCalls())
	restarted.Close()
}

func TestSpanRangePersistenceRejectsStaleOlderSnapshot(t *testing.T) {
	ranges := contiguousRanges(5, 64)
	rio := ranges[3].start
	db := rawdb.NewMemoryDatabase()
	first := NewSpanStore(newCountingClient(ranges[:5], 0), nil, "1337", new(big.Int).SetUint64(rio))
	first.setSpanRangeDatabase(db)
	require.True(t, first.warmSpanRanges(t.Context()))
	first.Close()

	changed := append([]testSpanRange(nil), ranges...)
	changed[4] = testSpanRange{start: ranges[4].start + 1, end: ranges[4].end + 1}
	restarted := NewSpanStore(newCountingClient(changed, 0), nil, "1337", new(big.Int).SetUint64(rio))
	restarted.setSpanRangeDatabase(db)
	require.True(t, restarted.warmSpanRanges(t.Context()))
	require.Equal(t, spanRange{start: changed[4].start, end: changed[4].end}, restarted.spanRanges[4])
	restarted.Close()
}

func TestSpanRangePersistenceRecoversSavedTipFetchPanic(t *testing.T) {
	ranges := contiguousRanges(5, 64)
	rio := ranges[3].start
	db := rawdb.NewMemoryDatabase()
	first := NewSpanStore(newCountingClient(ranges[:5], 0), nil, "1337", new(big.Int).SetUint64(rio))
	first.setSpanRangeDatabase(db)
	require.True(t, first.warmSpanRanges(t.Context()))
	first.Close()

	client := &faultyClient{dynamicHeimdallClient: newLookupClient(ranges), panics: true}
	restarted := NewSpanStore(client, nil, "1337", new(big.Int).SetUint64(rio))
	restarted.setSpanRangeDatabase(db)
	var completed bool
	require.NotPanics(t, func() { completed = restarted.warmSpanRanges(t.Context()) })
	require.False(t, completed)
	require.NotNil(t, restarted.pendingRangeSnapshot, "failed validation must remain retryable")
	restarted.Close()
}

func TestSpanRangePersistenceFallsBackForCorruptSnapshot(t *testing.T) {
	ranges := contiguousRanges(5, 64)
	rio := ranges[3].start
	db := rawdb.NewMemoryDatabase()

	first := NewSpanStore(newCountingClient(ranges, 0), nil, "1337", new(big.Int).SetUint64(rio))
	first.setSpanRangeDatabase(db)
	require.True(t, first.warmSpanRanges(t.Context()))
	first.Close()
	require.NoError(t, db.Put(spanRangeSnapshotKey("1337", new(big.Int).SetUint64(rio)), []byte("corrupt")))

	client := newCountingClient(ranges, 0)
	restarted := NewSpanStore(client, nil, "1337", new(big.Int).SetUint64(rio))
	restarted.setSpanRangeDatabase(db)
	require.True(t, restarted.warmSpanRanges(t.Context()))
	restarted.Close()
	require.Equal(t, 3, client.totalCalls(), "corrupt snapshot should fall back to the full post-Rio walk")
}

func TestSpanRangePersistenceRejectsNewerSnapshot(t *testing.T) {
	ranges := contiguousRanges(5, 64)
	rio := ranges[3].start
	db := rawdb.NewMemoryDatabase()

	first := NewSpanStore(newCountingClient(ranges, 0), nil, "1337", new(big.Int).SetUint64(rio))
	first.setSpanRangeDatabase(db)
	require.True(t, first.warmSpanRanges(t.Context()))
	first.Close()

	client := newCountingClient(ranges[:5], 0)
	restarted := NewSpanStore(client, nil, "1337", new(big.Int).SetUint64(rio))
	restarted.setSpanRangeDatabase(db)
	require.True(t, restarted.warmSpanRanges(t.Context()))
	restarted.Close()
	require.Equal(t, 2, client.totalCalls(), "snapshot ahead of Heimdall should be ignored")
}

func TestSpanRangePersistenceIsKeyedByChainAndRio(t *testing.T) {
	ranges := contiguousRanges(5, 64)
	rio := ranges[3].start
	db := rawdb.NewMemoryDatabase()

	first := NewSpanStore(newCountingClient(ranges, 0), nil, "1337", new(big.Int).SetUint64(rio))
	first.setSpanRangeDatabase(db)
	require.True(t, first.warmSpanRanges(t.Context()))
	first.Close()

	tests := []struct {
		name      string
		chainID   string
		rio       uint64
		wantCalls int
	}{
		{name: "chain", chainID: "other-chain", rio: rio, wantCalls: 3},
		{name: "Rio", chainID: "1337", rio: rio + 1, wantCalls: 2},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := newCountingClient(ranges, 0)
			restarted := NewSpanStore(client, nil, test.chainID, new(big.Int).SetUint64(test.rio))
			restarted.setSpanRangeDatabase(db)
			require.True(t, restarted.warmSpanRanges(t.Context()))
			restarted.Close()
			require.Equal(t, test.wantCalls, client.totalCalls())
		})
	}
}

func TestSpanRangePersistencePurgeDeletesSnapshot(t *testing.T) {
	ranges := contiguousRanges(5, 64)
	rio := new(big.Int).SetUint64(ranges[3].start)
	db := rawdb.NewMemoryDatabase()
	store := NewSpanStore(newCountingClient(ranges, 0), nil, "1337", rio)
	store.setSpanRangeDatabase(db)
	require.True(t, store.warmSpanRanges(t.Context()))

	key := spanRangeSnapshotKey("1337", rio)
	present, err := db.Has(key)
	require.NoError(t, err)
	require.True(t, present)
	store.PurgeCache()
	present, err = db.Has(key)
	require.NoError(t, err)
	require.False(t, present)
	store.Close()
}

func TestSpanRangePersistenceDeleteError(t *testing.T) {
	deleteErr := errors.New("delete failed")
	db := &instrumentedSpanRangeDB{KeyValueStore: rawdb.NewMemoryDatabase(), deleteErr: deleteErr}
	store := NewSpanStore(nil, nil, "1337", big.NewInt(300))
	store.setSpanRangeDatabase(db)
	require.ErrorIs(t, store.deleteSpanRangeSnapshot(), deleteErr)
	store.Close()
}

func TestSpanRangePersistenceDecodeValidation(t *testing.T) {
	rio := big.NewInt(300)
	valid := validTestSpanRangePayload()
	decoded, err := decodeSpanRangeSnapshot(encodeTestSpanRangeSnapshot(t, valid), "1337", rio)
	require.NoError(t, err)
	require.Equal(t, valid, decoded.Payload)
	oneBlock := validTestSpanRangePayload()
	oneBlock.Ranges[0].Start = oneBlock.Ranges[0].End
	_, err = decodeSpanRangeSnapshot(encodeTestSpanRangeSnapshot(t, oneBlock), "1337", rio)
	require.NoError(t, err)

	tests := []struct {
		name   string
		mutate func(*spanRangeSnapshotPayload)
	}{
		{name: "version", mutate: func(p *spanRangeSnapshotPayload) { p.Version++ }},
		{name: "chain", mutate: func(p *spanRangeSnapshotPayload) { p.ChainID = "other" }},
		{name: "Rio", mutate: func(p *spanRangeSnapshotPayload) { p.RioBlock = "301" }},
		{name: "empty", mutate: func(p *spanRangeSnapshotPayload) { p.Ranges = nil }},
		{name: "reversed range", mutate: func(p *spanRangeSnapshotPayload) { p.Ranges[0].Start = p.Ranges[0].End + 1 }},
		{name: "non-consecutive", mutate: func(p *spanRangeSnapshotPayload) { p.Ranges[1].ID++ }},
		{name: "latest mismatch", mutate: func(p *spanRangeSnapshotPayload) { p.LatestID++ }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			payload := validTestSpanRangePayload()
			test.mutate(&payload)
			_, err := decodeSpanRangeSnapshot(encodeTestSpanRangeSnapshot(t, payload), "1337", rio)
			require.Error(t, err)
		})
	}

	_, err = decodeSpanRangeSnapshot([]byte("not RLP"), "1337", rio)
	require.ErrorContains(t, err, "expected input list")
	_, err = decodeSpanRangeSnapshot(make([]byte, maxSpanRangeSnapshotSize+1), "1337", rio)
	require.EqualError(t, err, "span range snapshot is too large")
	_, err = decodeSpanRangeSnapshot(make([]byte, maxSpanRangeSnapshotSize), "1337", rio)
	require.Error(t, err)
	require.NotEqual(t, "span range snapshot is too large", err.Error())
	tooMany := validTestSpanRangePayload()
	tooMany.Ranges = make([]persistedSpanRange, maxSpanRangeSnapshotItems+1)
	require.EqualError(t, validateSpanRangeSnapshot(spanRangeSnapshot{Payload: tooMany}, "1337", rio), "invalid span range snapshot length")
	maxItems := validTestSpanRangePayload()
	maxItems.Ranges = make([]persistedSpanRange, maxSpanRangeSnapshotItems)
	require.EqualError(t, validateSpanRangeSnapshot(spanRangeSnapshot{Payload: maxItems}, "1337", rio), "invalid span range snapshot checksum")
	checksum, err := spanRangeSnapshotChecksum(valid)
	require.NoError(t, err)
	checksum[0] ^= 0xff
	blob, err := rlp.EncodeToBytes(spanRangeSnapshot{Payload: valid, Checksum: checksum})
	require.NoError(t, err)
	_, err = decodeSpanRangeSnapshot(blob, "1337", rio)
	require.Error(t, err)
}

func TestSpanRangePersistenceRestoreValidation(t *testing.T) {
	tests := []struct {
		name        string
		mutate      func(*spanRangeSnapshotPayload)
		latestID    uint64
		latestStart uint64
		latestEnd   uint64
		wantRanges  int
	}{
		{name: "valid", latestID: 3, latestStart: 300, latestEnd: 363, wantRanges: 2},
		{name: "older snapshot", latestID: 4, latestStart: 364, latestEnd: 427, wantRanges: 2},
		{name: "ahead", latestID: 2, latestStart: 256, latestEnd: 319},
		{name: "first is post Rio", latestID: 3, latestStart: 300, latestEnd: 363, mutate: func(p *spanRangeSnapshotPayload) { p.Ranges[0].Start = 300 }},
		{name: "later is pre Rio", latestID: 3, latestStart: 299, latestEnd: 363, mutate: func(p *spanRangeSnapshotPayload) { p.Ranges[1].Start = 299 }},
		{name: "latest range mismatch", latestID: 3, latestStart: 301, latestEnd: 363},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			payload := validTestSpanRangePayload()
			if test.mutate != nil {
				test.mutate(&payload)
			}
			store := NewSpanStore(nil, nil, "1337", big.NewInt(300))
			store.pendingRangeSnapshot = &spanRangeSnapshot{Payload: payload}
			store.restoreSpanRangeSnapshot(test.latestID, test.latestStart, test.latestEnd)
			require.Len(t, store.spanRanges, test.wantRanges)
			require.Nil(t, store.pendingRangeSnapshot)
			store.Close()
		})
	}

	store := NewSpanStore(nil, nil, "1337", big.NewInt(300))
	store.spanRanges = map[uint64]spanRange{2: {start: 1, end: 2}}
	store.pendingRangeSnapshot = &spanRangeSnapshot{Payload: validTestSpanRangePayload()}
	store.restoreSpanRangeSnapshot(3, 300, 363)
	require.Equal(t, spanRange{start: 1, end: 2}, store.spanRanges[2], "a live range must not be overwritten")
	require.Equal(t, spanRange{start: 300, end: 363}, store.spanRanges[3])
	store.Close()
}

func TestSpanRangePersistenceSnapshotPayloadErrors(t *testing.T) {
	store := NewSpanStore(nil, nil, "1337", big.NewInt(300))
	defer store.Close()
	require.NoError(t, store.persistSpanRangeSnapshot(0), "persistence without a database is a no-op")

	store.spanRanges = map[uint64]spanRange{1: {start: 300, end: 363}}
	_, err := store.snapshotPayload(2)
	require.EqualError(t, err, "span range 2 is missing")
	store.rangeDB = rawdb.NewMemoryDatabase()
	store.rangeDBKey = []byte("snapshot")
	require.EqualError(t, store.persistSpanRangeSnapshot(2), "span range 2 is missing")

	store.spanRanges = map[uint64]spanRange{0: {start: 300, end: 363}}
	_, err = store.snapshotPayload(0)
	require.EqualError(t, err, "span range snapshot does not reach pre-Rio history")

	require.Nil(t, spanRangeSnapshotKey("1337", nil))
	nilRioStore := NewSpanStore(nil, nil, "1337", nil)
	nilRioStore.setSpanRangeDatabase(rawdb.NewMemoryDatabase())
	require.Nil(t, nilRioStore.rangeDB)
	nilRioStore.Close()

	emptyDB := &getCountingDB{KeyValueStore: rawdb.NewMemoryDatabase()}
	emptyStore := NewSpanStore(nil, nil, "1337", big.NewInt(300))
	emptyStore.setSpanRangeDatabase(emptyDB)
	require.Zero(t, emptyDB.gets, "a missing snapshot should not be read")
	emptyStore.Close()
}

func TestSpanRangePersistenceEncodeErrors(t *testing.T) {
	original := encodeSpanRangeRLP
	t.Cleanup(func() { encodeSpanRangeRLP = original })
	encodeErr := errors.New("encode failed")
	encodeSpanRangeRLP = func(any) ([]byte, error) { return nil, encodeErr }
	_, err := spanRangeSnapshotChecksum(validTestSpanRangePayload())
	require.ErrorIs(t, err, encodeErr)

	store := NewSpanStore(nil, nil, "1337", big.NewInt(300))
	defer store.Close()
	store.rangeDB = rawdb.NewMemoryDatabase()
	store.rangeDBKey = []byte("snapshot")
	store.spanRanges = map[uint64]spanRange{
		2: {start: 256, end: 319},
		3: {start: 300, end: 363},
	}
	require.ErrorIs(t, store.persistSpanRangeSnapshot(3), encodeErr)

	calls := 0
	encodeSpanRangeRLP = func(value any) ([]byte, error) {
		calls++
		if calls == 2 {
			return nil, encodeErr
		}
		return original(value)
	}
	store.hasAttemptedRangeLatest = false
	require.ErrorIs(t, store.persistSpanRangeSnapshot(3), encodeErr)

	calls = 0
	encodeSpanRangeRLP = func(value any) ([]byte, error) {
		calls++
		if calls == 1 {
			return nil, encodeErr
		}
		return original(value)
	}
	store.hasAttemptedRangeLatest = false
	require.ErrorIs(t, store.persistSpanRangeSnapshot(3), encodeErr)

	calls = 0
	encodeSpanRangeRLP = func(value any) ([]byte, error) {
		calls++
		if calls == 2 {
			return make([]byte, maxSpanRangeSnapshotSize), nil
		}
		return original(value)
	}
	store.hasAttemptedRangeLatest = false
	require.NoError(t, store.persistSpanRangeSnapshot(3))
}

func TestSpanRangePersistenceDoesNotRepeatPermanentFailure(t *testing.T) {
	original := encodeSpanRangeRLP
	t.Cleanup(func() { encodeSpanRangeRLP = original })
	store := NewSpanStore(nil, nil, "1337", big.NewInt(300))
	defer store.Close()
	store.rangeDB = rawdb.NewMemoryDatabase()
	store.rangeDBKey = []byte("snapshot")
	store.spanRanges = map[uint64]spanRange{
		2: {start: 256, end: 319},
		3: {start: 300, end: 363},
	}
	require.NoError(t, store.persistSpanRangeSnapshot(2))

	calls := 0
	encodeSpanRangeRLP = func(value any) ([]byte, error) {
		calls++
		if calls%2 == 0 {
			return make([]byte, maxSpanRangeSnapshotSize+1), nil
		}
		return original(value)
	}
	require.Error(t, store.persistLatestSpanRange(t.Context(), 3))
	require.Equal(t, 2, calls)
	require.NoError(t, store.persistLatestSpanRange(t.Context(), 3))
	require.Equal(t, 2, calls, "a permanent failure should not retry for the same latest span")
}
