// Copyright 2025 The go-ethereum Authors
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

package locals

import (
	"fmt"
	"maps"
	"math/big"
	"math/rand"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/txpool/legacypool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/params"
)

var (
	key, _  = crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
	address = crypto.PubkeyToAddress(key.PublicKey)
	funds   = big.NewInt(1000000000000000)
	gspec   = &core.Genesis{
		Config: params.TestChainConfig,
		Alloc: types.GenesisAlloc{
			address: {Balance: funds},
		},
		BaseFee: big.NewInt(params.InitialBaseFee),
	}
	signer = types.LatestSigner(gspec.Config)
)

type testEnv struct {
	chain   *core.BlockChain
	pool    *txpool.TxPool
	tracker *TxTracker
	genDb   ethdb.Database
}

type blockingTrackerPool struct {
	nonceStarted chan struct{}
	nonceRelease chan struct{}
	startOnce    sync.Once
}

func (pool *blockingTrackerPool) Add(txs []*types.Transaction, _ bool) []error {
	return make([]error, len(txs))
}

func (pool *blockingTrackerPool) Has(common.Hash) bool {
	return false
}

func (pool *blockingTrackerPool) Nonce(common.Address) uint64 {
	pool.startOnce.Do(func() { close(pool.nonceStarted) })
	<-pool.nonceRelease
	return 0
}

func newTestEnv(t *testing.T, n int, gasTip uint64, journal string) *testEnv {
	genDb, blocks, _ := core.GenerateChainWithGenesis(gspec, ethash.NewFaker(), n, func(i int, gen *core.BlockGen) {
		tx, err := types.SignTx(types.NewTransaction(gen.TxNonce(address), common.Address{0x00}, big.NewInt(1000), params.TxGas, gen.BaseFee(), nil), signer, key)
		if err != nil {
			panic(err)
		}
		gen.AddTx(tx)
	})

	db := rawdb.NewMemoryDatabase()
	chain, _ := core.NewBlockChain(db, gspec, ethash.NewFaker(), nil)

	legacyPool := legacypool.New(legacypool.DefaultConfig, chain)
	pool, err := txpool.New(gasTip, chain, []txpool.SubPool{legacyPool})
	if err != nil {
		t.Fatalf("Failed to create tx pool: %v", err)
	}
	if n, err := chain.InsertChain(blocks, false); err != nil {
		t.Fatalf("Failed to process block %d: %v", n, err)
	}
	if err := pool.Sync(); err != nil {
		t.Fatalf("Failed to sync the txpool, %v", err)
	}
	return &testEnv{
		chain:   chain,
		pool:    pool,
		tracker: New(journal, time.Minute, gspec.Config, pool),
		genDb:   genDb,
	}
}

func (env *testEnv) close() {
	env.chain.Stop()
}

// nolint:unused
func (env *testEnv) setGasTip(gasTip uint64) {
	env.pool.SetGasTip(new(big.Int).SetUint64(gasTip))
}

// nolint:unused
func (env *testEnv) makeTx(nonce uint64, gasPrice *big.Int) *types.Transaction {
	if nonce == 0 {
		head := env.chain.CurrentHeader()
		state, _ := env.chain.StateAt(head.Root)
		nonce = state.GetNonce(address)
	}
	if gasPrice == nil {
		gasPrice = big.NewInt(params.GWei)
	}
	tx, _ := types.SignTx(types.NewTransaction(nonce, common.Address{0x00}, big.NewInt(1000), params.TxGas, gasPrice, nil), signer, key)
	return tx
}

func (env *testEnv) makeTxs(n int) []*types.Transaction {
	head := env.chain.CurrentHeader()
	state, _ := env.chain.StateAt(head.Root)
	nonce := state.GetNonce(address)

	var txs []*types.Transaction
	for i := 0; i < n; i++ {
		tx, _ := types.SignTx(types.NewTransaction(nonce+uint64(i), common.Address{0x00}, big.NewInt(1000), params.TxGas, big.NewInt(params.GWei), nil), signer, key)
		txs = append(txs, tx)
	}
	return txs
}

// nolint:unused
func (env *testEnv) commit() {
	head := env.chain.CurrentBlock()
	block := env.chain.GetBlock(head.Hash(), head.Number.Uint64())
	blocks, _ := core.GenerateChain(env.chain.Config(), block, ethash.NewFaker(), env.genDb, 1, func(i int, gen *core.BlockGen) {
		tx, err := types.SignTx(types.NewTransaction(gen.TxNonce(address), common.Address{0x00}, big.NewInt(1000), params.TxGas, gen.BaseFee(), nil), signer, key)
		if err != nil {
			panic(err)
		}
		gen.AddTx(tx)
	})
	env.chain.InsertChain(blocks, false)
	if err := env.pool.Sync(); err != nil {
		panic(err)
	}
}

