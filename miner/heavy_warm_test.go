package miner

import (
	"bytes"
	"crypto/ecdsa"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/params"
)

const testHeavyGas = 1_000_000

func testWarmConfig() heavyWarmConfig {
	return heavyWarmConfig{
		gas:       testHeavyGas,
		workers:   1,
		queue:     8,
		perSender: 8,
		maxRun:    time.Second,
	}
}

func warmTestTx(t *testing.T, key *ecdsa.PrivateKey, nonce, gas uint64, feeCap, tip int64) *types.Transaction {
	t.Helper()

	return types.MustSignNewTx(key, types.LatestSigner(params.TestChainConfig), &types.DynamicFeeTx{
		ChainID:   params.TestChainConfig.ChainID,
		Nonce:     nonce,
		To:        &testUserAddress,
		Gas:       gas,
		GasFeeCap: big.NewInt(feeCap),
		GasTipCap: big.NewInt(tip),
	})
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()

	key, err := crypto.GenerateKey()
	require.NoError(t, err)

	return key
}

// offerTest queues tx with base fee 100 and min tip 10.
func offerTest(w *heavyWarmer, tx *types.Transaction) {
	w.offer(tx, big.NewInt(100), types.LatestSigner(params.TestChainConfig), uint256.NewInt(10))
}

func queuedHashes(w *heavyWarmer) map[common.Hash]bool {
	w.mu.Lock()
	defer w.mu.Unlock()

	out := make(map[common.Hash]bool, len(w.queued))
	for h := range w.queued {
		out[h] = true
	}

	return out
}

func TestHeavyWarmShouldDefer(t *testing.T) {
	t.Parallel()

	key := newKey(t)
	heavy := warmTestTx(t, key, 0, testHeavyGas, 200, 20)
	light := warmTestTx(t, key, 1, params.TxGas, 200, 20)

	var disabled *heavyWarmer
	require.False(t, disabled.shouldDefer(heavy), "nil warmer never defers")
	disabled.stop() // nil-safe

	w := newHeavyWarmer(testWarmConfig(), params.TestChainConfig, nil, nil, nil, nil)

	require.False(t, w.shouldDefer(heavy), "no warm: apply now")

	offerTest(w, heavy)
	require.True(t, queuedHashes(w)[heavy.Hash()])
	require.True(t, w.shouldDefer(heavy), "queued warm: skip")

	// Move it from the queue to running, as workLoop does.
	w.mu.Lock()
	delete(w.queued, heavy.Hash())
	w.running[heavy.Hash()] = time.Now()
	w.running[light.Hash()] = time.Now()
	w.mu.Unlock()
	require.True(t, w.shouldDefer(heavy), "running warm: skip")
	require.False(t, w.shouldDefer(light), "light tx is never deferred")

	// No time limit: a warm that has run for a long time still defers.
	// Applying the tx cold here is what empties a block.
	w.mu.Lock()
	w.running[heavy.Hash()] = time.Now().Add(-10 * time.Second)
	w.mu.Unlock()
	require.True(t, w.shouldDefer(heavy), "long-running warm: still skip, never apply cold")

	// Warm finished (or cancelled at maxRun): apply now.
	w.mu.Lock()
	delete(w.running, heavy.Hash())
	w.mu.Unlock()
	require.False(t, w.shouldDefer(heavy), "warm done: apply now")
}

func TestHeavyWarmAdmission(t *testing.T) {
	t.Parallel()

	w := newHeavyWarmer(testWarmConfig(), params.TestChainConfig, nil, nil, nil, nil)
	key := newKey(t)

	lowCap := warmTestTx(t, key, 0, testHeavyGas, 90, 20) // fee cap < base fee 100
	lowTip := warmTestTx(t, key, 1, testHeavyGas, 200, 5) // tip 5 < min tip 10
	good := warmTestTx(t, key, 2, testHeavyGas, 200, 20)

	offerTest(w, lowCap)
	offerTest(w, lowTip)
	offerTest(w, good)
	offerTest(w, good) // duplicate

	q := queuedHashes(w)
	require.Len(t, q, 1)
	require.True(t, q[good.Hash()])
	require.Equal(t, 1, w.senders[crypto.PubkeyToAddress(key.PublicKey)])
}

