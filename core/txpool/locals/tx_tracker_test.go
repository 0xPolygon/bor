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
	"math"
	"math/big"
	"math/rand"
	"os"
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
	"github.com/holiman/uint256"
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

// Limits the test trackers run with, away from the defaults.
const (
	maxAccountTxs = 32
	maxSlots      = 128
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
		tracker: New(journal, time.Minute, Limits{AccountTxs: maxAccountTxs, Slots: maxSlots, Lifetime: time.Hour}, gspec.Config, pool),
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
	trackerB := New(journalPath, time.Minute, Limits{}, gspec.Config, env.pool)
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
	if n := env.tracker.TrackAll(txs); n != 1 {
		t.Fatalf("tracked %d txs, want 1", n)
	}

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
		if want := tc.kept * numSlots(txs[0]); tracker.slots != want {
			t.Fatalf("err %v: %d slots tracked, want %d", tc.err, tracker.slots, want)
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

// TestResubmitReportsFloorDrop checks dropping floor-refused transactions is
// counted and updates the tracked gauge. It must not run in parallel: the
// metrics are process-global.
func TestResubmitReportsFloorDrop(t *testing.T) {
	env := newTestEnv(t, 0, 0, "")
	defer env.close()
	txs := env.makeTxs(2)
	tracker := &TxTracker{
		all:    make(map[common.Hash]*types.Transaction),
		byAddr: make(map[common.Address]*legacypool.SortedMap),
		pool:   &floorRefusingPool{err: legacypool.ErrBelowBaseFeeFloor},
		signer: signer,
	}
	tracker.TrackAll(txs)
	localGauge.Update(-1)
	before := floorDroppedMeter.Snapshot().Count()
	tracker.resubmit(txs)
	if got := floorDroppedMeter.Snapshot().Count() - before; got != 2 {
		t.Fatalf("floor-dropped meter moved by %d, want 2", got)
	}
	if got := localGauge.Snapshot().Value(); got != 0 {
		t.Fatalf("tracked gauge %d, want 0", got)
	}
}

// txWith signs a transaction from the test account. The payload sets both its
// hash and its size.
func txWith(nonce uint64, data []byte) *types.Transaction {
	tx, _ := types.SignTx(types.NewTransaction(nonce, common.Address{0x00}, big.NewInt(1000), params.TxGas, big.NewInt(params.GWei), data), signer, key)
	return tx
}

func TestTrackReplacesSameNonce(t *testing.T) {
	env := newTestEnv(t, 1, 0, "")
	defer env.close()

	large, small := txWith(7, make([]byte, txSlotSize)), txWith(7, nil)
	for _, tx := range []*types.Transaction{large, small} {
		if !env.tracker.Track(tx) {
			t.Fatalf("tx %x not tracked", tx.Hash())
		}
	}
	tracker := env.tracker
	if _, ok := tracker.all[small.Hash()]; !ok || len(tracker.all) != 1 {
		t.Fatalf("want only the replacement tracked, got %d txs", len(tracker.all))
	}
	if n := tracker.byAddr[address].Len(); n != 1 {
		t.Fatalf("want 1 tx for the account, got %d", n)
	}
	if tracker.slots != 1 {
		t.Fatalf("want 1 slot in use, got %d", tracker.slots)
	}
}

func TestTrackAccountLimit(t *testing.T) {
	env := newTestEnv(t, 1, 0, "")
	defer env.close()

	nonce := env.pool.Nonce(address)
	txs := make([]*types.Transaction, maxAccountTxs+1)
	for i := range txs {
		txs[i] = txWith(nonce+uint64(i), nil)
	}
	if n := env.tracker.TrackAll(txs); n != maxAccountTxs {
		t.Fatalf("tracked %d txs, want %d", n, maxAccountTxs)
	}
	if env.tracker.Track(txWith(nonce+maxAccountTxs+1, nil)) {
		t.Fatal("tracked a new nonce past the account limit")
	}
	if !env.tracker.Track(txWith(nonce, []byte{1})) {
		t.Fatal("replacement of a tracked nonce refused at the account limit")
	}
	if n := len(env.tracker.all); n != maxAccountTxs {
		t.Fatalf("tracking %d txs, want %d", n, maxAccountTxs)
	}
}

func TestTrackSlotLimit(t *testing.T) {
	small, large := txWith(1, nil), txWith(1, make([]byte, txSlotSize))

	tests := []struct {
		name    string
		tracked *types.Transaction // tracked beforehand at the same nonce
		free    int                // slots left before tx arrives
		tx      *types.Transaction
		want    bool
	}{
		{"fits exactly", nil, 1, small, true},
		{"too large", nil, 1, large, false},
		{"smaller replacement", large, 0, small, true},
		{"larger replacement fits", small, 1, large, true},
		{"larger replacement too large", small, 0, large, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newTestEnv(t, 1, 0, "")
			defer env.close()

			tracker := env.tracker
			wantSlots := maxSlots - tt.free
			if tt.tracked != nil {
				tracker.Track(tt.tracked)
			}
			tracker.slots = wantSlots

			if got := tracker.Track(tt.tx); got != tt.want {
				t.Fatalf("Track = %v, want %v", got, tt.want)
			}
			kept := tt.tracked
			if tt.want {
				kept = tt.tx
				wantSlots += numSlots(tt.tx)
				if tt.tracked != nil {
					wantSlots -= numSlots(tt.tracked)
				}
			}
			if tracker.slots != wantSlots {
				t.Fatalf("slots = %d, want %d", tracker.slots, wantSlots)
			}
			if kept == nil {
				if len(tracker.all) != 0 {
					t.Fatalf("tracking %d txs, want none", len(tracker.all))
				}
				return
			}
			if _, ok := tracker.all[kept.Hash()]; !ok || len(tracker.all) != 1 {
				t.Fatalf("want only %x tracked, got %d txs", kept.Hash(), len(tracker.all))
			}
			if got := tracker.byAddr[address].Get(1); got.Hash() != kept.Hash() {
				t.Fatalf("account tracks %x, want %x", got.Hash(), kept.Hash())
			}
		})
	}
}

func TestRecheckReleasesStale(t *testing.T) {
	env := newTestEnv(t, 1, 0, "")
	defer env.close()

	tracker := env.tracker
	nonce := env.pool.Nonce(address)
	tracker.TrackAll([]*types.Transaction{txWith(nonce, make([]byte, txSlotSize)), txWith(nonce+1, nil)})
	if tracker.slots != 3 {
		t.Fatalf("slots = %d, want 3", tracker.slots)
	}

	env.commit()
	tracker.recheck(false)
	if len(tracker.all) != 1 || tracker.slots != 1 {
		t.Fatalf("after one stale tx: %d txs, %d slots", len(tracker.all), tracker.slots)
	}

	env.commit()
	tracker.recheck(false)
	if len(tracker.all) != 0 || tracker.slots != 0 {
		t.Fatalf("after all stale: %d txs, %d slots", len(tracker.all), tracker.slots)
	}
}

// Included txs hold their slots until the next recheck, which must not get a
// sender refused in the meantime.
func TestTrackReleasesIncluded(t *testing.T) {
	tests := []struct {
		name    string
		tracked int // txs of the sender tracked beforehand
		full    bool
	}{
		{"account limit", maxAccountTxs, false},
		{"slot limit", 3, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newTestEnv(t, 1, 0, "")
			defer env.close()

			tracker := env.tracker
			nonce := env.pool.Nonce(address)
			txs := make([]*types.Transaction, tt.tracked)
			for i := range txs {
				txs[i] = txWith(nonce+uint64(i), nil)
			}
			tracker.TrackAll(txs)
			if tt.full {
				tracker.slots = maxSlots
			}
			slots := tracker.slots

			next := txWith(nonce+uint64(tt.tracked), nil)
			if tracker.Track(next) {
				t.Fatal("tracked past the limit with nothing included")
			}
			if len(tracker.all) != tt.tracked || tracker.slots != slots {
				t.Fatalf("refusal changed the tracked set: %d txs, %d slots", len(tracker.all), tracker.slots)
			}

			env.commit()
			env.commit()
			if !tracker.Track(next) {
				t.Fatal("refused while included txs still held slots")
			}
			if len(tracker.all) != tt.tracked-1 || tracker.slots != slots-1 {
				t.Fatalf("after two included and one new: %d txs, %d slots", len(tracker.all), tracker.slots)
			}
			account := tracker.byAddr[address]
			if account.Get(nonce+1) != nil || account.Get(nonce+2) == nil || account.Len() != tt.tracked-1 {
				t.Fatal("want exactly the two included txs dropped")
			}
		})
	}
}

