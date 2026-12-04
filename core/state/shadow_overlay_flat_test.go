package state

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/holiman/uint256"
)

func TestShadowOverlayFlatMatchesApply(t *testing.T) {
	db := NewDatabase(triedb.NewDatabase(rawdb.NewMemoryDatabase(), nil), nil)
	st, err := New(types.EmptyRootHash, db)
	if err != nil {
		t.Fatal(err)
	}
	exch := common.HexToAddress("0xe0")  // contract with storage, overlay sets one slot
	op := common.HexToAddress("0x0b")    // operator, does not exist in base
	other := common.HexToAddress("0x0c") // untouched account
	st.getOrNewStateObject(exch).SetBalance(uint256.NewInt(7))
	st.SetState(exch, common.HexToHash("0x01"), common.HexToHash("0x11"))
	st.SetState(exch, common.HexToHash("0x02"), common.HexToHash("0x22"))
	st.getOrNewStateObject(other).SetBalance(uint256.NewInt(9))
	root, err := st.Commit(0, false, false)
	if err != nil {
		t.Fatal(err)
	}

	o, err := ParseShadowOverlay([]byte(`{"accounts":{
		"0x000000000000000000000000000000000000000b":{"balance":"0x64","nonce":"0x3"},
		"0x00000000000000000000000000000000000000e0":{"storage":{"0x01":"0x99"}}}}`))
	if err != nil {
		t.Fatal(err)
	}

	read := func(flat bool) []string {
		ShadowOverlayFlat.Store(flat)
		defer ShadowOverlayFlat.Store(false)
		s, err := New(root, db)
		if err != nil {
			t.Fatal(err)
		}
		o.ApplyPrefetch(s)
		c := s.Copy()
		if flat && len(c.stateObjects) != 0 {
			t.Fatalf("flat copy carries %d objects", len(c.stateObjects))
		}
		return []string{
			c.GetBalance(op).String(), uint256.NewInt(c.GetNonce(op)).String(),
			c.GetState(exch, common.HexToHash("0x01")).Hex(), c.GetState(exch, common.HexToHash("0x02")).Hex(),
			c.GetBalance(exch).String(), c.GetBalance(other).String(),
		}
	}

	want, got := read(false), read(true)
	for i := range want {
		if want[i] != got[i] {
			t.Fatalf("read %d: apply %s, flat %s", i, want[i], got[i])
		}
	}
	if want[0] != "100" || want[2] != common.HexToHash("0x99").Hex() || want[3] != common.HexToHash("0x22").Hex() {
		t.Fatalf("unexpected values %v", want)
	}
}
