package state

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
)

func mutateForShadowTest(s *StateDB) {
	for i := 1; i <= 20; i++ {
		addr := common.BytesToAddress([]byte{0xaa, byte(i)})
		s.SetBalance(addr, uint256.NewInt(uint64(i)*1e18), tracing.BalanceChangeUnspecified)

		for j := 0; j < 5; j++ {
			s.SetState(addr, common.BytesToHash([]byte{byte(j + 1)}), common.HexToHash("0xff"))
		}
	}

	s.SetCode(common.HexToAddress("0xc0de"), []byte{0x60, 0x00, 0x60, 0x00, 0xf3}, tracing.CodeChangeUnspecified)
}

func TestDryCommitStats_CountsAndWritesNothing(t *testing.T) {
	db := NewDatabaseForTesting()

	s, err := New(types.EmptyRootHash, db)
	if err != nil {
		t.Fatal(err)
	}

	mutateForShadowTest(s)

	// A copy gets the same mutations; one does the dry run, one the real commit.
	real := s.Copy()

	st, err := s.DryCommitStats(1, true, false)
	if err != nil {
		t.Fatal(err)
	}

	if st.Accounts < 21 || st.StorageSlots == 0 || st.Codes != 1 || st.TrieNodes == 0 || st.TotalWriteBytes == 0 {
		t.Fatalf("unexpected stats: %+v", st)
	}

	if st.TotalWriteBytes != st.TrieNodeBytes+st.AccountBytes+st.StorageBytes+st.CodeBytes {
		t.Fatalf("total mismatch: %+v", st)
	}

	dryRoot := s.originalRoot

	// Nothing reached the trie database: the dry root cannot be opened.
	if _, err := New(dryRoot, db); err == nil {
		t.Fatalf("dry commit root %x is readable from the database: something was written", dryRoot)
	}

	// The real commit of the same mutations produces the same root.
	realRoot, err := real.Commit(1, true, false)
	if err != nil {
		t.Fatal(err)
	}

	if realRoot != dryRoot {
		t.Fatalf("dry root %x != real root %x", dryRoot, realRoot)
	}

	if _, err := New(realRoot, db); err != nil {
		t.Fatalf("real commit root not readable: %v", err)
	}
}
