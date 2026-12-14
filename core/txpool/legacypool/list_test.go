// Copyright 2016 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package legacypool

import (
	"math/big"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/holiman/uint256"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

// Tests that transactions can be added to strict lists and list contents and
// nonce boundaries are correctly maintained.
func TestStrictListAdd(t *testing.T) {
	t.Parallel()

	// Generate a list of transactions to insert
	key, _ := crypto.GenerateKey()

	txs := make(types.Transactions, 1024)
	for i := 0; i < len(txs); i++ {
		txs[i] = transaction(uint64(i), 0, key)
	}
	// Insert the transactions in a random order
	list := newList(true)
	for _, v := range rand.Perm(len(txs)) {
		list.Add(txs[v], DefaultConfig.PriceBump)
	}
	// Verify internal state
	if len(list.txs.items) != len(txs) {
		t.Errorf("transaction count mismatch: have %d, want %d", len(list.txs.items), len(txs))
	}

	for i, tx := range txs {
		if list.txs.items[tx.Nonce()] != tx {
			t.Errorf("item %d: transaction mismatch: have %v, want %v", i, list.txs.items[tx.Nonce()], tx)
		}
	}
}

// TestListAddVeryExpensive tests adding txs which exceed 256 bits in cost. It is
// expected that the list does not panic.
func TestListAddVeryExpensive(t *testing.T) {
	key, _ := crypto.GenerateKey()
	list := newList(true)
	for i := 0; i < 3; i++ {
		value := big.NewInt(100)
		gasprice, _ := new(big.Int).SetString("0xffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff", 0)
		gaslimit := uint64(i)
		tx, _ := types.SignTx(types.NewTransaction(uint64(i), common.Address{}, value, gaslimit, gasprice, nil), types.HomesteadSigner{}, key)
		t.Logf("cost: %x bitlen: %d\n", tx.Cost(), tx.Cost().BitLen())
		list.Add(tx, DefaultConfig.PriceBump)
	}
}

func BenchmarkListAdd(b *testing.B) {
	// Generate a list of transactions to insert
	key, _ := crypto.GenerateKey()

	txs := make(types.Transactions, 100000)
	for i := 0; i < len(txs); i++ {
		txs[i] = transaction(uint64(i), 0, key)
	}
	// Insert the transactions in a random order
	priceLimit := uint256.NewInt(DefaultConfig.PriceLimit)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		list := newList(true)
		for _, v := range rand.Perm(len(txs)) {
			list.Add(txs[v], DefaultConfig.PriceBump)
			list.Filter(priceLimit, DefaultConfig.PriceBump)
		}
	}
}

// TestPricedListReheapSnapshot validates the reheap snapshot mechanism:
//   - Reheap increments the reheaps counter
//   - Put/PutMany insert when the snapshot matches the current counter
//   - Put/PutMany skip when the snapshot is stale
func TestPricedListReheapSnapshot(t *testing.T) {
	t.Parallel()

	all := newLookup()
	priced := newPricedList(all)

	key, _ := crypto.GenerateKey()
	tx1 := pricedTransaction(0, 100000, big.NewInt(1), key)
	tx2 := pricedTransaction(1, 100000, big.NewInt(2), key)
	tx3 := pricedTransaction(2, 100000, big.NewInt(3), key)

	heapLen := func() int {
		priced.reheapMu.Lock()
		defer priced.reheapMu.Unlock()
		return priced.urgent.Len() + priced.floating.Len()
	}

	// Initial counter is 0.
	require.Equal(t, uint64(0), priced.reheaps.Load())

	// Put with matching snapshot inserts.
	priced.Put(tx1, 0)
	require.Equal(t, 1, heapLen())

	// PutMany with matching snapshot inserts.
	priced.PutMany(types.Transactions{tx2, tx3}, 0)
	require.Equal(t, 3, heapLen())

	// Reheap increments the counter.
	all.Add(tx1)
	priced.Reheap()
	require.Equal(t, uint64(1), priced.reheaps.Load())

	// After Reheap, only tx1 is in lookup so heap has 1 entry.
	require.Equal(t, 1, heapLen())

	// Put with stale snapshot (0) is a no-op.
	priced.Put(tx1, 0)
	require.Equal(t, 1, heapLen())

	// PutMany with stale snapshot (0) is a no-op.
	priced.PutMany(types.Transactions{tx2, tx3}, 0)
	require.Equal(t, 1, heapLen())

	// Put with current snapshot (1) inserts.
	priced.Put(tx2, 1)
	require.Equal(t, 2, heapLen())

	// PutMany with current snapshot (1) inserts.
	priced.PutMany(types.Transactions{tx3}, 1)
	require.Equal(t, 3, heapLen())
}

