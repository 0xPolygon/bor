package rawdb

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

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
