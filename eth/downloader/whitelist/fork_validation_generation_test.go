package whitelist

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/core/rawdb"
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

func TestCheckForkCorrectnessRevalidatesAfterMilestoneAdvance(t *testing.T) {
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
	go func() { result <- s.checkForkCorrectness(branch) }()

	select {
	case <-db.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("validation did not read the finality tuple")
	}
	s.ProcessMilestone(newMilestone.Number.Uint64(), newMilestone.Hash())
	close(db.release)

	// The branch now starts below the new milestone, which the milestone
	// service rejects on its own; what matters here is that the validation
	// proven against the old milestone leaves no trace in the cache.
	<-result
	require.Empty(t, s.forkValidationCache)
	require.Zero(t, s.lastValidForkBlock.Load())

	suffix := createMockChain(10, 10, branch[len(branch)-1].Hash())
	require.False(t, s.checkForkCorrectness(suffix), "suffix of the rejected branch must be rejected")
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
		require.True(t, s.checkForkCorrectness(next))
		require.Empty(t, s.forkValidationCache)
	})

	t.Run("milestone wins a tie with the checkpoint", func(t *testing.T) {
		s := newService()
		s.ProcessMilestone(2, canonical[2].Hash())
		s.ProcessCheckpoint(2, [32]byte{2})
		require.True(t, s.checkForkCorrectness(next))
	})

	t.Run("stale milestone number is ignored when it does not exist", func(t *testing.T) {
		s := newService()
		s.ProcessCheckpoint(2, canonical[2].Hash())
		ms := s.milestoneService.(*milestone)
		ms.Number, ms.Hash = 7, canonical[7].Hash()
		require.True(t, s.checkForkCorrectness(next))
		require.True(t, s.forkValidationCache[next[0].Hash()])
	})

	t.Run("chain at the whitelisted height is not walked", func(t *testing.T) {
		s := newService()
		s.ProcessMilestone(7, canonical[7].Hash())
		s.forkValidationCache[canonical[6].Hash()] = true
		require.True(t, s.checkForkCorrectness(canonical[7:8]))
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