func BenchmarkListCapOneTx(b *testing.B) {
	// Generate a list of transactions to insert
	key, _ := crypto.GenerateKey()

	txs := make(types.Transactions, 32)
	for i := 0; i < len(txs); i++ {
		txs[i] = transaction(uint64(i), 0, key)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		list := newList(true)
		// Insert the transactions in a random order
		for _, v := range rand.Perm(len(txs)) {
			list.Add(txs[v], DefaultConfig.PriceBump)
		}
		b.StartTimer()
		list.Cap(list.Len() - 1)
		b.StopTimer()
	}
}

func TestSortedMapFirstElement(t *testing.T) {
	m := NewSortedMap()
	if tx := m.firstElement(); tx != nil {
		t.Fatalf("empty map first element = %v, want nil", tx)
	}
	key, _ := crypto.GenerateKey()
	for _, nonce := range []uint64{5, 3, 9} {
		m.Put(transaction(nonce, 0, key))
	}
	if got := m.firstElement().Nonce(); got != 3 {
		t.Fatalf("first element nonce = %d, want 3", got)
	}
	m.Remove(3)
	if got := m.firstElement().Nonce(); got != 5 {
		t.Fatalf("first element nonce after removal = %d, want 5", got)
	}
}

func TestListCostBetweenTracksMutations(t *testing.T) {
	key, _ := crypto.GenerateKey()
	list := newList(true)
	tx0 := pricedTransaction(0, 100000, big.NewInt(1), key)
	tx1 := pricedTransaction(1, 100000, big.NewInt(1), key)
	tx2 := pricedTransaction(2, 100000, big.NewInt(1), key)
	replacement := pricedTransaction(1, 100000, big.NewInt(2), key)
	list.Add(tx0, 0)
	list.Add(tx1, 0)
	list.Add(tx2, 0)

	want := new(uint256.Int).Add(uint256.MustFromBig(tx0.Cost()), uint256.MustFromBig(tx1.Cost()))
	require.Equal(t, want, list.costBetween(0, 2))

	inserted, old := list.Add(replacement, 0)
	require.True(t, inserted)
	require.Equal(t, tx1.Hash(), old.Hash())
	want = new(uint256.Int).Add(uint256.MustFromBig(tx0.Cost()), uint256.MustFromBig(replacement.Cost()))
	require.Equal(t, want, list.costBetween(0, 2))

	removed, invalids := list.Remove(tx0)
	require.True(t, removed)
	require.Len(t, invalids, 2)
	require.Zero(t, list.costBetween(0, 3).Cmp(new(uint256.Int)))
}

func TestListCostBetweenTracksRemovalPaths(t *testing.T) {
	key, _ := crypto.GenerateKey()
	newListWithTransactions := func() (*list, types.Transactions) {
		txs := types.Transactions{
			pricedTransaction(0, 100000, big.NewInt(1), key),
			pricedTransaction(1, 200000, big.NewInt(1), key),
			pricedTransaction(2, 100000, big.NewInt(1), key),
		}
		list := newList(true)
		for _, tx := range txs {
			list.Add(tx, 0)
		}
		return list, txs
	}
	assertCosts := func(t *testing.T, list *list, txs ...*types.Transaction) {
		t.Helper()
		want := new(uint256.Int)
		for _, tx := range txs {
			want.Add(want, uint256.MustFromBig(tx.Cost()))
		}
		require.Equal(t, want, list.costBetween(0, 3))
	}

	t.Run("forward", func(t *testing.T) {
		list, txs := newListWithTransactions()
		require.Len(t, list.Forward(1), 1)
		assertCosts(t, list, txs[1], txs[2])
	})
	t.Run("filter", func(t *testing.T) {
		list, txs := newListWithTransactions()
		removed, invalids := list.Filter(uint256.MustFromBig(txs[1].Cost()), 150000)
		require.Len(t, removed, 1)
		require.Len(t, invalids, 1)
		assertCosts(t, list, txs[0])
	})
	t.Run("cap", func(t *testing.T) {
		list, txs := newListWithTransactions()
		require.Len(t, list.Cap(2), 1)
		assertCosts(t, list, txs[0], txs[1])
	})
	t.Run("ready", func(t *testing.T) {
		list, _ := newListWithTransactions()
		require.Len(t, list.Ready(0), 3)
		assertCosts(t, list)
	})
}
