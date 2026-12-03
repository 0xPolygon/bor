package state

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

const testOverlayJSON = `{"accounts": {
  "0x00000000000000000000000000000000000000b2": {"balance": "0x3635c9adc5dea00000", "storage": {"0x02": "0x01", "0x01": "0x02"}},
  "0x00000000000000000000000000000000000000a1": {"balance": "0x10", "nonce": "0x0", "code": "0x6000"}
}}`

func TestShadowOverlay_DeterministicRoot(t *testing.T) {
	o1, err := ParseShadowOverlay([]byte(testOverlayJSON))
	if err != nil {
		t.Fatal(err)
	}

	o2, err := ParseShadowOverlay([]byte(testOverlayJSON))
	if err != nil {
		t.Fatal(err)
	}

	if o1.Hash() != o2.Hash() || o1.Len() != 2 {
		t.Fatalf("hash/len: %x %x %d", o1.Hash(), o2.Hash(), o1.Len())
	}

	root := func(o *ShadowOverlay) common.Hash {
		s, err := New(types.EmptyRootHash, NewDatabaseForTesting())
		if err != nil {
			t.Fatal(err)
		}

		o.Apply(s)

		return s.IntermediateRoot(true)
	}

	r1, r2 := root(o1), root(o2)
	if r1 != r2 || r1 == types.EmptyRootHash {
		t.Fatalf("roots differ or empty: %x %x", r1, r2)
	}

	s, _ := New(types.EmptyRootHash, NewDatabaseForTesting())
	o1.Apply(s)

	b2 := common.HexToAddress("0xb2")
	if s.GetBalance(b2).Hex() != "0x3635c9adc5dea00000" || s.GetState(b2, common.HexToHash("0x02")) != common.HexToHash("0x01") {
		t.Fatalf("overlay values not applied")
	}

	if len(s.GetCode(common.HexToAddress("0xa1"))) != 2 {
		t.Fatalf("code not applied")
	}

	var nilOverlay *ShadowOverlay
	nilOverlay.Apply(s) // must not panic
}

func TestShadowOverlay_BadJSON(t *testing.T) {
	if _, err := ParseShadowOverlay([]byte(`{"accounts": 5}`)); err == nil {
		t.Fatal("want error")
	}
}