func TestHeavyWarmPerSenderCap(t *testing.T) {
	t.Parallel()

	cfg := testWarmConfig()
	cfg.perSender = 2
	w := newHeavyWarmer(cfg, params.TestChainConfig, nil, nil, nil, nil)

	key, other := newKey(t), newKey(t)
	for nonce := uint64(0); nonce < 3; nonce++ {
		offerTest(w, warmTestTx(t, key, nonce, testHeavyGas, 200, 20))
	}
	offerTest(w, warmTestTx(t, other, 0, testHeavyGas, 200, 20))

	require.Len(t, queuedHashes(w), 3, "2 from the capped sender + 1 from another")
	require.Equal(t, 2, w.senders[crypto.PubkeyToAddress(key.PublicKey)])
}

func TestHeavyWarmQueueEvictsLowestFee(t *testing.T) {
	t.Parallel()

	cfg := testWarmConfig()
	cfg.queue = 2
	w := newHeavyWarmer(cfg, params.TestChainConfig, nil, nil, nil, nil)

	tip20 := warmTestTx(t, newKey(t), 0, testHeavyGas, 1000, 20)
	tip30 := warmTestTx(t, newKey(t), 0, testHeavyGas, 1000, 30)
	tip10 := warmTestTx(t, newKey(t), 0, testHeavyGas, 1000, 10)
	tip40 := warmTestTx(t, newKey(t), 0, testHeavyGas, 1000, 40)

	offerTest(w, tip20)
	offerTest(w, tip30)
	offerTest(w, tip10) // full, pays less than everything queued: dropped
	require.Equal(t, map[common.Hash]bool{tip20.Hash(): true, tip30.Hash(): true}, queuedHashes(w))

	offerTest(w, tip40) // full, pays more: evicts tip20
	require.Equal(t, map[common.Hash]bool{tip30.Hash(): true, tip40.Hash(): true}, queuedHashes(w))
	require.Len(t, w.senders, 2, "evicted sender released")

	// Highest fee runs first.
	w.mu.Lock()
	first := w.queue[0].tx.Hash()
	w.mu.Unlock()
	require.Equal(t, tip40.Hash(), first)
}

func TestHeavyWarmWarmsPoolTx(t *testing.T) {
	t.Parallel()

	backend := newTestWorkerBackend(t, ethashChainConfig, ethash.NewFaker(), rawdb.NewMemoryDatabase())
	defer backend.chain.Stop()

	cfg := testWarmConfig()
	cfg.gas = params.TxGas // every tx is heavy in this test

	w := newHeavyWarmer(cfg, ethashChainConfig, backend.chain, backend.txPool, func() *uint256.Int { return uint256.NewInt(0) }, nil)
	warmed := make(chan common.Hash, 4)
	w.onWarmed = func(h common.Hash) { warmed <- h }
	w.start()
	defer w.stop()

	tx := backend.newRandomTx(false)
	errs := backend.txPool.Add([]*types.Transaction{tx}, true)
	require.NoError(t, errs[0])

	select {
	case h := <-warmed:
		require.Equal(t, tx.Hash(), h)
	case <-time.After(5 * time.Second):
		t.Fatal("pool tx was not warmed")
	}

	require.False(t, w.pending(tx.Hash()))
	w.mu.Lock()
	require.Empty(t, w.senders)
	require.Empty(t, w.queued)
	w.mu.Unlock()

	w.stop()
	w.stop() // idempotent
}

