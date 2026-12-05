package state

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/blockstm"
)

// TestPDB_ShadowSkipKeys: a stale read of a skipped key validates; other keys
// still fail; Reset clears the skip set so real runs never inherit it.
func TestPDB_ShadowSkipKeys(t *testing.T) {
	pdb, store, bals := newTestPDB(t, 5)
	pdb.EnableReadTracking()
	addr := common.HexToAddress("0x1")
	hot := blockstm.NewStateKey(addr, common.HexToHash("0x2"))
	store.WriteInc(hot, 2, 0, common.HexToHash("0xaa"))
	pdb.GetState(addr, common.HexToHash("0x2"))
	store.WriteInc(hot, 2, 1, common.HexToHash("0xbb")) // makes the read stale

	if pdb.Validate() {
		t.Fatal("stale read must fail without skip")
	}
	pdb.ShadowSkipKeys = map[blockstm.Key]struct{}{hot: {}}
	if !pdb.Validate() {
		t.Fatal("stale read of a skipped key must validate")
	}

	other := blockstm.NewStateKey(addr, common.HexToHash("0x3"))
	store.WriteInc(other, 2, 0, common.HexToHash("0x01"))
	pdb.GetState(addr, common.HexToHash("0x3"))
	store.WriteInc(other, 2, 1, common.HexToHash("0x02"))
	if pdb.Validate() {
		t.Fatal("non-skipped stale read must still fail")
	}

	pdb.Reset(5, pdb.base, store, bals)
	if pdb.ShadowSkipKeys != nil {
		t.Fatal("Reset must clear ShadowSkipKeys")
	}
}