func TestRecheckDropsExpired(t *testing.T) {
	tests := []struct {
		lifetime, want time.Duration
	}{
		{time.Hour, time.Hour},
		{0, legacypool.DefaultConfig.Lifetime},
		{-time.Minute, legacypool.DefaultConfig.Lifetime},
	}
	for _, tt := range tests {
		t.Run(tt.lifetime.String(), func(t *testing.T) {
			env := newTestEnv(t, 1, 0, "")
			defer env.close()

			// Above a nonce gap, so neither tx ever goes stale.
			tracker := New("", time.Minute, Limits{Lifetime: tt.lifetime}, gspec.Config, env.pool)
			nonce := env.pool.Nonce(address) + 10
			old, fresh := txWith(nonce, make([]byte, txSlotSize)), txWith(nonce+1, nil)
			old.SetTime(time.Now().Add(-tt.want - time.Minute))
			fresh.SetTime(time.Now().Add(-tt.want + time.Minute))
			tracker.TrackAll([]*types.Transaction{old, fresh})

			resubmits := tracker.recheck(false)
			if len(resubmits) != 1 || resubmits[0].Hash() != fresh.Hash() {
				t.Fatalf("want only the fresh tx resubmitted, got %d txs", len(resubmits))
			}
			if _, ok := tracker.all[fresh.Hash()]; !ok || len(tracker.all) != 1 {
				t.Fatalf("want only the fresh tx tracked, got %d txs", len(tracker.all))
			}
			if n := tracker.byAddr[address].Len(); n != 1 {
				t.Fatalf("want 1 tx for the account, got %d", n)
			}
			if tracker.slots != 1 {
				t.Fatalf("slots = %d, want 1", tracker.slots)
			}
		})
	}
}

