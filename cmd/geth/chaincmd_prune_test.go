package main

import (
	"errors"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/history"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/ethereum/go-ethereum/params"
)

const pruneTestFrozen = 10

func newPruneTestDB(t *testing.T) (ethdb.Database, []*types.Header) {
	t.Helper()

	db, err := rawdb.Open(memorydb.New(), rawdb.OpenOptions{Ancient: t.TempDir(), Ephemeral: true})
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })

	var headers []*types.Header
	for i := int64(0); i < pruneTestFrozen; i++ {
		headers = append(headers, &types.Header{Number: big.NewInt(i), Difficulty: common.Big1})
	}
	_, err = rawdb.WriteAncientHeaderChain(db, headers)
	require.NoError(t, err)

	return db, headers
}

type failingAncients struct {
	ethdb.Database
}

func (failingAncients) Ancients() (uint64, error) { return 0, errors.New("ancients unavailable") }

type failingTruncate struct {
	ethdb.Database
}

func (failingTruncate) TruncateTail(string, uint64) (uint64, error) {
	return 0, errors.New("truncate failed")
}

type failingSync struct {
	ethdb.Database
}

func (failingSync) SyncAncient() error { return errors.New("sync failed") }

func borLookup(db ethdb.Database, header *types.Header) *uint64 {
	return rawdb.ReadBorTxLookupEntry(db, types.GetDerivedBorTxHash(types.BorReceiptKey(header.Number.Uint64(), header.Hash())))
}

func TestPruneHistoryTo(t *testing.T) {
	t.Parallel()

	const head = params.FullImmutabilityThreshold + pruneTestFrozen
	point := func(headers []*types.Header, number uint64) *history.PrunePoint {
		return &history.PrunePoint{BlockNumber: number, BlockHash: headers[number].Hash()}
	}

	t.Run("prunes", func(t *testing.T) {
		t.Parallel()
		db, headers := newPruneTestDB(t)
		require.NoError(t, pruneHistoryTo(db, head, point(headers, 5)))
		tail, err := db.Tail(rawdb.ChainFreezerBlockDataGroup)
		require.NoError(t, err)
		require.EqualValues(t, 5, tail)
		// Pruning again to the same target is a no-op.
		require.NoError(t, pruneHistoryTo(db, head, point(headers, 5)))
		require.ErrorContains(t, pruneHistoryTo(db, head, point(headers, 3)), "beyond target")
	})
	t.Run("already pruned with another hash", func(t *testing.T) {
		t.Parallel()
		db, headers := newPruneTestDB(t)
		require.NoError(t, pruneHistoryTo(db, head, point(headers, 5)))
		wrong := &history.PrunePoint{BlockNumber: 5, BlockHash: common.Hash{1}}
		require.ErrorContains(t, pruneHistoryTo(db, head, wrong), "hash mismatch")
	})
	t.Run("offset freezer", func(t *testing.T) {
		t.Parallel()
		db, headers := newPruneTestDB(t)
		rawdb.WriteOffsetOfCurrentAncientFreezer(db, 5)
		require.ErrorContains(t, pruneHistoryTo(db, head, point(headers, 5)), "prune-block")
	})
	t.Run("head too close", func(t *testing.T) {
		t.Parallel()
		db, headers := newPruneTestDB(t)
		require.ErrorContains(t, pruneHistoryTo(db, params.FullImmutabilityThreshold+4, point(headers, 5)), "not far enough")
	})
	t.Run("target not frozen", func(t *testing.T) {
		t.Parallel()
		db, headers := newPruneTestDB(t)
		target := &history.PrunePoint{BlockNumber: pruneTestFrozen, BlockHash: common.Hash{}}
		require.ErrorContains(t, pruneHistoryTo(db, head, target), "not in the ancient store")
		require.NoError(t, pruneHistoryTo(db, head, point(headers, pruneTestFrozen-1)))
	})
	t.Run("resumes interrupted prune", func(t *testing.T) {
		t.Parallel()
		db, headers := newPruneTestDB(t)
		rawdb.WriteBorTxLookupEntry(db, headers[3].Hash(), 3)
		_, err := db.TruncateTail(rawdb.ChainFreezerBlockDataGroup, 5)
		require.NoError(t, err)
		require.NoError(t, pruneHistoryTo(db, head, point(headers, 5)))
		require.Nil(t, borLookup(db, headers[3]))
	})
	t.Run("lookups outlive failed truncation", func(t *testing.T) {
		t.Parallel()
		db, headers := newPruneTestDB(t)
		rawdb.WriteBorTxLookupEntry(db, headers[3].Hash(), 3)
		require.ErrorContains(t, pruneHistoryTo(failingTruncate{db}, head, point(headers, 5)), "truncate failed")
		require.NotNil(t, borLookup(db, headers[3]))
	})
	t.Run("lookups wait for the synced tail", func(t *testing.T) {
		t.Parallel()
		for _, rerun := range []bool{false, true} {
			db, headers := newPruneTestDB(t)
			rawdb.WriteBorTxLookupEntry(db, headers[3].Hash(), 3)
			if rerun {
				_, err := db.TruncateTail(rawdb.ChainFreezerBlockDataGroup, 5)
				require.NoError(t, err)
			}
			require.ErrorContains(t, pruneHistoryTo(failingSync{db}, head, point(headers, 5)), "sync failed", "rerun %v", rerun)
			require.NotNil(t, borLookup(db, headers[3]), "rerun %v", rerun)
		}
	})
	t.Run("ancients unavailable", func(t *testing.T) {
		t.Parallel()
		db, headers := newPruneTestDB(t)
		require.ErrorContains(t, pruneHistoryTo(failingAncients{db}, head, point(headers, 5)), "ancient head")
	})
}
