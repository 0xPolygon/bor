package rawdb

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

func TestBorTransactionBlockSelection(t *testing.T) {
	db := NewMemoryDatabase()
	defer db.Close()
	const height = 42
	old, current := common.Hash{1}, common.Hash{2}
	for _, hash := range []common.Hash{old, current} {
		WriteBody(db, hash, height, &types.Body{})
		WriteBorTxLookupEntry(db, hash, height)
	}
	WriteCanonicalHash(db, current, height)
	oldTx := types.GetDerivedBorTxHash(borReceiptKey(height, old))
	currentTx := types.GetDerivedBorTxHash(borReceiptKey(height, current))
	if tx, _, _, _ := ReadBorTransaction(db, oldTx); tx != nil {
		t.Fatal("unexpected canonical transaction for previous block")
	}
	if tx, _, _, _ := ReadBorTransactionWithBlockHash(db, oldTx, current); tx != nil {
		t.Fatal("accepted mismatched block")
	}
	if tx, h, n, _ := ReadBorTransactionWithBlockHash(db, oldTx, old); tx == nil || h != old || n != height {
		t.Fatal("missing explicitly selected transaction")
	}
	if tx, h, n, _ := ReadBorTransaction(db, currentTx); tx == nil || h != current || n != height {
		t.Fatal("missing canonical transaction")
	}
}

func TestBorTransactionIncompleteLookup(t *testing.T) {
	db := NewMemoryDatabase()
	defer db.Close()
	const height = 42
	hash := common.Hash{3}
	txHash := types.GetDerivedBorTxHash(borReceiptKey(height, hash))
	checkMissing := func() {
		t.Helper()
		tx, h, n, index := ReadBorTransaction(db, txHash)
		if tx != nil || h != (common.Hash{}) || n != 0 || index != 0 {
			t.Fatalf("unexpected transaction metadata: %v %v %d %d", tx, h, n, index)
		}
	}
	checkMissing()
	if tx, _, _, _ := ReadBorTransactionWithBlockHash(db, txHash, hash); tx != nil {
		t.Fatal("explicit block lookup without an index returned a transaction")
	}
	WriteBorTxLookupEntry(db, hash, height)
	checkMissing()
	WriteCanonicalHash(db, hash, height)
	checkMissing()
}
