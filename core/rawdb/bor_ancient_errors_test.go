package rawdb

import (
	"errors"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
)

var errTestWrite = errors.New("write failed")

type failingAncientOp struct{ table string }

func (op failingAncientOp) Append(kind string, number uint64, item interface{}) error {
	return op.AppendRaw(kind, number, nil)
}

func (op failingAncientOp) AppendRaw(kind string, _ uint64, _ []byte) error {
	if kind == op.table {
		return errTestWrite
	}
	return nil
}

func TestAppendEmptyBorAncientsErrors(t *testing.T) {
	t.Parallel()

	require.NoError(t, appendEmptyBorAncients(failingAncientOp{}, 1))
	for _, table := range []string{freezerBorReceiptTable, ChainFreezerDifficultyTable} {
		require.ErrorContains(t, appendEmptyBorAncients(failingAncientOp{table: table}, 1), errTestWrite.Error(), table)
	}
}

type failingBatch struct {
	ethdb.Batch
	size   int
	resets int
}

func (b *failingBatch) ValueSize() int { return b.size }
func (b *failingBatch) Write() error   { return errTestWrite }
func (b *failingBatch) Reset()         { b.resets++ }

func TestWriteFullBatch(t *testing.T) {
	t.Parallel()

	require.NoError(t, writeFullBatch(&failingBatch{size: ethdb.IdealBatchSize - 1}))
	require.ErrorIs(t, writeFullBatch(&failingBatch{size: ethdb.IdealBatchSize}), errTestWrite)

	batch := memorydb.New().NewBatch()
	require.NoError(t, batch.Put([]byte("k"), make([]byte, ethdb.IdealBatchSize)))
	require.NoError(t, writeFullBatch(batch))
	require.Zero(t, batch.ValueSize())
}

type batchDB struct {
	ethdb.Database
	batch ethdb.Batch
}

func (db batchDB) NewBatch() ethdb.Batch { return db.batch }

type deleteFailingBatch struct{ ethdb.Batch }

func (deleteFailingBatch) Delete([]byte) error { return errTestWrite }

func TestPruneBorTxLookupEntriesErrors(t *testing.T) {
	t.Parallel()

	db := NewMemoryDatabase()
	for number := uint64(1); number <= 3; number++ {
		WriteBorTxLookupEntry(db, common.BigToHash(new(big.Int).SetUint64(number)), number)
	}

	deleted, err := PruneBorTxLookupEntries(batchDB{db, deleteFailingBatch{db.NewBatch()}}, 3)
	require.ErrorIs(t, err, errTestWrite)
	require.Zero(t, deleted)

	full := &failingBatch{Batch: db.NewBatch(), size: ethdb.IdealBatchSize}
	deleted, err = PruneBorTxLookupEntries(batchDB{db, full}, 3)
	require.ErrorIs(t, err, errTestWrite)
	require.Equal(t, 1, deleted)

	deleted, err = PruneBorTxLookupEntries(batchDB{db, &failingBatch{Batch: db.NewBatch()}}, 3)
	require.ErrorIs(t, err, errTestWrite)
	require.Equal(t, 2, deleted)
}
