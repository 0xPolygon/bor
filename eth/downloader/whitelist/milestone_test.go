package whitelist

import (
	"math"
	"math/big"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb"
)

func TestPurgeAfter(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	svc := NewService(db, false, 0)

	m, ok := svc.milestoneService.(*milestone)
	if !ok {
		t.Fatalf("expected milestoneService to be *milestone, got %T", svc.milestoneService)
	}

	hashAt := func(n uint64) common.Hash { return common.Hash{byte(n)} }

	m.Process(100, hashAt(100))
	m.ProcessFutureMilestone(80, hashAt(80))
	m.ProcessFutureMilestone(110, hashAt(110))
	m.ProcessFutureMilestone(130, hashAt(130))
	// Lock state set after the ProcessFutureMilestone calls: those clear the
	// lock when num >= LockedMilestoneNumber.
	m.finality.Lock()
	m.Locked = true
	m.LockedMilestoneNumber = 120
	m.LockedMilestoneHash = hashAt(120)
	m.LockedMilestoneIDs = map[string]struct{}{"id1": {}}
	_ = rawdb.WriteLockField(db, m.Locked, m.LockedMilestoneNumber, m.LockedMilestoneHash, m.LockedMilestoneIDs)
	m.finality.Unlock()

	m.PurgeAfter(90)

	m.finality.RLock()
	if m.doExist {
		t.Fatalf("doExist must be false after purge")
	}
	if _, _, err := rawdb.ReadFinality[*rawdb.Milestone](db); err == nil {
		t.Fatalf("persisted whitelist row must be deleted")
	}
	if m.Locked || m.LockedMilestoneNumber != 0 || len(m.LockedMilestoneIDs) != 0 {
		t.Fatalf("lock state must be cleared")
	}
	if _, ok := m.FutureMilestoneList[80]; !ok {
		t.Fatalf("future entry at 80 must be kept")
	}
	if _, ok := m.FutureMilestoneList[110]; ok {
		t.Fatalf("future entry at 110 must be evicted")
	}
	if _, ok := m.FutureMilestoneList[130]; ok {
		t.Fatalf("future entry at 130 must be evicted")
	}
	if len(m.FutureMilestoneOrder) != 1 || m.FutureMilestoneOrder[0] != 80 {
		t.Fatalf("order must contain only 80, got %v", m.FutureMilestoneOrder)
	}
	m.finality.RUnlock()

	// Pins the DB-delete-before-memory-clear ordering: Get's DB fallback would
	// otherwise resurrect the row on the next call.
	if exists, _, _ := m.Get(); exists {
		t.Fatalf("Get() must not resurrect purged whitelist")
	}
}

func TestPurgeAfter_MemoryFalseDiskStale(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	svc := NewService(db, false, 0)

	m, ok := svc.milestoneService.(*milestone)
	if !ok {
		t.Fatalf("expected milestoneService to be *milestone, got %T", svc.milestoneService)
	}

	hashAt := func(n uint64) common.Hash { return common.Hash{byte(n)} }

	if err := rawdb.WriteLastFinality[*rawdb.Milestone](db, 100, hashAt(100)); err != nil {
		t.Fatalf("seed: %v", err)
	}
	m.finality.Lock()
	m.doExist = false
	m.Number = 0
	m.Hash = common.Hash{}
	m.finality.Unlock()

	m.PurgeAfter(50)

	if _, _, err := rawdb.ReadFinality[*rawdb.Milestone](db); err == nil {
		t.Fatalf("stale on-disk row must be deleted")
	}
	if exists, _, _ := m.Get(); exists {
		t.Fatalf("Get() must not resurrect")
	}
}

func TestUnlockSprintThreshold(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	svc := NewService(db, false, 0)

	m, ok := svc.milestoneService.(*milestone)
	if !ok {
		t.Fatalf("expected milestoneService to be *milestone, got %T", svc.milestoneService)
	}

	m.finality.Lock()
	m.Locked = true
	m.LockedMilestoneNumber = 10
	m.LockedMilestoneHash = common.Hash{0x42}
	m.LockedMilestoneIDs = map[string]struct{}{
		"id1": {},
		"id2": {},
	}
	if err := rawdb.WriteLockField(db, m.Locked, m.LockedMilestoneNumber, m.LockedMilestoneHash, m.LockedMilestoneIDs); err != nil {
		t.Fatalf("failed to write initial lock field: %v", err)
	}
	m.finality.Unlock()

	// endBlockNum < LockedMilestoneNumber → should remain locked
	m.UnlockSprint(9)

	m.finality.RLock()
	if !m.Locked {
		t.Fatalf("expected Locked to remain true when endBlockNum < LockedMilestoneNumber")
	}
	if len(m.LockedMilestoneIDs) != 2 {
		t.Fatalf("expected LockedMilestoneIDs to remain untouched for endBlockNum < LockedMilestoneNumber")
	}
	m.finality.RUnlock()

	// endBlockNum >= LockedMilestoneNumber → should unlock & clear IDs
	m.UnlockSprint(10)

	m.finality.RLock()
	if m.Locked {
		t.Fatalf("expected Locked to be false when endBlockNum >= LockedMilestoneNumber")
	}
	if len(m.LockedMilestoneIDs) != 0 {
		t.Fatalf("expected LockedMilestoneIDs to be cleared when unlocking sprint")
	}
	m.finality.RUnlock()
}