func TestCommitTransactionsDefersRunningHeavyWarm(t *testing.T) {
	t.Parallel()

	// Rio active from genesis so an attached sequencer counts as continuous
	// building (copy the Bor config: it is shared with other tests).
	chainConfig := *ethashChainConfig
	borConfig := *chainConfig.Bor
	borConfig.RioBlock = big.NewInt(0)
	chainConfig.Bor = &borConfig

	w, backend, cleanup := newTestWorker(t, DefaultTestConfig(), &chainConfig, ethash.NewFaker(), rawdb.NewMemoryDatabase(), false, 0)
	defer cleanup()

	cfg := testWarmConfig()
	cfg.gas = params.TxGas
	w.heavyWarm = newHeavyWarmer(cfg, &chainConfig, backend.chain, backend.txPool, w.minerTip, nil)

	// Same sender, nonces 0 and 1: skipping nonce 0 also skips nonce 1.
	txs := []*types.Transaction{pendingTxs[0], newTxs[0]}

	// prefetched is the block prefetcher's set of txs it ran in full (nil = none).
	var prefetched *sync.Map
	// adopted holds txs seeded into the block before the pool fill.
	var adopted []*types.Transaction
	// commit builds a fresh block whose announce time is `ahead` from now
	// and returns how many txs it holds.
	commit := func(ahead time.Duration) int {
		parent := backend.chain.CurrentBlock()
		statedb, _, prefetchReader, processReader, err := backend.chain.StateAtWithReaders(parent.Root)
		require.NoError(t, err)
		work, err := w.prepareWork(&generateParams{
			timestamp:      uint64(time.Now().Add(ahead).Unix()),
			coinbase:       testBankAddress,
			parentHash:     parent.Hash(),
			statedb:        statedb,
			prefetchReader: prefetchReader,
			processReader:  processReader,
		}, false)
		require.NoError(t, err)
		work.header.ActualTime = time.Now().Add(ahead)
		work.prefetchedTxHashes = prefetched
		if len(adopted) > 0 {
			w.seedAdopted(work, &AdoptedWindow{Txs: adopted})
			require.Equal(t, len(adopted), work.tcount)
		}

		signer := types.MakeSigner(&chainConfig, work.header.Number, work.header.Time)
		var lazy []*txpool.LazyTransaction
		for _, tx := range txs {
			lazy = append(lazy, &txpool.LazyTransaction{
				Hash:      tx.Hash(),
				Tx:        tx,
				Time:      tx.Time(),
				GasFeeCap: uint256.MustFromBig(tx.GasFeeCap()),
				GasTipCap: uint256.MustFromBig(tx.GasTipCap()),
				Gas:       tx.Gas(),
			})
		}
		var baseFee *uint256.Int
		if work.header.BaseFee != nil {
			baseFee = uint256.MustFromBig(work.header.BaseFee)
		}
		plain := newTransactionsByPriceAndNonce(signer, map[common.Address][]*txpool.LazyTransaction{testBankAddress: lazy}, baseFee, nil)
		blobs := newTransactionsByPriceAndNonce(signer, nil, baseFee, nil)
		require.NoError(t, w.commitTransactions(work, plain, blobs, nil, nil))

		return work.tcount
	}
	setRunning := func(on bool) {
		w.heavyWarm.mu.Lock()
		defer w.heavyWarm.mu.Unlock()
		if on {
			w.heavyWarm.running[txs[0].Hash()] = time.Now()
		} else {
			delete(w.heavyWarm.running, txs[0].Hash())
		}
	}

	// One-shot fill (no sequencer): never skip, even while the warm runs,
	// because a skip would cost the whole block.
	setRunning(true)
	require.Equal(t, 2, commit(5*time.Second), "one-shot fill: no deferral")

	// Continuous building: a refresh pass is still ahead, so skip.
	w.sequencer = &recordingSequencer{refresh: 100 * time.Millisecond}
	w.running.Store(true)
	defer w.running.Store(false)
	require.Equal(t, 0, commit(5*time.Second), "LLS: tx and its sender's next nonce skipped while the warm runs")

	// Continuous building near the deadline: still skip (the tx moves to the
	// next block warm instead of being killed by the deadline while cold).
	require.Equal(t, 0, commit(sealMargin+50*time.Millisecond), "LLS near the deadline: still deferred")

	// The block prefetcher already ran the tx in full: it is warm, so apply
	// it even though its own warm is still running. Another prefetched tx
	// does not lift the skip.
	prefetched = &sync.Map{}
	prefetched.Store(common.Hash{1}, struct{}{})
	require.Equal(t, 0, commit(5*time.Second), "other tx prefetched: still deferred")
	prefetched.Store(txs[0].Hash(), struct{}{})
	require.Equal(t, 2, commit(5*time.Second), "prefetched in full: applied while its warm runs")
	prefetched = nil

	// The heavy tx is already in the block (adopted window) and the pool still
	// offers it: step over it, do not drop its sender's next nonce.
	adopted = txs[:1]
	require.Equal(t, 2, commit(5*time.Second), "already in the block: sender's next nonce applied")
	adopted = nil

	// Warm finished: apply.
	setRunning(false)
	require.Equal(t, 2, commit(5*time.Second), "warm done: applied")
}

func TestHeavyWarmIdleWhenNotMining(t *testing.T) {
	t.Parallel()

	w := newHeavyWarmer(testWarmConfig(), params.TestChainConfig, nil, nil, nil, func() bool { return false })
	w.offerAll([]*types.Transaction{warmTestTx(t, newKey(t), 0, testHeavyGas, 200, 20)})

	require.Empty(t, queuedHashes(w), "no warms while the worker is not mining")
}