func TestLimits(t *testing.T) {
	def := legacypool.DefaultConfig
	tests := []struct {
		name              string
		limits            Limits
		accountTxs, slots int
		lifetime          time.Duration
	}{
		{"unset", Limits{}, int(def.AccountLocals), int(def.GlobalLocals), def.Lifetime},
		{"set", Limits{AccountTxs: 7, Slots: 9, Lifetime: time.Minute}, 7, 9, time.Minute},
		{"out of range", Limits{AccountTxs: math.MaxUint64, Slots: math.MaxInt + 1, Lifetime: -time.Minute}, int(def.AccountLocals), int(def.GlobalLocals), def.Lifetime},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.limits.maxAccountTxs(); got != tt.accountTxs {
				t.Errorf("account txs = %d, want %d", got, tt.accountTxs)
			}
			if got := tt.limits.maxSlots(); got != tt.slots {
				t.Errorf("slots = %d, want %d", got, tt.slots)
			}
			if got := tt.limits.lifetime(); got != tt.lifetime {
				t.Errorf("lifetime = %v, want %v", got, tt.lifetime)
			}
		})
	}
}

// A tx the limits keep out is counted, and warned about once per interval.
func TestTrackNotesUntracked(t *testing.T) {
	env := newTestEnv(t, 1, 0, "")
	defer env.close()

	tracker := env.tracker
	nonce := env.pool.Nonce(address)
	count := func() int64 { return untrackedMeter.Snapshot().Count() }

	conditional := txWith(nonce, nil)
	conditional.PutOptions(&types.OptionsPIP15{})
	start := count()
	if tracker.Track(conditional) || !tracker.Track(txWith(nonce, nil)) {
		t.Fatal("want the conditional tx ignored and the plain one tracked")
	}
	if count() != start || !tracker.warned.IsZero() {
		t.Fatal("noted a tx that no limit kept out")
	}

	tracker.slots = maxSlots
	if tracker.Track(txWith(nonce+1, nil)) {
		t.Fatal("tracked past the slot limit")
	}
	first := tracker.warned
	if count() != start+1 || first.IsZero() {
		t.Fatalf("after one refusal: count %d, warned %v", count()-start, first)
	}
	if tracker.Track(txWith(nonce+1, nil)) || count() != start+2 || !tracker.warned.Equal(first) {
		t.Fatal("want a second refusal counted without a second warning")
	}

	tracker.warned = time.Now().Add(-recheckInterval)
	if tracker.Track(txWith(nonce+1, nil)) || !tracker.warned.After(first) {
		t.Fatal("want a warning again once the interval has passed")
	}
}