func TestResubmit(t *testing.T) {
	env := newTestEnv(t, 10, 0, "")
	defer env.close()

	txs := env.makeTxs(10)
	txsA := txs[:len(txs)/2]
	txsB := txs[len(txs)/2:]
	env.pool.Add(txsA, true)

	pending, queued := env.pool.ContentFrom(address)
	if len(pending) != len(txsA) || len(queued) != 0 {
		t.Fatalf("Unexpected txpool content: %d, %d", len(pending), len(queued))
	}
	env.tracker.TrackAll(txs)
	env.tracker.Track(env.makeTx(1, nil))

	result := env.tracker.inspect(env.tracker.snapshot())
	if result.numOk != len(txsA) || len(result.missing) != len(txsB) {
		t.Fatalf("Unexpected inspection result, present: %d, missing: %d", result.numOk, len(result.missing))
	}
	resubmit := env.tracker.recheck(true)
	if len(resubmit) != len(txsB) {
		t.Fatalf("Unexpected transactions to resubmit, got: %d, want: %d", len(resubmit), len(txsB))
	}
	env.tracker.mu.Lock()
	allCopy := maps.Clone(env.tracker.all)
	env.tracker.mu.Unlock()

	if len(allCopy) != len(txs) {
		t.Fatalf("Unexpected transactions being tracked, got: %d, want: %d", len(allCopy), len(txs))
	}
}

func TestRecheckPrunesEmptySenders(t *testing.T) {
	for _, keepPending := range []bool{false, true} {
		t.Run(fmt.Sprintf("keepPending=%t", keepPending), func(t *testing.T) {
			env := newTestEnv(t, 2, 0, "")
			defer env.close()
			stale := env.makeTx(1, nil)
			pending := env.makeTx(2, nil)
			env.tracker.Track(stale)
			want := 0
			if keepPending {
				env.tracker.Track(pending)
				want = 1
			}
			for i := 0; i < 2; i++ {
				resubmits := env.tracker.recheck(false)
				if len(env.tracker.all) != want || len(env.tracker.byAddr) != want {
					t.Fatalf("Tracked transactions: %d, senders: %d, want both %d", len(env.tracker.all), len(env.tracker.byAddr), want)
				}
				if len(resubmits) != want || (want == 1 && resubmits[0].Hash() != pending.Hash()) {
					t.Fatalf("Unexpected resubmissions: %v", resubmits)
				}
			}
			env.tracker.Track(pending)
			if txs := env.tracker.byAddr[address]; txs == nil || txs.Len() != 1 {
				t.Fatal("Pending transaction missing after tracking sender again")
			}
		})
	}
}

func TestRecheckDoesNotBlockTrack(t *testing.T) {
	pool := &blockingTrackerPool{
		nonceStarted: make(chan struct{}),
		nonceRelease: make(chan struct{}),
	}
	defer func() {
		select {
		case <-pool.nonceRelease:
		default:
			close(pool.nonceRelease)
		}
	}()
	tracker := &TxTracker{
		all:    make(map[common.Hash]*types.Transaction),
		byAddr: make(map[common.Address]*legacypool.SortedMap),
		pool:   pool,
		signer: signer,
	}
	env := newTestEnv(t, 0, 0, "")
	defer env.close()
	txs := env.makeTxs(2)
	tracker.Track(txs[0])

	recheckDone := make(chan []*types.Transaction, 1)
	go func() { recheckDone <- tracker.recheck(false) }()
	select {
	case <-pool.nonceStarted:
	case <-time.After(time.Second):
		t.Fatal("Recheck did not inspect txpool state")
	}

	trackDone := make(chan struct{})
	go func() {
		tracker.Track(txs[1])
		close(trackDone)
	}()
	select {
	case <-trackDone:
	case <-time.After(time.Second):
		t.Fatal("Track blocked on a txpool state lookup")
	}
	close(pool.nonceRelease)
	resubmits := <-recheckDone

	if len(resubmits) != 1 || resubmits[0].Hash() != txs[0].Hash() {
		t.Fatalf("Unexpected transactions to resubmit: %v", resubmits)
	}
	if len(tracker.all) != len(txs) {
		t.Fatalf("Unexpected transactions being tracked, got: %d, want: %d", len(tracker.all), len(txs))
	}
}

func TestJournal(t *testing.T) {
	journalPath := filepath.Join(t.TempDir(), fmt.Sprintf("%d", rand.Int63()))
	env := newTestEnv(t, 10, 0, journalPath)
	defer env.close()

	env.tracker.Start()
	defer env.tracker.Stop()

	txs := env.makeTxs(10)
	txsA := txs[:len(txs)/2]
	txsB := txs[len(txs)/2:]
	env.pool.Add(txsA, true)

	pending, queued := env.pool.ContentFrom(address)
	if len(pending) != len(txsA) || len(queued) != 0 {
		t.Fatalf("Unexpected txpool content: %d, %d", len(pending), len(queued))
	}
	env.tracker.TrackAll(txsA)
	env.tracker.TrackAll(txsB)
	env.tracker.recheck(true) // manually rejournal the tracker

	// Make sure all the transactions are properly journalled
	trackerB := New(journalPath, time.Minute, gspec.Config, env.pool)
	trackerB.journal.load(func(transactions []*types.Transaction) []error {
		trackerB.TrackAll(transactions)
		return nil
	})

	trackerB.mu.Lock()
	allCopy := maps.Clone(trackerB.all)
	trackerB.mu.Unlock()

	if len(allCopy) != len(txs) {
		t.Fatalf("Unexpected transactions being tracked, got: %d, want: %d", len(allCopy), len(txs))
	}
}