// TestIsReorgAllowedWithMaxLockedNumber verifies that IsReorgAllowed correctly
// handles the case where LockedMilestoneNumber is set to an extremely large value.
// No real chain tip can exceed such a number, so IsReorgAllowed must return false.
func TestIsReorgAllowedWithMaxLockedNumber(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	svc := NewService(db, false, 0)

	m, ok := svc.milestoneService.(*milestone)
	if !ok {
		t.Fatalf("expected milestoneService to be *milestone, got %T", svc.milestoneService)
	}

	chain := []*types.Header{
		{Number: new(big.Int).SetUint64(100)},
		{Number: new(big.Int).SetUint64(200)},
		{Number: new(big.Int).SetUint64(300)},
	}

	// With a normal locked milestone below the chain tip and not in the chain, reorg is allowed
	if !m.IsReorgAllowed(chain, 50, common.Hash{}) {
		t.Fatal("expected reorg to be allowed when chain tip exceeds locked milestone not in chain")
	}

	// With max uint64 as the locked milestone, no chain tip can exceed it, so the reorg is blocked
	if m.IsReorgAllowed(chain, math.MaxUint64, common.Hash{}) {
		t.Fatal("expected reorg to be blocked when locked milestone is max uint64")
	}
}

// TestIsValidChainWithMaxLockedNumber verifies that a milestone locked at an
// unreachable block number causes IsValidChain to reject all chains.
func TestIsValidChainWithMaxLockedNumber(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	svc := NewService(db, false, 0)

	m, ok := svc.milestoneService.(*milestone)
	if !ok {
		t.Fatalf("expected milestoneService to be *milestone, got %T", svc.milestoneService)
	}

	chain := []*types.Header{
		{Number: new(big.Int).SetUint64(100)},
		{Number: new(big.Int).SetUint64(200)},
	}
	currentHeader := chain[len(chain)-1]

	// Set locked milestone to max uint64 under write lock
	m.finality.Lock()
	m.Locked = true
	m.LockedMilestoneNumber = math.MaxUint64
	m.LockedMilestoneHash = common.Hash{0x01}
	m.LockedMilestoneIDs = map[string]struct{}{"test": {}}
	m.finality.Unlock()

	valid, _ := m.IsValidChain(currentHeader, chain)
	if valid {
		t.Fatal("expected chain to be invalid when locked milestone number is max uint64")
	}
}

// TestMilestoneUnlockSprintRace exercises concurrent readers and writers
// of milestone lock state and future milestone lists.
//
// Run with `go test -race ./eth/downloader/whitelist -run TestMilestoneUnlockSprintRace -v`
// to detect any data races involving milestone.go.
func TestMilestoneUnlockSprintRace(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	svc := NewService(db, false, 0)

	m, ok := svc.milestoneService.(*milestone)
	if !ok {
		t.Fatalf("expected milestoneService to be *milestone, got %T", svc.milestoneService)
	}

	// Initialise lock state under write lock.
	m.finality.Lock()
	m.Locked = true
	m.LockedMilestoneNumber = 2
	m.LockedMilestoneHash = common.Hash{0x01}
	if m.LockedMilestoneIDs == nil {
		m.LockedMilestoneIDs = make(map[string]struct{})
	}
	m.LockedMilestoneIDs["milestoneID1"] = struct{}{}

	if m.FutureMilestoneList == nil {
		m.FutureMilestoneList = make(map[uint64]common.Hash)
	}
	if m.FutureMilestoneOrder == nil {
		m.FutureMilestoneOrder = make([]uint64, 0)
	}

	if err := rawdb.WriteLockField(db, m.Locked, m.LockedMilestoneNumber, m.LockedMilestoneHash, m.LockedMilestoneIDs); err != nil {
		t.Fatalf("failed to write initial lock field: %v", err)
	}
	m.finality.Unlock()

	// Build a small chain.
	var chain []*types.Header
	for i := uint64(1); i <= 4; i++ {
		h := &types.Header{Number: new(big.Int).SetUint64(i)}
		chain = append(chain, h)
	}
	current := chain[len(chain)-1]

	var (
		stop int32
		wg   sync.WaitGroup
	)

	// Goroutine 1: repeatedly call IsValidChain (read side).
	wg.Add(1)
	go func() {
		defer wg.Done()
		var iterations int64

		for atomic.LoadInt32(&stop) == 0 {
			_, err := m.IsValidChain(current, chain)
			if err != nil {
				t.Logf("IsValidChain error: %v", err)
			}

			iterations++
			if iterations%1_000 == 0 {
				m.finality.RLock()
				locked := m.Locked
				m.finality.RUnlock()
				t.Logf("IsValidChain iteration=%d, Locked=%v", iterations, locked)
			}
		}
	}()

	// Goroutine 2: repeatedly unlock sprint (write side).
	wg.Add(1)
	go func() {
		defer wg.Done()
		var iterations int64

		for atomic.LoadInt32(&stop) == 0 {
			m.UnlockSprint(4)

			iterations++
			if iterations%1_000 == 0 {
				t.Logf("UnlockSprint iteration=%d", iterations)
			}
		}
	}()

	// Goroutine 3: repeatedly process future milestones (write side).
	wg.Add(1)
	go func() {
		defer wg.Done()
		var (
			iterations int64
			num        uint64 = 3
		)

		for atomic.LoadInt32(&stop) == 0 {
			m.ProcessFutureMilestone(num, common.Hash{0x02})
			num++

			iterations++
			if iterations%1_000 == 0 {
				t.Logf("ProcessFutureMilestone iteration=%d, lastNum=%d", iterations, num-1)
			}
		}
	}()

	// Goroutine 4: repeatedly read milestone IDs list (read side).
	wg.Add(1)
	go func() {
		defer wg.Done()
		var iterations int64

		for atomic.LoadInt32(&stop) == 0 {
			ids := m.GetMilestoneIDsList()
			_ = ids // just to keep compiler happy

			iterations++
			if iterations%1_000 == 0 {
				t.Logf("GetMilestoneIDsList iteration=%d, len=%d", iterations, len(ids))
			}
		}
	}()

	runFor := 2 * time.Second
	t.Logf("Starting milestone race test for %s (run with -race to detect data races)", runFor)
	time.Sleep(runFor)
	atomic.StoreInt32(&stop, 1)
	wg.Wait()
}