func TestHeavyWarmAgedItemRunsFirst(t *testing.T) {
	t.Parallel()

	w := newHeavyWarmer(testWarmConfig(), params.TestChainConfig, nil, nil, nil, nil)
	low := warmTestTx(t, newKey(t), 0, testHeavyGas, 1000, 15)
	high := warmTestTx(t, newKey(t), 0, testHeavyGas, 1000, 40)
	offerTest(w, low)
	offerTest(w, high)

	pop := func() common.Hash {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.popLocked().tx.Hash()
	}

	// Nobody waited long: highest tip first.
	w.mu.Lock()
	require.Equal(t, high.Hash(), w.queue[0].tx.Hash())
	w.mu.Unlock()

	// The low-tip item has waited past the limit: it runs before the
	// higher tip, so a stream of higher tips cannot hold it (and its
	// deferral) in the queue forever.
	w.mu.Lock()
	w.queued[low.Hash()].queuedAt = time.Now().Add(-heavyWarmMaxQueueWait - time.Second)
	w.mu.Unlock()
	require.Equal(t, low.Hash(), pop(), "aged item first")
	require.Equal(t, high.Hash(), pop())
}

func TestHeavyWarmAgedItemsRunOldestFirst(t *testing.T) {
	t.Parallel()

	w := newHeavyWarmer(testWarmConfig(), params.TestChainConfig, nil, nil, nil, nil)
	a := warmTestTx(t, newKey(t), 0, testHeavyGas, 1000, 15)
	b := warmTestTx(t, newKey(t), 0, testHeavyGas, 1000, 30)
	fresh := warmTestTx(t, newKey(t), 0, testHeavyGas, 1000, 50)
	offerTest(w, a)
	offerTest(w, b)
	offerTest(w, fresh)

	w.mu.Lock()
	w.queued[a.Hash()].queuedAt = time.Now().Add(-heavyWarmMaxQueueWait - 2*time.Second)
	w.queued[b.Hash()].queuedAt = time.Now().Add(-heavyWarmMaxQueueWait - time.Second)
	got := []common.Hash{w.popLocked().tx.Hash(), w.popLocked().tx.Hash(), w.popLocked().tx.Hash()}
	w.mu.Unlock()

	require.Equal(t, []common.Hash{a.Hash(), b.Hash(), fresh.Hash()}, got, "aged items oldest first, then by tip")
}

func TestHeavyWarmDropsQueueWhenNotMining(t *testing.T) {
	t.Parallel()

	var mining atomic.Bool
	mining.Store(true)
	w := newHeavyWarmer(testWarmConfig(), params.TestChainConfig, nil, nil, nil, mining.Load)
	var warms atomic.Int64
	w.onWarmed = func(common.Hash) { warms.Add(1) }

	key := newKey(t)
	offerTest(w, warmTestTx(t, key, 0, testHeavyGas, 200, 20))
	offerTest(w, warmTestTx(t, key, 1, testHeavyGas, 200, 20))
	require.Len(t, queuedHashes(w), 2)

	// Mining stops with a backlog: the workers drop it instead of warming.
	mining.Store(false)
	w.wg.Add(1)
	go w.workLoop()

	require.Eventually(t, func() bool { return len(queuedHashes(w)) == 0 }, 5*time.Second, 10*time.Millisecond)
	w.stop()
	require.Zero(t, warms.Load(), "no warm runs after mining stopped")
	require.Empty(t, w.senders, "dropped items release their sender slots")
	require.False(t, w.pending(warmTestTx(t, key, 0, testHeavyGas, 200, 20).Hash()), "dropped item no longer defers")
}

func TestHeavyWarmIncludableRechecksTip(t *testing.T) {
	t.Parallel()

	minTip := uint256.NewInt(10)
	w := newHeavyWarmer(testWarmConfig(), params.TestChainConfig, nil, nil, func() *uint256.Int { return minTip }, nil)
	header := &types.Header{BaseFee: big.NewInt(100)}
	key := newKey(t)

	ok := warmTestTx(t, key, 0, testHeavyGas, 200, 20)    // tip 20 >= 10
	lowCap := warmTestTx(t, key, 1, testHeavyGas, 90, 20) // fee cap below base fee
	// Fee cap 115 at base fee 100: effective tip 15, still >= 10.
	squeezed := warmTestTx(t, key, 2, testHeavyGas, 115, 20)

	require.True(t, w.includable(ok, header))
	require.False(t, w.includable(lowCap, header))
	require.True(t, w.includable(squeezed, header))

	// The base fee rises to 108: effective tip of squeezed drops to 7 < 10.
	// The builder would not take it, so the warm is not worth running.
	require.False(t, w.includable(squeezed, &types.Header{BaseFee: big.NewInt(108)}))
	require.True(t, w.includable(ok, &types.Header{BaseFee: big.NewInt(108)}))

	// No min tip configured: only the fee cap matters.
	free := newHeavyWarmer(testWarmConfig(), params.TestChainConfig, nil, nil, nil, nil)
	require.True(t, free.includable(squeezed, &types.Header{BaseFee: big.NewInt(108)}))
}