// Conditional txs must not be tracked: resubmitting them would undo the pool's
// conditional lifetime, and the journal would replay them as plain txs.
func TestTrackSkipsConditional(t *testing.T) {
	env := newTestEnv(t, 1, 0, "")
	defer env.close()

	txs := env.makeTxs(2)
	txs[1].PutOptions(&types.OptionsPIP15{})
	env.tracker.TrackAll(txs)

	env.tracker.mu.Lock()
	defer env.tracker.mu.Unlock()
	if _, ok := env.tracker.all[txs[0].Hash()]; !ok {
		t.Fatal("plain tx not tracked")
	}
	if _, ok := env.tracker.all[txs[1].Hash()]; ok {
		t.Fatal("conditional tx tracked")
	}
}

// TestBaseFeeFloorRejectIsFinal checks a refusal below the producers' base fee
// floor is returned to RPC callers instead of being tracked and resubmitted.
func TestBaseFeeFloorRejectIsFinal(t *testing.T) {
	err := fmt.Errorf("%w: fee cap 1 below base fee floor 2 plus minimum tip 3", legacypool.ErrBelowBaseFeeFloor)
	if IsTemporaryReject(err) {
		t.Fatal("floor refusal treated as temporary")
	}
	if !IsTemporaryReject(txpool.ErrUnderpriced) {
		t.Fatal("plain underpriced no longer temporary")
	}
}

// floorRefusingPool refuses every transaction below the base fee floor.
type floorRefusingPool struct{ err error }

func (pool *floorRefusingPool) Add(txs []*types.Transaction, _ bool) []error {
	errs := make([]error, len(txs))
	for i := range errs {
		errs[i] = pool.err
	}
	return errs
}
func (pool *floorRefusingPool) Has(common.Hash) bool        { return false }
func (pool *floorRefusingPool) Nonce(common.Address) uint64 { return 0 }

// TestResubmitDropsFloorRefused checks a tracked transaction swept below the
// floor and refused on resubmission stops being tracked, while a temporary
// refusal keeps it.
func TestResubmitDropsFloorRefused(t *testing.T) {
	env := newTestEnv(t, 0, 0, "")
	defer env.close()
	txs := env.makeTxs(2)

	for _, tc := range []struct {
		err  error
		kept int
	}{
		{fmt.Errorf("%w: fee cap 1 below base fee floor 2 plus minimum tip 3", legacypool.ErrBelowBaseFeeFloor), 0},
		{txpool.ErrUnderpriced, 2},
	} {
		tracker := &TxTracker{
			all:    make(map[common.Hash]*types.Transaction),
			byAddr: make(map[common.Address]*legacypool.SortedMap),
			pool:   &floorRefusingPool{err: tc.err},
			signer: signer,
		}
		tracker.TrackAll(txs)
		tracker.resubmit(txs)
		if len(tracker.all) != tc.kept || (tc.kept == 0 && len(tracker.byAddr) != 0) {
			t.Fatalf("err %v: %d tracked, %d senders, want %d tracked", tc.err, len(tracker.all), len(tracker.byAddr), tc.kept)
		}
	}
}

// TestResubmitKeepsSameNonceReplacement checks dropping a floor-refused tx does
// not unlink a replacement with the same nonce tracked in the meantime.
func TestResubmitKeepsSameNonceReplacement(t *testing.T) {
	env := newTestEnv(t, 0, 0, "")
	defer env.close()
	refused := env.makeTxs(1)[0]
	replacement, err := types.SignTx(types.NewTransaction(refused.Nonce(), common.Address{0x01}, big.NewInt(1), params.TxGas, new(big.Int).Mul(refused.GasPrice(), big.NewInt(2)), nil), signer, key)
	if err != nil {
		t.Fatal(err)
	}
	tracker := &TxTracker{
		all:    make(map[common.Hash]*types.Transaction),
		byAddr: make(map[common.Address]*legacypool.SortedMap),
		pool:   &floorRefusingPool{err: legacypool.ErrBelowBaseFeeFloor},
		signer: signer,
	}
	tracker.Track(refused)
	tracker.Track(replacement)
	tracker.resubmit([]*types.Transaction{refused})

	if _, ok := tracker.all[refused.Hash()]; ok {
		t.Fatal("refused tx still tracked")
	}
	if list := tracker.byAddr[address]; list == nil || list.Get(refused.Nonce()) == nil || list.Get(refused.Nonce()).Hash() != replacement.Hash() {
		t.Fatal("replacement unlinked from its sender")
	}
}