// TestFutureMilestonesOutOfOrder checks that a chain is validated against the
// highest queued future milestone regardless of the order they arrived in, and
// that an out-of-order queue persisted by an older version is fixed on load.
func TestFutureMilestonesOutOfOrder(t *testing.T) {
	header := func(number uint64, parent common.Hash, extra string) *types.Header {
		return &types.Header{Number: new(big.Int).SetUint64(number), ParentHash: parent, Extra: []byte(extra)}
	}

	base := header(100, common.Hash{}, "base")
	older := header(101, base.Hash(), "older")
	newer := header(102, older.Hash(), "newer")
	conflicting := header(102, older.Hash(), "conflicting")

	good := []*types.Header{base, older, newer}
	bad := []*types.Header{base, older, conflicting}

	check := func(t *testing.T, svc *Service) {
		t.Helper()

		for _, tc := range []struct {
			chain []*types.Header
			want  bool
		}{{good, true}, {bad, false}} {
			got, err := svc.IsValidChain(base, tc.chain)
			if err != nil {
				t.Fatalf("IsValidChain: %v", err)
			}

			if got != tc.want {
				t.Fatalf("IsValidChain = %v, want %v", got, tc.want)
			}
		}
	}

	checkOrder := func(t *testing.T, db ethdb.Database) {
		t.Helper()

		order, _, err := rawdb.ReadFutureMilestoneList(db)
		if err != nil {
			t.Fatalf("read future milestones: %v", err)
		}

		if !slices.Equal(order, []uint64{101, 102}) {
			t.Fatalf("persisted order = %v, want [101 102]", order)
		}
	}

	t.Run("enqueue", func(t *testing.T) {
		db := rawdb.NewMemoryDatabase()
		svc := NewService(db, false, 0)
		svc.ProcessFutureMilestone(102, newer.Hash())
		svc.ProcessFutureMilestone(101, older.Hash())

		check(t, svc)
		checkOrder(t, db)
	})

	t.Run("load", func(t *testing.T) {
		db := rawdb.NewMemoryDatabase()
		list := map[uint64]common.Hash{101: older.Hash(), 102: newer.Hash()}

		if err := rawdb.WriteFutureMilestoneList(db, []uint64{102, 101}, list); err != nil {
			t.Fatal(err)
		}

		check(t, NewService(db, false, 0))
		checkOrder(t, db)
	})
}

// TestProcessDequeuesReachedFutureMilestones checks that processing a milestone
// drops every queued future milestone at or below it.
func TestProcessDequeuesReachedFutureMilestones(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	svc := NewService(db, false, 0)

	for _, num := range []uint64{101, 102, 103, 104, 105} {
		svc.ProcessFutureMilestone(num, common.Hash{byte(num)})
	}

	svc.ProcessMilestone(104, common.Hash{104})

	order, list, err := rawdb.ReadFutureMilestoneList(db)
	if err != nil {
		t.Fatalf("read future milestones: %v", err)
	}

	if !slices.Equal(order, []uint64{105}) || len(list) != 1 {
		t.Fatalf("persisted queue = %v (%d hashes), want [105]", order, len(list))
	}
}
