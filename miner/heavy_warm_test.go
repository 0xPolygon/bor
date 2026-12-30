package miner

import (
	"bytes"
	"container/heap"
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
		maxTotal:  time.Minute,
		maxWait:   time.Minute,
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

// readinessOf asks for the readiness of tx in a block with base fee 100.
func readinessOf(w *heavyWarmer, tx *types.Transaction) readiness {
	return w.readiness(tx, &types.Header{BaseFee: big.NewInt(100)}, types.LatestSigner(params.TestChainConfig), false)
}

func newReadinessWarmer(cfg heavyWarmConfig) *heavyWarmer {
	return newHeavyWarmer(cfg, params.TestChainConfig, nil, nil, func() *uint256.Int { return uint256.NewInt(10) }, nil)
}

// startWarm moves the warm of tx from the queue to running, as workLoop does.
func startWarm(w *heavyWarmer, tx *types.Transaction) {
	w.mu.Lock()
	defer w.mu.Unlock()

	it := w.queued[tx.Hash()]
	heap.Remove(&w.queue, it.index)
	delete(w.queued, tx.Hash())
	w.running[tx.Hash()] = time.Now()
}

// endWarm ends a running warm of tx, as workLoop does.
func endWarm(w *heavyWarmer, tx *types.Transaction, outcome warmOutcome, elapsed time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.recordWarmLocked(tx.Hash(), outcome, elapsed)
	delete(w.running, tx.Hash())
	clear(w.senders)
}

func TestHeavyWarmReadiness(t *testing.T) {
	t.Parallel()

	key := newKey(t)
	heavy := warmTestTx(t, key, 0, testHeavyGas, 200, 20)
	light := warmTestTx(t, key, 1, testHeavyGas-1, 200, 20)

	t.Run("disabled", func(t *testing.T) {
		var w *heavyWarmer
		require.Equal(t, readyYes, readinessOf(w, heavy))
		w.interrupted(heavy, time.Hour)
		w.stop()
	})

	t.Run("light", func(t *testing.T) {
		w := newReadinessWarmer(testWarmConfig())
		w.interrupted(light, time.Hour)
		w.interrupted(light, time.Hour)
		require.Equal(t, readyYes, readinessOf(w, light))
		require.Empty(t, queuedHashes(w))
	})

	t.Run("only a finished warm makes it ready", func(t *testing.T) {
		w := newReadinessWarmer(testWarmConfig())

		require.Equal(t, readyNot, readinessOf(w, heavy), "never warmed")
		require.True(t, queuedHashes(w)[heavy.Hash()], "it has to be queued then")
		require.Equal(t, readyNot, readinessOf(w, heavy), "queued")

		startWarm(w, heavy)
		require.Equal(t, readyNot, readinessOf(w, heavy), "running")
		require.Empty(t, queuedHashes(w), "one warm at a time")

		endWarm(w, heavy, warmCancelled, time.Second)
		require.Equal(t, readyNot, readinessOf(w, heavy), "stopped at maxRun")
		require.True(t, queuedHashes(w)[heavy.Hash()], "it has to be queued again")

		startWarm(w, heavy)
		endWarm(w, heavy, warmDone, time.Second)
		require.Equal(t, readyYes, readinessOf(w, heavy))
		require.Empty(t, queuedHashes(w))
	})

	t.Run("prefetched in full", func(t *testing.T) {
		w := newReadinessWarmer(testWarmConfig())
		require.Equal(t, readyYes, w.readiness(heavy, &types.Header{BaseFee: big.NewInt(100)}, types.LatestSigner(params.TestChainConfig), true))
		require.Equal(t, readyNot, readinessOf(w, heavy), "it only counts for that block")
	})

	t.Run("a warm expires", func(t *testing.T) {
		w := newReadinessWarmer(testWarmConfig())
		endWarm(w, heavy, warmDone, time.Second)
		w.recordLocked(heavy.Hash()).warmedAt = time.Now().Add(-heavyWarmTTL)
		require.Equal(t, readyNot, readinessOf(w, heavy))
		require.True(t, queuedHashes(w)[heavy.Hash()])
	})

	t.Run("no room in the queue", func(t *testing.T) {
		cfg := testWarmConfig()
		cfg.queue = 1
		w := newReadinessWarmer(cfg)
		offerTest(w, warmTestTx(t, newKey(t), 0, testHeavyGas, 200, 50))
		require.Equal(t, readyNot, readinessOf(w, heavy))
		require.False(t, queuedHashes(w)[heavy.Hash()])
	})

	t.Run("warmed for too long", func(t *testing.T) {
		cfg := testWarmConfig()
		cfg.maxTotal = 3 * time.Second
		w := newReadinessWarmer(cfg)
		endWarm(w, heavy, warmCancelled, 2*time.Second)
		require.Equal(t, readyNot, readinessOf(w, heavy))
		endWarm(w, heavy, warmCancelled, time.Second)
		require.Equal(t, readyLast, readinessOf(w, heavy))
	})

	t.Run("waited for too long", func(t *testing.T) {
		w := newReadinessWarmer(testWarmConfig())
		require.Equal(t, readyNot, readinessOf(w, heavy))
		w.recordLocked(heavy.Hash()).firstSkip = time.Now().Add(-w.cfg.maxWait)
		require.Equal(t, readyLast, readinessOf(w, heavy))
	})

	t.Run("a failed warm is tried again", func(t *testing.T) {
		w := newReadinessWarmer(testWarmConfig())
		endWarm(w, heavy, warmError, 0)
		require.Equal(t, readyNot, readinessOf(w, heavy))
		require.True(t, queuedHashes(w)[heavy.Hash()])

		startWarm(w, heavy)
		endWarm(w, heavy, warmDone, time.Second)
		require.Equal(t, readyYes, readinessOf(w, heavy))
	})

	t.Run("left the pool", func(t *testing.T) {
		w := newReadinessWarmer(testWarmConfig())
		endWarm(w, heavy, warmCancelled, time.Second)
		endWarm(w, heavy, warmGone, time.Second)
		require.Zero(t, w.records.Len())
	})

	t.Run("slow in the builder", func(t *testing.T) {
		w := newReadinessWarmer(testWarmConfig())
		for range 2 * heavyMaxSlowRuns { // started too late, says nothing about it
			endWarm(w, heavy, warmDone, time.Second)
			w.interrupted(heavy, heavySlowRun-1)
			require.Equal(t, readyNot, readinessOf(w, heavy), "it has to be warmed again")
		}
		for i := range heavyMaxSlowRuns {
			require.NotEqual(t, readyLast, readinessOf(w, heavy), "run %d", i)
			endWarm(w, heavy, warmDone, time.Second)
			w.interrupted(heavy, heavySlowRun)
		}
		require.Equal(t, readyLast, readinessOf(w, heavy))
	})
}

// Transactions that were not warmed yet go before the ones that had their turn,
// whatever these pay.
func TestHeavyWarmFirstRunsGoFirst(t *testing.T) {
	t.Parallel()

	slow := warmTestTx(t, newKey(t), 0, testHeavyGas, 500, 90)
	fresh := warmTestTx(t, newKey(t), 0, testHeavyGas, 200, 20)

	pop := func(w *heavyWarmer) common.Hash {
		w.mu.Lock()
		defer w.mu.Unlock()

		return w.popLocked().tx.Hash()
	}

	w := newReadinessWarmer(testWarmConfig())
	endWarm(w, slow, warmCancelled, time.Second)
	offerTest(w, slow)
	offerTest(w, fresh)
	require.Equal(t, fresh.Hash(), pop(w))
	require.Equal(t, slow.Hash(), pop(w))

	cfg := testWarmConfig()
	cfg.queue = 1
	w = newReadinessWarmer(cfg)
	endWarm(w, slow, warmCancelled, time.Second)
	offerTest(w, slow)
	offerTest(w, fresh)
	require.Equal(t, map[common.Hash]bool{fresh.Hash(): true}, queuedHashes(w), "the slow one has to make room")
	offerTest(w, slow)
	require.Equal(t, map[common.Hash]bool{fresh.Hash(): true}, queuedHashes(w), "and must not push the other out")
}

// A warm that was stopped goes on by itself. The builder may only come by once
// per block, and the workers would have nothing to do until then.
func TestHeavyWarmGoesOnUntilFinished(t *testing.T) {
	t.Parallel()

	c := newStrictWarmChain(t, 0, func(*heavyWarmConfig) {})
	cfg := testWarmConfig()
	cfg.maxRun = 200 * time.Millisecond
	w := newHeavyWarmer(cfg, c.chainConfig, c.chain, hasAllPool{}, func() *uint256.Int { return new(uint256.Int) }, nil)
	w.start()
	defer w.stop()

	tx := c.slowTx(2000) // 0.9 s of reads
	w.offerAll([]*types.Transaction{tx})

	require.Eventually(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()

		record, ok := w.records.Peek(tx.Hash())
		return ok && !record.warmedAt.IsZero()
	}, 10*time.Second, 10*time.Millisecond)

	w.mu.Lock()
	defer w.mu.Unlock()
	record, _ := w.records.Peek(tx.Hash())
	require.GreaterOrEqual(t, record.spent, cfg.maxRun, "it was supposed to take several runs")
	require.Empty(t, w.senders)
}

