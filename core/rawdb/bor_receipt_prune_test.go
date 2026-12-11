package rawdb

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

func TestPruneBorTxLookupEntries(t *testing.T) {
	t.Parallel()

	const blocks = 3000 // enough entries to fill several batches

	db := NewMemoryDatabase()
	hashes := make([]common.Hash, blocks+1)
	for number := uint64(1); number <= blocks; number++ {
		hashes[number] = common.BigToHash(new(big.Int).SetUint64(number))
		WriteBorTxLookupEntry(db, hashes[number], number)
	}
	// A key of another length under the same prefix isn't a lookup entry.
	other := append(append([]byte{}, borTxLookupPrefix...), 0x01)
	require.NoError(t, db.Put(other, []byte{0x01}))

	const below = 2500
	deleted, err := PruneBorTxLookupEntries(db, below)
	require.NoError(t, err)
	require.Equal(t, below-1, deleted)

	for number := uint64(1); number <= blocks; number++ {
		txHash := types.GetDerivedBorTxHash(borReceiptKey(number, hashes[number]))
		if number < below {
			require.Nil(t, ReadBorTxLookupEntry(db, txHash), "block %d", number)
		} else {
			require.Equal(t, number, *ReadBorTxLookupEntry(db, txHash), "block %d", number)
		}
	}
	has, err := db.Has(other)
	require.NoError(t, err)
	require.True(t, has)
}
