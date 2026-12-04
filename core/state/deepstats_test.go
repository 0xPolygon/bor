package state

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/holiman/uint256"
)

func TestDeepStatsClassification(t *testing.T) {
	DeepStats.Store(true)
	defer DeepStats.Store(false)

	db := NewDatabase(triedb.NewDatabase(rawdb.NewMemoryDatabase(), nil), nil)
	st, err := New(types.EmptyRootHash, db)
	if err != nil {
		t.Fatal(err)
	}
	a := common.HexToAddress("0x1111111111111111111111111111111111111111")
	s1, s2 := common.HexToHash("0x01"), common.HexToHash("0x02")
	st.getOrNewStateObject(a).SetBalance(uint256.NewInt(1))
	st.SetState(a, s1, common.HexToHash("0xaa"))
	st.SetState(a, s2, common.HexToHash("0xbb"))
	root, err := st.Commit(0, false, false)
	if err != nil {
		t.Fatal(err)
	}

	// Build 1: prefetch reads s2 only. Build 2 (a new cache) will miss it.
	pf1, _, err := db.ReadersWithCacheStats(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pf1.Storage(a, s2); err != nil {
		t.Fatal(err)
	}

	pf, proc, err := db.ReadersWithCacheStats(root)
	if err != nil {
		t.Fatal(err)
	}
	dr := proc.(DeepReader)
	dr.EnableDeep()

	// Prefetch warms the account and s1 in this cache.
	if _, err := pf.Account(a); err != nil {
		t.Fatal(err)
	}
	if _, err := pf.Storage(a, s1); err != nil {
		t.Fatal(err)
	}

	// Process: hit s1 twice (unique used once), miss s2 (prefetched in the other cache).
	for range 2 {
		if _, err := proc.Storage(a, s1); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := proc.Storage(a, s2); err != nil {
		t.Fatal(err)
	}
	// A slot no prefetcher ever read.
	if _, err := proc.Storage(a, common.HexToHash("0x03")); err != nil {
		t.Fatal(err)
	}

	misses := dr.DrainDeep()
	if len(misses) != 2 {
		t.Fatalf("misses %d, want 2", len(misses))
	}
	if !misses[0].Storage || !misses[0].OtherCache || misses[0].Race {
		t.Fatalf("s2 miss: %+v, want storage + other cache", misses[0])
	}
	if misses[1].OtherCache || misses[1].Race {
		t.Fatalf("fresh slot miss: %+v, want plain", misses[1])
	}
	if len(dr.DrainDeep()) != 0 {
		t.Fatal("drain must clear the log")
	}
	if got := proc.GetPrefetchStats().StorageHitFromPrefetchUnique; got != 1 {
		t.Fatalf("unique used storage %d, want 1", got)
	}

	// Without EnableDeep, a process reader logs nothing.
	_, proc2, _ := db.ReadersWithCacheStats(root)
	if _, err := proc2.Storage(a, common.HexToHash("0x04")); err != nil {
		t.Fatal(err)
	}
	if n := len(proc2.(DeepReader).DrainDeep()); n != 0 {
		t.Fatalf("disabled reader logged %d misses", n)
	}
}
