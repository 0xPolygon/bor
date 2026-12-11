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

func TestBorTxLookupBelow(t *testing.T) {
	t.Parallel()

	key := borTxLookupKey(common.Hash{1})
	for _, tt := range []struct {
		key   []byte
		value uint64
		want  bool
	}{
		{key: key, value: 9, want: true},
		{key: key, value: 10, want: false},
		{key: key, value: 11, want: false},
		{key: key[:len(key)-1], value: 9, want: false},
		{key: append(append([]byte{}, key...), 0), value: 9, want: false},
	} {
		value := new(big.Int).SetUint64(tt.value).Bytes()
		require.Equal(t, tt.want, borTxLookupBelow(tt.key, value, 10), "key %x value %d", tt.key, tt.value)
	}
}