// A warm of code without JUMP/JUMPI must still stop at maxRun: evm.Cancel is
// only checked at jumps, the interrupt flag at every opcode.
func TestHeavyWarmCancelStopsLoopFreeCode(t *testing.T) {
	t.Parallel()

	st, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	require.NoError(t, err)

	contract := common.HexToAddress("0xc0de")
	st.SetCode(contract, bytes.Repeat([]byte{byte(vm.PUSH1), 1, byte(vm.POP)}, 1000), tracing.CodeChangeUnspecified)

	evm := vm.NewEVM(vm.BlockContext{
		CanTransfer: core.CanTransfer,
		Transfer:    core.Transfer,
		GasLimit:    30_000_000,
		BlockNumber: big.NewInt(1),
		Difficulty:  big.NewInt(0),
		BaseFee:     big.NewInt(0),
	}, st, params.TestChainConfig, vm.Config{})

	timer, stopped := cancelAfter(evm, 0)
	defer timer.Stop()
	require.Eventually(t, stopped.Load, time.Second, time.Millisecond)

	_, _, err = evm.Call(common.Address{}, contract, nil, 1_000_000, new(uint256.Int))
	require.ErrorIs(t, err, vm.ErrInterrupt)
}

func TestHeavyWarmConfigDefaults(t *testing.T) {
	t.Parallel()

	want := heavyWarmConfig{
		gas:       DefaultConfig.HeavyWarmGas,
		workers:   DefaultConfig.HeavyWarmWorkers,
		queue:     DefaultConfig.HeavyWarmQueue,
		perSender: DefaultConfig.HeavyWarmPerSender,
		maxRun:    heavyWarmMaxRun,
	}
	// Zero and negative values fall back to the defaults.
	require.Equal(t, want, heavyWarmConfigFrom(&Config{}))
	require.Equal(t, want, heavyWarmConfigFrom(&Config{HeavyWarmWorkers: -1, HeavyWarmQueue: -1, HeavyWarmPerSender: -1}))

	// Set values are kept, including 1 (the smallest valid value).
	got := heavyWarmConfigFrom(&Config{HeavyWarmGas: 7, HeavyWarmWorkers: 1, HeavyWarmQueue: 1, HeavyWarmPerSender: 1})
	require.Equal(t, heavyWarmConfig{gas: 7, workers: 1, queue: 1, perSender: 1, maxRun: heavyWarmMaxRun}, got)
}

