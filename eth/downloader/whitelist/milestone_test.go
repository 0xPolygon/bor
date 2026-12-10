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

// futureMilestoneHash returns a distinct hash for the milestone ending at num.
func futureMilestoneHash(num uint64) common.Hash {
	return common.Hash{byte(num >> 8), byte(num)}
}

// checkFutureMilestones reports an error unless order is exactly want and list
// holds the hash of every entry in want and nothing else.
func checkFutureMilestones(t *testing.T, where string, order []uint64, list map[uint64]common.Hash, want []uint64) {
	t.Helper()

	if !slices.Equal(order, want) {
		t.Errorf("%s: future milestone order = %v, want %v", where, order, want)
	}
	if len(list) != len(want) {
		t.Errorf("%s: future milestone list has %d entries, want %d", where, len(list), len(want))
	}
	for _, num := range want {
		if hash, ok := list[num]; !ok || hash != futureMilestoneHash(num) {
			t.Errorf("%s: future milestone %d is missing or has the wrong hash", where, num)
		}
	}
}

// TestProcessDropsCoveredFutureMilestones checks that whitelisting a milestone
// drops every queued future milestone at or below it, in memory and on disk,
// and keeps every entry above it whatever order the entries were queued in.
func TestProcessDropsCoveredFutureMilestones(t *testing.T) {
	tests := []struct {
		name    string
		queued  []uint64
		process uint64
		want    []uint64
	}{
		{name: "all covered", queued: []uint64{10, 20, 30, 40}, process: 40, want: nil},
		{name: "some covered", queued: []uint64{10, 20, 30, 40, 50, 60}, process: 35, want: []uint64{40, 50, 60}},
		{name: "none covered", queued: []uint64{50, 60}, process: 40, want: []uint64{50, 60}},
		{name: "queued out of order", queued: []uint64{120, 200, 150}, process: 160, want: []uint64{200}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := rawdb.NewMemoryDatabase()
			svc := NewService(db, false, 0)

			m, ok := svc.milestoneService.(*milestone)
			if !ok {
				t.Fatalf("expected milestoneService to be *milestone, got %T", svc.milestoneService)
			}

			for _, num := range tt.queued {
				svc.ProcessFutureMilestone(num, futureMilestoneHash(num))
			}

			svc.ProcessMilestone(tt.process, futureMilestoneHash(tt.process))

			m.finality.RLock()
			checkFutureMilestones(t, "in memory", m.FutureMilestoneOrder, m.FutureMilestoneList, tt.want)
			m.finality.RUnlock()

			order, list, err := rawdb.ReadFutureMilestoneList(db)
			if err != nil {
				t.Fatalf("failed to read future milestones from db: %v", err)
			}
			checkFutureMilestones(t, "in db", order, list, tt.want)
		})
	}
}

// TestProcessFreesFutureMilestoneCapacity checks that whitelisting a milestone
// that covers a full future milestone list makes room for a full set of newer
// future milestones, which are dropped silently while the list is full.
func TestProcessFreesFutureMilestoneCapacity(t *testing.T) {
	svc := NewService(rawdb.NewMemoryDatabase(), false, 0)

	m, ok := svc.milestoneService.(*milestone)
	if !ok {
		t.Fatalf("expected milestoneService to be *milestone, got %T", svc.milestoneService)
	}

	var covered, newer []uint64
	for i := 1; i <= m.MaxCapacity; i++ {
		covered = append(covered, uint64(i*10))
		newer = append(newer, uint64((m.MaxCapacity+i)*10))
	}

	for _, num := range covered {
		svc.ProcessFutureMilestone(num, futureMilestoneHash(num))
	}

	last := covered[len(covered)-1]
	svc.ProcessMilestone(last, futureMilestoneHash(last))

	for _, num := range newer {
		svc.ProcessFutureMilestone(num, futureMilestoneHash(num))
	}

	m.finality.RLock()
	checkFutureMilestones(t, "in memory", m.FutureMilestoneOrder, m.FutureMilestoneList, newer)
	m.finality.RUnlock()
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
