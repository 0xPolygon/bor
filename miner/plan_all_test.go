package miner

import (
	"math/big"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

func planAllHeap(t *testing.T, n int, gas uint64) (*transactionsByPriceAndNonce, []common.Hash) {
	t.Helper()
	signer := types.LatestSigner(params.TestChainConfig)
	to := common.HexToAddress("0x1234")
	m := make(map[common.Address][]*txpool.LazyTransaction)
	var hashes []common.Hash
	for i := 0; i < n; i++ {
		k, _ := crypto.GenerateKey()
		from := crypto.PubkeyToAddress(k.PublicKey)
		tx, _ := types.SignTx(types.NewTx(&types.DynamicFeeTx{
			ChainID: params.TestChainConfig.ChainID, GasTipCap: big.NewInt(int64(1 + i)),
			GasFeeCap: big.NewInt(1e12), Gas: gas, To: &to,
		}), signer, k)
		m[from] = []*txpool.LazyTransaction{{
			Hash: tx.Hash(), Tx: tx, Gas: gas,
			GasFeeCap: uint256.MustFromBig(tx.GasFeeCap()), GasTipCap: uint256.MustFromBig(tx.GasTipCap()),
		}}
		hashes = append(hashes, tx.Hash())
	}
	return newTransactionsByPriceAndNonce(signer, m, uint256.NewInt(1), new(atomic.Bool)), hashes
}

// TestBuildTxPlanAll: no gas budget, free skip of prefetched and sent txs,
// count cap, price order.
func TestBuildTxPlanAll(t *testing.T) {
	h, hashes := planAllHeap(t, 10, 5_000_000)

	// Stock budget of 10M gas fits only 2 of these 5M-gas txs.
	if got := len(buildTxPlan(h.clone(), 10_000_000, nil)); got != 2 {
		t.Fatalf("stock plan: got %d txs, want 2", got)
	}

	prefetched, sent := &sync.Map{}, &sync.Map{}
	prefetched.Store(hashes[0], struct{}{})
	prefetched.Store(hashes[1], struct{}{})
	sent.Store(hashes[2], struct{}{})
	sent.Store(hashes[3], struct{}{})

	plan := buildTxPlanAll(h.clone(), prefetched, sent, 100, nil)
	if len(plan) != 6 {
		t.Fatalf("planAll: got %d txs, want 6 (10 - 2 prefetched - 2 sent)", len(plan))
	}
	for i := 1; i < len(plan); i++ {
		if plan[i].GasTipCap().Cmp(plan[i-1].GasTipCap()) > 0 {
			t.Fatal("planAll must keep price order")
		}
	}
	for _, tx := range plan {
		if seen(prefetched, tx.Hash()) || seen(sent, tx.Hash()) {
			t.Fatal("planAll listed a prefetched or sent tx")
		}
	}

	if got := len(buildTxPlanAll(h.clone(), prefetched, sent, 3, nil)); got != 3 {
		t.Fatalf("planAll cap: got %d, want 3", got)
	}
	// A dropped send is not in `sent`, so the next pass lists it again.
	if got := len(buildTxPlanAll(h.clone(), nil, nil, 100, nil)); got != 10 {
		t.Fatalf("planAll empty state: got %d, want 10", got)
	}
}

func TestSetPlanAll(t *testing.T) {
	defer SetPlanAll(false, 0)
	if on, c := SetPlanAll(true, 0); !on || c != planAllDefaultCap {
		t.Fatalf("default cap: %v %d", on, c)
	}
	if prefetchChanSize() != planAllChanSize {
		t.Fatal("channels must grow under planAll")
	}
	SetPlanAll(false, 0)
	if prefetchChanSize() != prefetchChanBufSize {
		t.Fatal("channels must be stock when planAll is off")
	}
}