func TestJournalBudget(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "journal")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	journalPath := filepath.Join(dir, "transactions.rlp")
	env := newTestEnv(t, 1, 0, journalPath)
	defer env.close()

	tracker := env.tracker
	if err := tracker.journal.setupWriter(); err != nil {
		t.Fatal(err)
	}
	defer tracker.journal.close()

	onDisk := func() int {
		var n int
		err := newTxJournal(journalPath).load(func(txs []*types.Transaction) []error {
			n += len(txs)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	nonce := env.pool.Nonce(address)

	tracker.journaled = maxSlots - 1
	tracker.Track(txWith(nonce, nil))
	tracker.Track(txWith(nonce+1, nil))
	if n := onDisk(); n != 1 || tracker.journaled != maxSlots {
		t.Fatalf("at the budget: %d txs on disk, %d slots journaled", n, tracker.journaled)
	}

	tracker.recheck(false)
	if n := onDisk(); n != 2 || tracker.journaled != 0 {
		t.Fatalf("after the early rotation: %d txs on disk, %d slots journaled", n, tracker.journaled)
	}

	tracker.Track(txWith(nonce+2, nil))
	tracker.recheck(false)
	if n := onDisk(); n != 3 || tracker.journaled != 1 {
		t.Fatalf("within the budget: %d txs on disk, %d slots journaled", n, tracker.journaled)
	}

	// A rotation that fails leaves the budget spent, so the next recheck retries.
	tracker.journaled = maxSlots
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	tracker.recheck(false)
	if tracker.journaled != maxSlots {
		t.Fatalf("failed rotation reset the budget to %d", tracker.journaled)
	}
}

// txOfSize signs a transaction whose encoding is exactly size bytes long.
func txOfSize(t *testing.T, size uint64) *types.Transaction {
	t.Helper()
	data := int64(size)
	for range 8 {
		tx := txWith(0, make([]byte, data))
		if tx.Size() == size {
			return tx
		}
		data += int64(size) - int64(tx.Size())
	}
	t.Fatalf("no transaction of %d bytes", size)
	return nil
}

func TestNumSlots(t *testing.T) {
	tests := []struct {
		size uint64
		want int
	}{
		{txSlotSize - 1, 1},
		{txSlotSize, 1},
		{txSlotSize + 1, 2},
		{2 * txSlotSize, 2},
	}
	for _, tt := range tests {
		if got := numSlots(txOfSize(t, tt.size)); got != tt.want {
			t.Errorf("numSlots(%d bytes) = %d, want %d", tt.size, got, tt.want)
		}
	}
}

func TestTrackIgnored(t *testing.T) {
	config := params.MergedTestChainConfig
	conditional := txWith(1, nil)
	conditional.PutOptions(&types.OptionsPIP15{})

	tests := []struct {
		name string
		tx   *types.Transaction
	}{
		{"blob", types.MustSignNewTx(key, types.LatestSigner(config), &types.BlobTx{ChainID: uint256.MustFromBig(config.ChainID)})},
		{"conditional", conditional},
		{"unsigned", types.NewTransaction(1, common.Address{0x00}, big.NewInt(1000), params.TxGas, big.NewInt(params.GWei), nil)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newTestEnv(t, 1, 0, "")
			defer env.close()

			tracker := New("", time.Minute, Limits{}, config, env.pool)
			if tracker.Track(tt.tx) {
				t.Fatal("tx reported as tracked")
			}
			if len(tracker.all) != 0 || len(tracker.byAddr) != 0 || tracker.slots != 0 {
				t.Fatalf("tracking %d txs, %d accounts, %d slots, want none", len(tracker.all), len(tracker.byAddr), tracker.slots)
			}
		})
	}
}

func TestTrackKnown(t *testing.T) {
	env := newTestEnv(t, 1, 0, filepath.Join(t.TempDir(), "transactions.rlp"))
	defer env.close()

	tracker := env.tracker
	if err := tracker.journal.setupWriter(); err != nil {
		t.Fatal(err)
	}
	defer tracker.journal.close()

	tx := txWith(1, nil)
	for range 2 {
		if !tracker.Track(tx) {
			t.Fatal("tx not tracked")
		}
	}
	if len(tracker.all) != 1 || tracker.slots != 1 || tracker.journaled != 1 {
		t.Fatalf("tracking %d txs, %d slots, %d slots journaled, want 1 each", len(tracker.all), tracker.slots, tracker.journaled)
	}
}

// TestResubmitFloorDropReleasesSlots checks a floor drop gives its slots back,
// so a tracker that was full can track new transactions again, and that a
// transaction the tracker already dropped is not released twice.
func TestResubmitFloorDropReleasesSlots(t *testing.T) {
	env := newTestEnv(t, 0, 0, "")
	defer env.close()
	txs := env.makeTxs(3)
	tracker := &TxTracker{
		all:    make(map[common.Hash]*types.Transaction),
		byAddr: make(map[common.Address]*legacypool.SortedMap),
		pool:   &floorRefusingPool{err: legacypool.ErrBelowBaseFeeFloor},
		signer: signer,
		limits: Limits{Slots: uint64(2 * numSlots(txs[0]))},
	}
	if tracker.TrackAll(txs[:2]) != 2 || tracker.Track(txs[2]) {
		t.Fatal("tracker not full after two transactions")
	}

	tracker.resubmit(txs[:1])
	if want := numSlots(txs[1]); tracker.slots != want {
		t.Fatalf("%d slots after a floor drop, want %d", tracker.slots, want)
	}
	if !tracker.Track(txs[2]) {
		t.Fatal("slots freed by a floor drop not reusable")
	}

	tracker.resubmit(txs[:1]) // already dropped
	if want := numSlots(txs[1]) + numSlots(txs[2]); tracker.slots != want {
		t.Fatalf("%d slots after dropping an untracked tx again, want %d", tracker.slots, want)
	}
}