// leavingPool has every transaction until it is told otherwise.
type leavingPool struct {
	hasAllPool
	left atomic.Bool
}

func (p *leavingPool) Has(common.Hash) bool { return !p.left.Load() }

// A warm does not go on for a transaction that was replaced or included.
func TestHeavyWarmStopsWhenTxLeavesPool(t *testing.T) {
	t.Parallel()

	c := newStrictWarmChain(t, 0, func(*heavyWarmConfig) {})
	pool := new(leavingPool)
	cfg := testWarmConfig()
	cfg.maxRun = time.Minute
	w := newHeavyWarmer(cfg, c.chainConfig, c.chain, pool, func() *uint256.Int { return new(uint256.Int) }, nil)

	time.AfterFunc(200*time.Millisecond, func() { pool.left.Store(true) })
	start := time.Now()
	require.Equal(t, warmGone, w.warm(c.slowTx(10_000))) // 4.5 s of reads
	require.Less(t, time.Since(start), 2*time.Second)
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

	endWarm(w.heavyWarm, txs[1], warmDone, 0) // this test is about the first one

	// Snapshots of the pending block never skip, there is no later block for them.
	setRunning(true)
	require.Equal(t, 2, commit(5*time.Second), "not producing: applied")

	// One-shot fill (no sequencer): the tx runs in the next block.
	w.running.Store(true)
	defer w.running.Store(false)
	require.Equal(t, 0, commit(5*time.Second), "one-shot fill: skipped")

	// Continuous building: a refresh pass is still ahead, so skip.
	w.sequencer = &recordingSequencer{refresh: 100 * time.Millisecond}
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

	// The warm was stopped before it finished: still skipped.
	setRunning(false)
	require.Equal(t, 0, commit(5*time.Second), "warm not finished: skipped")
	require.True(t, queuedHashes(w.heavyWarm)[txs[0].Hash()], "warm not finished: queued again")

	// Warm finished: apply.
	startWarm(w.heavyWarm, txs[0])
	endWarm(w.heavyWarm, txs[0], warmDone, 0)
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
		maxTotal:  heavyWarmMaxTotal,
		maxWait:   heavyWarmMaxWait,
	}
	// Zero and negative values fall back to the defaults.
	require.Equal(t, want, heavyWarmConfigFrom(&Config{}))
	require.Equal(t, want, heavyWarmConfigFrom(&Config{HeavyWarmWorkers: -1, HeavyWarmQueue: -1, HeavyWarmPerSender: -1}))

	// Set values are kept, including 1 (the smallest valid value).
	got := heavyWarmConfigFrom(&Config{HeavyWarmGas: 7, HeavyWarmWorkers: 1, HeavyWarmQueue: 1, HeavyWarmPerSender: 1})
	require.Equal(t, heavyWarmConfig{gas: 7, workers: 1, queue: 1, perSender: 1, maxRun: heavyWarmMaxRun, maxTotal: heavyWarmMaxTotal, maxWait: heavyWarmMaxWait}, got)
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

	// The sender can't pay for the gas: it does not run, so nothing is warm.
	broke := types.MustSignNewTx(newKey(t), types.LatestSigner(ethashChainConfig), &types.LegacyTx{
		To: &testUserAddress, Gas: params.TxGas, GasPrice: big.NewInt(10 * params.InitialBaseFee),
	})
	require.Equal(t, warmError, stub.warm(broke))
}