func TestHeavyWarmEqualTipsPopOldestFirst(t *testing.T) {
	t.Parallel()

	w := newHeavyWarmer(testWarmConfig(), params.TestChainConfig, nil, nil, nil, nil)
	var want []common.Hash
	for i := 0; i < 4; i++ {
		tx := warmTestTx(t, newKey(t), 0, testHeavyGas, 200, 20) // same tip
		offerTest(w, tx)
		want = append(want, tx.Hash())
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	for i, h := range want {
		require.Equal(t, h, w.popLocked().tx.Hash(), "pop %d", i)
	}
}

func TestHeavyWarmAdmissionFeeCapBoundary(t *testing.T) {
	t.Parallel()

	w := newHeavyWarmer(testWarmConfig(), params.TestChainConfig, nil, nil, nil, nil)
	signer := types.LatestSigner(params.TestChainConfig)
	atBase := warmTestTx(t, newKey(t), 0, testHeavyGas, 100, 5)
	belowBase := warmTestTx(t, newKey(t), 0, testHeavyGas, 99, 5)

	// No min tip: a fee cap equal to the base fee is includable, one below is not.
	w.offer(atBase, big.NewInt(100), signer, nil)
	w.offer(belowBase, big.NewInt(100), signer, nil)

	q := queuedHashes(w)
	require.True(t, q[atBase.Hash()])
	require.False(t, q[belowBase.Hash()])
}

func TestHeavyWarmOfferAfterCloseQueuesNothing(t *testing.T) {
	t.Parallel()

	w := newHeavyWarmer(testWarmConfig(), params.TestChainConfig, nil, nil, nil, nil)
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()

	offerTest(w, warmTestTx(t, newKey(t), 0, testHeavyGas, 200, 20))
	require.Empty(t, queuedHashes(w))
}

func TestHeavyWarmFullQueueKeepsEqualTip(t *testing.T) {
	t.Parallel()

	cfg := testWarmConfig()
	cfg.queue = 1
	w := newHeavyWarmer(cfg, params.TestChainConfig, nil, nil, nil, nil)

	first := warmTestTx(t, newKey(t), 0, testHeavyGas, 200, 20)
	same := warmTestTx(t, newKey(t), 0, testHeavyGas, 200, 20)
	offerTest(w, first)
	offerTest(w, same) // equal tip: not enough to evict

	q := queuedHashes(w)
	require.True(t, q[first.Hash()])
	require.False(t, q[same.Hash()])
}

func TestHeavyWarmOfferSkipsRunning(t *testing.T) {
	t.Parallel()

	w := newHeavyWarmer(testWarmConfig(), params.TestChainConfig, nil, nil, nil, nil)
	tx := warmTestTx(t, newKey(t), 0, testHeavyGas, 200, 20)

	w.mu.Lock()
	w.running[tx.Hash()] = time.Now()
	w.mu.Unlock()

	offerTest(w, tx)

	require.Empty(t, queuedHashes(w))
	w.mu.Lock()
	require.Empty(t, w.senders)
	w.mu.Unlock()
}

func TestHeavyWarmIncludableMinTipAndNoBaseFee(t *testing.T) {
	t.Parallel()

	key := newKey(t)
	lowTip := warmTestTx(t, key, 0, testHeavyGas, 200, 5)
	highTip := warmTestTx(t, key, 1, testHeavyGas, 200, 20)
	header := &types.Header{BaseFee: big.NewInt(100)}

	// A min tip func that returns nil means no min tip.
	noMin := newHeavyWarmer(testWarmConfig(), params.TestChainConfig, nil, nil, func() *uint256.Int { return nil }, nil)
	require.True(t, noMin.includable(lowTip, header))

	// No base fee: the tip cap is the effective tip.
	w := newHeavyWarmer(testWarmConfig(), params.TestChainConfig, nil, nil, func() *uint256.Int { return uint256.NewInt(10) }, nil)
	require.False(t, w.includable(lowTip, &types.Header{}))
	require.True(t, w.includable(highTip, &types.Header{}))
}

// hasAllPool reports every tx as still in the pool.
type hasAllPool struct{}

func (hasAllPool) Has(common.Hash) bool { return true }

func (hasAllPool) SubscribeTransactions(chan<- core.NewTxsEvent, bool) event.Subscription {
	return event.NewSubscription(func(quit <-chan struct{}) error { <-quit; return nil })
}

func TestHeavyWarmOutcomes(t *testing.T) {
	t.Parallel()

	backend := newTestWorkerBackend(t, ethashChainConfig, ethash.NewFaker(), rawdb.NewMemoryDatabase())
	defer backend.chain.Stop()

	zeroTip := func() *uint256.Int { return uint256.NewInt(0) }
	w := newHeavyWarmer(testWarmConfig(), ethashChainConfig, backend.chain, backend.txPool, zeroTip, nil)

	inPool := backend.newRandomTx(false)
	require.NoError(t, backend.txPool.Add([]*types.Transaction{inPool}, true)[0])
	require.Equal(t, warmDone, w.warm(inPool))

	notInPool := backend.newRandomTxWithNonce(false, 5)
	require.Equal(t, warmGone, w.warm(notInPool))

	// The miner tip rose above what the tx pays.
	highTip := newHeavyWarmer(testWarmConfig(), ethashChainConfig, backend.chain, backend.txPool,
		func() *uint256.Int { return uint256.NewInt(1 << 62) }, nil)
	require.Equal(t, warmDropFee, highTip.warm(inPool))

	// Signed for another chain: no message can be built.
	other := types.MustSignNewTx(newKey(t), types.LatestSignerForChainID(big.NewInt(999)), &types.DynamicFeeTx{
		ChainID:   big.NewInt(999),
		To:        &testUserAddress,
		Gas:       params.TxGas,
		GasFeeCap: big.NewInt(1 << 40),
		GasTipCap: big.NewInt(1 << 30),
	})
	stub := newHeavyWarmer(testWarmConfig(), ethashChainConfig, backend.chain, hasAllPool{}, zeroTip, nil)
	require.Equal(t, warmError, stub.warm(other))
}
