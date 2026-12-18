package whitelist

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb"
)

// checkpointReadGate blocks the first read of the persisted checkpoint once
// armed, which pauses checkForkCorrectness right after it has read the
// milestone and before it takes the cache lock.
type checkpointReadGate struct {
	ethdb.Database
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (d *checkpointReadGate) Get(key []byte) ([]byte, error) {
	if string(key) == "LastCheckpoint" && d.armed.CompareAndSwap(true, false) {
		close(d.entered)
		<-d.release
	}
	return d.Database.Get(key)
}

func TestIsValidChainRevalidatesAfterMilestoneAdvance(t *testing.T) {
	db := &checkpointReadGate{
		Database: rawdb.NewMemoryDatabase(),
		entered:  make(chan struct{}),
		release:  make(chan struct{}),
	}
	s := NewMockService(db)

	canonical := createMockChain(1, 10, [32]byte{})
	for _, h := range canonical {
		rawdb.WriteHeader(db, h)
	}
	oldMilestone, newMilestone := canonical[1], canonical[6] // blocks 2 and 7

	// A competing branch forking right after the old milestone, conflicting with the new one.
	branch := createMockChain(3, 9, oldMilestone.Hash())
	for _, h := range branch {
		rawdb.WriteHeader(db, h)
	}
	require.NotEqual(t, newMilestone.Hash(), branch[4].Hash())

	s.ProcessMilestone(oldMilestone.Number.Uint64(), oldMilestone.Hash())

	db.armed.Store(true)
	result := make(chan bool, 1)
	go func() {
		valid, _ := s.IsValidChain(canonical[9], branch)
		result <- valid
	}()

	select {
	case <-db.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("validation did not read the finality tuple")
	}
	s.ProcessMilestone(newMilestone.Number.Uint64(), newMilestone.Hash())
	close(db.release)

	// The milestone check passed against the old milestone; the rerun must
	// catch the branch's conflicting block 7 and leave no trace in the cache.
	require.False(t, <-result, "branch conflicting with the new milestone must be rejected")
	require.Empty(t, s.forkValidationCache)
	require.Zero(t, s.lastValidForkBlock.Load())

	suffix := createMockChain(10, 10, branch[len(branch)-1].Hash())
	require.False(t, checkFork(s, suffix), "suffix of the rejected branch must be rejected")
}

// checkFork runs the fork correctness check at the current generation.
func checkFork(s *Service, chain []*types.Header) bool {
	valid, _ := s.checkForkCorrectness(chain, s.finalityGeneration.Load())
	return valid
}

// countingDB counts database reads.
type countingDB struct {
	ethdb.Database
	reads atomic.Int64
}

func (d *countingDB) Get(key []byte) ([]byte, error) {
	d.reads.Add(1)
	return d.Database.Get(key)
}

// A cache clear keeps lastValidForkBlock, so the distance check passes for a
// block far above the whitelisted entry: the walk must still reach the entry.
func TestCheckForkCorrectnessWalksToTheEntryAfterCacheClear(t *testing.T) {
	db := &countingDB{Database: rawdb.NewMemoryDatabase()}
	s := NewMockService(db)
	s.maxForkCorrectnessLimit = 16

	canonical := createMockChain(0, 100, [32]byte{})
	for _, h := range canonical {
		rawdb.WriteHeader(db, h)
	}
	// A whitelisted hash the local chain doesn't have: a full walk rejects.
	s.ProcessMilestone(7, [32]byte{7})
	s.lastValidForkBlock.Store(99)

	require.False(t, checkFork(s, canonical[100:]), "a walk longer than the limit still reaches the entry")
	require.Empty(t, s.forkValidationCache)

	// At exactly the limit the segment is still walked.
	s.lastValidForkBlock.Store(0)
	require.False(t, checkFork(s, canonical[23:24]))

	// The distance check still skips the walk for a segment too far ahead:
	// it reads no more than a segment at the whitelisted height.
	db.reads.Store(0)
	require.True(t, checkFork(s, canonical[7:8]))
	noWalk := db.reads.Load()
	db.reads.Store(0)
	require.True(t, checkFork(s, canonical[100:]))
	require.Equal(t, noWalk, db.reads.Load())

	valid, current := s.checkForkCorrectness(nil, s.finalityGeneration.Load()+1)
	require.True(t, valid)
	require.True(t, current, "an empty chain doesn't depend on the finality")

	_, current = s.checkForkCorrectness(canonical[7:8], s.finalityGeneration.Load()+1)
	require.False(t, current, "a result read at another generation is discarded")
}

// Heimdall polls re-process the latest entries every tick: an unchanged entry
// must keep the cache, a changed one must clear it.
func TestProcessUnchangedEntryKeepsForkValidation(t *testing.T) {
	processes := map[string]func(*Service, uint64, common.Hash){
		"milestone":  (*Service).ProcessMilestone,
		"checkpoint": (*Service).ProcessCheckpoint,
	}

	for name, process := range processes {
		t.Run(name, func(t *testing.T) {
			s := NewMockService(rawdb.NewMemoryDatabase())
			process(s, 7, common.Hash{7})
			s.forkValidationCache[common.Hash{1}] = true
			generation := s.finalityGeneration.Load()

			process(s, 7, common.Hash{7})
			require.Equal(t, generation, s.finalityGeneration.Load())
			require.True(t, s.forkValidationCache[common.Hash{1}])

			process(s, 7, common.Hash{8})
			require.Equal(t, generation+1, s.finalityGeneration.Load())
			require.Empty(t, s.forkValidationCache)

			process(s, 8, common.Hash{8})
			require.Equal(t, generation+2, s.finalityGeneration.Load())
		})
	}
}

// A purge leaves the entry on disk, where Get still finds it: re-processing the
// same entry afterwards reactivates it and must invalidate what was validated
// while it was purged.
func TestReprocessAfterPurgeInvalidatesForkValidation(t *testing.T) {
	kinds := map[string]struct {
		process func(*Service, uint64, common.Hash)
		purge   func(*Service)
	}{
		"milestone":  {(*Service).ProcessMilestone, (*Service).PurgeWhitelistedMilestone},
		"checkpoint": {(*Service).ProcessCheckpoint, (*Service).PurgeWhitelistedCheckpoint},
	}

	for name, kind := range kinds {
		t.Run(name, func(t *testing.T) {
			db := rawdb.NewMemoryDatabase()
			s := NewMockService(db)
			canonical := createMockChain(0, 20, [32]byte{})
			for _, h := range canonical {
				rawdb.WriteHeader(db, h)
			}
			entry := canonical[7]

			kind.process(s, 7, entry.Hash())
			kind.purge(s)
			purged := s.finalityGeneration.Load()
			s.forkValidationCache[common.Hash{1}] = true // validated while purged

			kind.process(s, 7, entry.Hash())
			require.Equal(t, purged+1, s.finalityGeneration.Load())
			require.Empty(t, s.forkValidationCache)
			_, current := s.checkForkCorrectness(canonical[10:11], purged)
			require.False(t, current, "a validation from the purged window is discarded")

			branch := createMockChain(5, 9, canonical[4].Hash())
			valid, err := s.IsValidChain(canonical[20], branch)
			require.NoError(t, err)
			require.False(t, valid, "a segment conflicting with the re-processed entry is rejected")
		})
	}
}

// headerReadGate blocks the first header read once armed.
type headerReadGate struct {
	ethdb.Database
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (d *headerReadGate) Get(key []byte) ([]byte, error) {
	if len(key) == 41 && key[0] == 'h' && d.armed.CompareAndSwap(true, false) {
		close(d.entered)
		<-d.release
	}
	return d.Database.Get(key)
}

// Publishing a milestone must not wait for a fork walk, and the walk proven
// against the old milestone must be discarded.
func TestProcessMilestoneDoesNotWaitForTheWalk(t *testing.T) {
	db := &headerReadGate{
		Database: rawdb.NewMemoryDatabase(),
		entered:  make(chan struct{}),
		release:  make(chan struct{}),
	}
	s := NewMockService(db)

	canonical := createMockChain(0, 10, [32]byte{})
	for _, h := range canonical {
		rawdb.WriteHeader(db, h)
	}
	s.ProcessCheckpoint(2, canonical[2].Hash())
	s.ProcessMilestone(2, canonical[2].Hash())
	generation := s.finalityGeneration.Load()

	db.armed.Store(true)
	type result struct{ valid, current bool }
	walked := make(chan result, 1)
	go func() {
		valid, current := s.checkForkCorrectness(canonical[6:7], generation)
		walked <- result{valid, current}
	}()
	select {
	case <-db.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the walk did not read a header")
	}

	published := make(chan struct{})
	go func() {
		s.ProcessMilestone(4, canonical[4].Hash())
		close(published)
	}()
	select {
	case <-published:
	case <-time.After(5 * time.Second):
		close(db.release)
		t.Fatal("milestone publication waited for the walk")
	}
	close(db.release)

	require.Equal(t, result{false, false}, <-walked)
	require.Empty(t, s.forkValidationCache)
}

func TestPurgeMilestonesAfterInvalidatesForkValidation(t *testing.T) {
	s := NewMockService(rawdb.NewMemoryDatabase())
	chain := createMockChain(1, 10, [32]byte{})
	s.ProcessMilestone(8, chain[7].Hash())
	s.forkValidationCache[chain[0].Hash()] = true
	s.lastValidForkBlock.Store(20)

	s.PurgeMilestonesAfter(5)
	require.Empty(t, s.forkValidationCache)
	require.Equal(t, uint64(5), s.lastValidForkBlock.Load())
	exists, _, _ := s.GetWhitelistedMilestone()
	require.False(t, exists)

	s.lastValidForkBlock.Store(3)
	s.PurgeMilestonesAfter(5)
	require.Equal(t, uint64(3), s.lastValidForkBlock.Load())
}

func TestProcessCheckpointInvalidatesForkValidation(t *testing.T) {
	s := NewMockService(rawdb.NewMemoryDatabase())
	chain := createMockChain(1, 3, [32]byte{})
	s.forkValidationCache[chain[0].Hash()] = true

	s.ProcessCheckpoint(2, chain[1].Hash())
	require.Empty(t, s.forkValidationCache)
}

func TestCheckForkCorrectnessWhitelistedEntrySelection(t *testing.T) {
	canonical := createMockChain(0, 10, [32]byte{}) // canonical[n] is block n
	next := canonical[3:4]
	newService := func() *Service {
		db := rawdb.NewMemoryDatabase()
		for _, h := range canonical {
			rawdb.WriteHeader(db, h)
		}
		return NewMockService(db)
	}

	t.Run("no whitelisted entry", func(t *testing.T) {
		s := newService()
		require.True(t, checkFork(s, next))
		require.Empty(t, s.forkValidationCache)
	})

	t.Run("milestone wins a tie with the checkpoint", func(t *testing.T) {
		s := newService()
		s.ProcessMilestone(2, canonical[2].Hash())
		s.ProcessCheckpoint(2, [32]byte{2})
		require.True(t, checkFork(s, next))
	})

	t.Run("stale milestone number is ignored when it does not exist", func(t *testing.T) {
		s := newService()
		s.ProcessCheckpoint(2, canonical[2].Hash())
		ms := s.milestoneService.(*milestone)
		ms.Number, ms.Hash = 7, canonical[7].Hash()
		require.True(t, checkFork(s, next))
		require.True(t, s.forkValidationCache[next[0].Hash()])
	})

	t.Run("chain at the whitelisted height is not walked", func(t *testing.T) {
		s := newService()
		s.ProcessMilestone(7, canonical[7].Hash())
		s.forkValidationCache[canonical[6].Hash()] = true
		require.True(t, checkFork(s, canonical[7:8]))
		require.Zero(t, s.lastValidForkBlock.Load())
	})
}

func TestPurgeWhitelistedInvalidatesForkValidation(t *testing.T) {
	purges := map[string]func(*Service){
		"checkpoint": (*Service).PurgeWhitelistedCheckpoint,
		"milestone":  (*Service).PurgeWhitelistedMilestone,
	}

	for name, purge := range purges {
		t.Run(name, func(t *testing.T) {
			s := NewMockService(rawdb.NewMemoryDatabase())
			chain := createMockChain(1, 3, [32]byte{})
			s.ProcessCheckpoint(2, chain[1].Hash())
			s.ProcessMilestone(2, chain[1].Hash())
			s.forkValidationCache[chain[2].Hash()] = true
			generation := s.finalityGeneration.Load()

			purge(s)
			require.Empty(t, s.forkValidationCache)
			require.Equal(t, generation+1, s.finalityGeneration.Load())
		})
	}
}
