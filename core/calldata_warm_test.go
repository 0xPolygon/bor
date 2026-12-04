package core

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
)

// fakeTrace builds what the tracer would record for a contract that reads
//
//	balances[maker]                 (mapping at slot 3, maker from calldata)
//	orders[keccak(salt . maker)]+2  (struct field 2 of a mapping at slot 5)
//	nested[from][tokenId]           (2-level mapping at slot 7)
//	owner (slot 0)                  (constant)
//	price[oracle]                   (key read from storage: not derivable)
func fakeTrace(maker common.Address, salt, tokenId common.Hash, from, oracle common.Address) *cwTrace {
	contract := common.HexToAddress("0xc0de")
	input := []byte{0xde, 0xad, 0xbe, 0xef}
	input = append(input, padAddr(maker).Bytes()...)
	input = append(input, salt.Bytes()...)
	input = append(input, tokenId.Bytes()...)

	t := &cwTrace{input: input, from: from}
	kec := func(parts ...[]byte) common.Hash {
		var in []byte
		for _, p := range parts {
			in = append(in, p...)
		}
		h := crypto.Keccak256Hash(in)
		t.hashes = append(t.hashes, cwKecc{in: in, out: h})
		return h
	}
	slot := func(n uint64) []byte { return common.BigToHash(new(uint256.Int).SetUint64(n).ToBig()).Bytes() }
	load := func(k common.Hash) { t.loads = append(t.loads, cwLoad{addr: contract, key: k}) }

	load(kec(padAddr(maker).Bytes(), slot(3)))
	orderHash := kec(salt.Bytes(), padAddr(maker).Bytes())
	base := kec(orderHash.Bytes(), slot(5))
	k := new(uint256.Int).SetBytes32(base[:])
	load(k.AddUint64(k, 2).Bytes32())
	inner := kec(padAddr(from).Bytes(), slot(7))
	load(kec(tokenId.Bytes(), inner.Bytes()))
	load(common.Hash{})
	load(kec(padAddr(oracle).Bytes(), slot(9)))
	return t
}

func TestCalldataWarmRecipe(t *testing.T) {
	a := fakeTrace(common.HexToAddress("0xaaaa1111"), common.HexToHash("0x51"), common.HexToHash("0x71"),
		common.HexToAddress("0xf1"), common.HexToAddress("0x0a1"))
	b := fakeTrace(common.HexToAddress("0xbbbb2222"), common.HexToHash("0x52"), common.HexToHash("0x72"),
		common.HexToAddress("0xf2"), common.HexToAddress("0x0a2"))
	c := fakeTrace(common.HexToAddress("0xcccc3333"), common.HexToHash("0x53"), common.HexToHash("0x73"),
		common.HexToAddress("0xf3"), common.HexToAddress("0x0a3"))

	r := buildRecipe(a)
	if len(r.slots) != 5 {
		t.Fatalf("recipe slots %d, want 5", len(r.slots))
	}
	if rec := r.validate(b); rec != 80 {
		t.Fatalf("recall %.1f, want 80 (oracle key is not derivable)", rec)
	}
	if len(r.slots) != 4 {
		t.Fatalf("kept %d slots, want 4", len(r.slots))
	}

	want := make(map[cwLoad]bool)
	for _, l := range c.loads[:4] {
		want[l] = true
	}
	got := 0
	r.derive(c.input, c.from, func(a common.Address, s common.Hash) {
		if !want[cwLoad{addr: a, key: s}] {
			t.Errorf("derived key %x not loaded by c", s)
		}
		got++
	})
	if got != 4 {
		t.Fatalf("derived %d keys, want 4", got)
	}
}
