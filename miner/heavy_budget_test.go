package miner

import (
	"container/heap"
	"math/big"
	"sync/atomic"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

// loopInitCode is `JUMPDEST PUSH1 0 JUMP`: a contract creation that spins
// until it runs out of gas or the EVM interrupt fires.
var loopInitCode = []byte{0x5b, 0x60, 0x00, 0x56}

func TestTxBudgetTimerFiresAfterLimit(t *testing.T) {
	t.Parallel()

	var block atomic.Bool
	tb := startTxBudget(2*time.Millisecond, &block)
	defer tb.Stop()

	require.Eventually(t, tb.Flag().Load, time.Second, time.Millisecond, "budget must fire")
	require.False(t, block.Load(), "budget never touches the block flag")
}

func TestTxBudgetTimerForwardsBlockDeadline(t *testing.T) {
	t.Parallel()

	var block atomic.Bool
	tb := startTxBudget(time.Hour, &block)
	defer tb.Stop()

	require.False(t, tb.Flag().Load())
	block.Store(true)
	require.Eventually(t, tb.Flag().Load, time.Second, time.Millisecond, "block deadline must interrupt a budgeted tx")
}

func TestTxBudgetTimerRecordsWhyItFired(t *testing.T) {
	t.Parallel()

	var idle atomic.Bool
	byBudget := startTxBudget(time.Millisecond, &idle)
	require.Eventually(t, byBudget.Flag().Load, time.Second, time.Millisecond)
	byBudget.Stop()
	require.True(t, byBudget.FiredByBudget(), "the budget limit fired it")

	var deadline atomic.Bool
	byDeadline := startTxBudget(time.Hour, &deadline)
	deadline.Store(true)
	require.Eventually(t, byDeadline.Flag().Load, time.Second, time.Millisecond)
	deadline.Store(false) // e.g. the next block's timer resets the global flag
	byDeadline.Stop()
	require.False(t, byDeadline.FiredByBudget(), "the block deadline fired it, even if the flag was reset since")
}

func TestHeavyWarmOnBudgetInterruptIdleDoesNotQueue(t *testing.T) {
	t.Parallel()

	cfg := testWarmConfig()
	cfg.txBudget = 100 * time.Millisecond
	w := newHeavyWarmer(cfg, params.TestChainConfig, nil, nil, nil, func() bool { return false })

	tx := warmTestTx(t, newKey(t), 0, 200_000, 200, 20)
	w.onBudgetInterrupt(tx, big.NewInt(100), types.LatestSigner(params.TestChainConfig), uint256.NewInt(10))

	require.False(t, queuedHashes(w)[tx.Hash()], "no warms while the worker is not mining")
	b, skip := w.budgetFor(tx.Hash(), false)
	require.Zero(t, b)
	require.False(t, skip, "hit recorded, no warm pending: the tx runs cold next time")
}

func TestTxBudgetTickBoundsDeadlineLag(t *testing.T) {
	t.Parallel()

	// The block deadline reaches a budgeted tx within one tick: keep it small
	// for production budgets, and never below the floor for tiny ones.
	require.LessOrEqual(t, txBudgetTick(100*time.Millisecond), time.Millisecond)
	require.LessOrEqual(t, txBudgetTick(time.Hour), time.Millisecond)
	require.Equal(t, txBudgetMinTick, txBudgetTick(time.Microsecond))
}

func TestTxBudgetTimerStopBeforeLimit(t *testing.T) {
	t.Parallel()

	var block atomic.Bool
	tb := startTxBudget(20*time.Millisecond, &block)
	tb.Stop()
	tb.Stop() // idempotent

	time.Sleep(60 * time.Millisecond)
	require.False(t, tb.Flag().Load(), "a stopped budget never fires")
}

// isWarm reports whether hash had a finished warm recently (test helper).
func (w *heavyWarmer) isWarm(hash common.Hash) bool {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.isWarmLocked(hash)
}

// dequeueLocked removes hash from the queue, as a worker picking it up would
// (test helper). Caller holds mu.
func (w *heavyWarmer) dequeueLocked(hash common.Hash) {
	it, ok := w.queued[hash]
	if !ok {
		return
	}
	heap.Remove(&w.queue, it.index)
	delete(w.queued, hash)
	w.releaseSender(it.from)
}

func budgetTestWarmer(t *testing.T) *heavyWarmer {
	t.Helper()

	cfg := testWarmConfig()
	cfg.txBudget = 100 * time.Millisecond
	cfg.deferMax = 800 * time.Millisecond

	return newHeavyWarmer(cfg, params.TestChainConfig, nil, nil, nil, nil)
}

func TestHeavyWarmBudgetDecision(t *testing.T) {
	t.Parallel()

	tx := warmTestTx(t, newKey(t), 0, 200_000, 200, 20)
	h := tx.Hash()

	var disabled *heavyWarmer
	b, skip := disabled.budgetFor(h, false)
	require.Zero(t, b)
	require.False(t, skip, "nil warmer: no budget, no skip")

	off := budgetTestWarmer(t)
	off.cfg.txBudget = 0
	b, skip = off.budgetFor(h, false)
	require.Zero(t, b)
	require.False(t, skip, "budget 0 disables the rule")

	w := budgetTestWarmer(t)

	b, skip = w.budgetFor(h, true)
	require.Zero(t, b)
	require.False(t, skip, "prefetched in this build: warm, run free")

	b, skip = w.budgetFor(h, false)
	require.Equal(t, 100*time.Millisecond, b)
	require.False(t, skip, "first cold attempt runs with the budget")

	// Interrupted once: queued for a warm.
	w.onBudgetInterrupt(tx, big.NewInt(100), types.LatestSigner(params.TestChainConfig), uint256.NewInt(10))
	b, skip = w.budgetFor(h, false)
	require.Zero(t, b)
	require.True(t, skip, "warm queued after an interrupt: skip")

	// Warm running: still skip.
	w.mu.Lock()
	w.dequeueLocked(h)
	w.running[h] = time.Now()
	w.mu.Unlock()
	_, skip = w.budgetFor(h, false)
	require.True(t, skip, "warm running after an interrupt: skip")

	// Warm done: apply, no budget.
	w.mu.Lock()
	delete(w.running, h)
	w.mu.Unlock()
	w.markWarm(h)
	b, skip = w.budgetFor(h, false)
	require.Zero(t, b)
	require.False(t, skip, "warm done: run free")

	// Interrupted, but the warm was dropped (never queued/running, not done): apply now.
	tx2 := warmTestTx(t, newKey(t), 0, 200_000, 200, 20)
	w.mu.Lock()
	w.budgetHit[tx2.Hash()] = time.Now()
	w.mu.Unlock()
	b, skip = w.budgetFor(tx2.Hash(), false)
	require.Zero(t, b)
	require.False(t, skip, "warm dropped: apply now without budget")

	// Interrupted long ago (>= deferMax) and still warming: give up waiting.
	tx3 := warmTestTx(t, newKey(t), 0, 200_000, 200, 20)
	w.mu.Lock()
	w.budgetHit[tx3.Hash()] = time.Now().Add(-time.Second)
	w.running[tx3.Hash()] = time.Now()
	w.mu.Unlock()
	b, skip = w.budgetFor(tx3.Hash(), false)
	require.Zero(t, b)
	require.False(t, skip, "past deferMax: apply cold, no budget")
}

func TestHeavyWarmOnBudgetInterruptQueuesAnyGas(t *testing.T) {
	t.Parallel()

	w := budgetTestWarmer(t)
	light := warmTestTx(t, newKey(t), 0, 200_000, 200, 20) // below the heavy threshold
	signer := types.LatestSigner(params.TestChainConfig)

	w.onBudgetInterrupt(light, big.NewInt(100), signer, uint256.NewInt(10))
	require.True(t, queuedHashes(w)[light.Hash()], "an interrupted tx is warmed whatever its gas")

	w.mu.Lock()
	first := w.budgetHit[light.Hash()]
	w.mu.Unlock()
	require.False(t, first.IsZero())

	time.Sleep(2 * time.Millisecond)
	w.onBudgetInterrupt(light, big.NewInt(100), signer, uint256.NewInt(10))
	w.mu.Lock()
	again := w.budgetHit[light.Hash()]
	w.mu.Unlock()
	require.Equal(t, first, again, "the first interrupt time is kept")

	// Admission still applies: fee cap below the base fee is not warmed.
	poor := warmTestTx(t, newKey(t), 0, 200_000, 90, 20)
	w.onBudgetInterrupt(poor, big.NewInt(100), signer, uint256.NewInt(10))
	require.False(t, queuedHashes(w)[poor.Hash()])
}

func TestHeavyWarmMarksCompletedWarm(t *testing.T) {
	t.Parallel()

	backend := newTestWorkerBackend(t, ethashChainConfig, ethash.NewFaker(), rawdb.NewMemoryDatabase())
	defer backend.chain.Stop()

	cfg := testWarmConfig()
	cfg.gas = params.TxGas

	w := newHeavyWarmer(cfg, ethashChainConfig, backend.chain, backend.txPool, func() *uint256.Int { return uint256.NewInt(0) }, nil)
	warmed := make(chan common.Hash, 4)
	w.onWarmed = func(h common.Hash) { warmed <- h }
	w.start()
	defer w.stop()

	tx := backend.newRandomTx(false)
	require.False(t, w.isWarm(tx.Hash()))
	require.NoError(t, backend.txPool.Add([]*types.Transaction{tx}, true)[0])

	select {
	case <-warmed:
	case <-time.After(5 * time.Second):
		t.Fatal("pool tx was not warmed")
	}
	require.True(t, w.isWarm(tx.Hash()), "a finished warm is remembered")
}

func TestCommitTransactionsBudgetInterruptsColdTxAndContinues(t *testing.T) {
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
	cfg.gas = 30_000_000 // nothing is "heavy": only the budget rule acts
	cfg.deferMax = time.Hour
	cfg.txBudget = time.Millisecond
	w.heavyWarm = newHeavyWarmer(cfg, &chainConfig, backend.chain, backend.txPool, w.minerTip, nil)

	signer := types.LatestSigner(&chainConfig)
	price := func(n int64) *big.Int { return big.NewInt(n * params.InitialBaseFee) }
	fund := types.MustSignNewTx(testBankKey, signer, &types.LegacyTx{
		Nonce: 0, To: &testUserAddress, Value: big.NewInt(1e17), Gas: params.TxGas, GasPrice: price(10),
	})
	loop := types.MustSignNewTx(testBankKey, signer, &types.LegacyTx{
		Nonce: 1, Value: big.NewInt(0), Gas: 4_000_000, GasPrice: price(10), Data: loopInitCode,
	})
	user := types.MustSignNewTx(testUserKey, signer, &types.LegacyTx{
		Nonce: 0, To: &testBankAddress, Value: big.NewInt(1), Gas: params.TxGas, GasPrice: price(5),
	})

	lazyOf := func(txs ...*types.Transaction) []*txpool.LazyTransaction {
		out := make([]*txpool.LazyTransaction, 0, len(txs))
		for _, tx := range txs {
			out = append(out, &txpool.LazyTransaction{
				Hash: tx.Hash(), Tx: tx, Time: tx.Time(),
				GasFeeCap: uint256.MustFromBig(tx.GasFeeCap()), GasTipCap: uint256.MustFromBig(tx.GasTipCap()),
				Gas: tx.Gas(),
			})
		}
		return out
	}

	// commit builds a fresh block and returns the committed tx hashes.
	commit := func() map[common.Hash]bool {
		parent := backend.chain.CurrentBlock()
		statedb, _, prefetchReader, processReader, err := backend.chain.StateAtWithReaders(parent.Root)
		require.NoError(t, err)
		work, err := w.prepareWork(&generateParams{
			timestamp:      uint64(time.Now().Add(5 * time.Second).Unix()),
			coinbase:       testBankAddress,
			parentHash:     parent.Hash(),
			statedb:        statedb,
			prefetchReader: prefetchReader,
			processReader:  processReader,
		}, false)
		require.NoError(t, err)
		work.header.ActualTime = time.Now().Add(5 * time.Second)

		var baseFee *uint256.Int
		if work.header.BaseFee != nil {
			baseFee = uint256.MustFromBig(work.header.BaseFee)
		}
		groups := map[common.Address][]*txpool.LazyTransaction{
			testBankAddress: lazyOf(fund, loop),
			testUserAddress: lazyOf(user),
		}
		plain := newTransactionsByPriceAndNonce(signer, groups, baseFee, nil)
		blobs := newTransactionsByPriceAndNonce(signer, nil, baseFee, nil)
		require.NoError(t, w.commitTransactions(work, plain, blobs, nil, nil))

		got := make(map[common.Hash]bool, len(work.txs))
		for _, tx := range work.txs {
			got[tx.Hash()] = true
		}
		return got
	}

	// One-shot fill (no sequencer): no budget, the loop runs to out-of-gas and is included.
	got := commit()
	require.True(t, got[loop.Hash()], "one-shot fill: no per-tx budget")

	w.sequencer = &recordingSequencer{refresh: 100 * time.Millisecond}
	w.running.Store(true)
	defer w.running.Store(false)

	// LLS, cold loop tx: interrupted by the budget, queued for a warm, and the
	// builder continues with the next sender.
	got = commit()
	require.True(t, got[fund.Hash()])
	require.False(t, got[loop.Hash()], "cold tx past the budget is interrupted")
	require.True(t, got[user.Hash()], "the builder continues after a budget interrupt")
	require.True(t, queuedHashes(w.heavyWarm)[loop.Hash()], "interrupted tx is queued for a warm")

	// Warm still queued: skipped without running.
	got = commit()
	require.False(t, got[loop.Hash()])
	require.True(t, got[user.Hash()])

	// Warm done: applied without a budget (it runs to out-of-gas and is included).
	w.heavyWarm.mu.Lock()
	w.heavyWarm.dequeueLocked(loop.Hash())
	w.heavyWarm.mu.Unlock()
	w.heavyWarm.markWarm(loop.Hash())
	got = commit()
	require.True(t, got[loop.Hash()], "warm tx runs free")
}

// budgetWorker builds a worker with continuous building on and a warmer with
// the given config, plus a commit helper that builds a fresh block from txs
// (grouped by sender, in order) and returns the env.
func budgetWorker(t *testing.T, cfg heavyWarmConfig) (*worker, func(txs ...*types.Transaction) *environment) {
	t.Helper()

	chainConfig := *ethashChainConfig
	borConfig := *chainConfig.Bor
	borConfig.RioBlock = big.NewInt(0)
	chainConfig.Bor = &borConfig

	w, backend, cleanup := newTestWorker(t, DefaultTestConfig(), &chainConfig, ethash.NewFaker(), rawdb.NewMemoryDatabase(), false, 0)
	t.Cleanup(cleanup)
	w.heavyWarm = newHeavyWarmer(cfg, &chainConfig, backend.chain, backend.txPool, w.minerTip, nil)
	w.sequencer = &recordingSequencer{refresh: 100 * time.Millisecond}
	w.running.Store(true)
	t.Cleanup(func() { w.running.Store(false) })

	signer := types.LatestSigner(&chainConfig)
	commit := func(txs ...*types.Transaction) *environment {
		parent := backend.chain.CurrentBlock()
		statedb, _, prefetchReader, processReader, err := backend.chain.StateAtWithReaders(parent.Root)
		require.NoError(t, err)
		work, err := w.prepareWork(&generateParams{
			timestamp:      uint64(time.Now().Add(5 * time.Second).Unix()),
			coinbase:       testBankAddress,
			parentHash:     parent.Hash(),
			statedb:        statedb,
			prefetchReader: prefetchReader,
			processReader:  processReader,
		}, false)
		require.NoError(t, err)
		work.header.ActualTime = time.Now().Add(5 * time.Second)

		groups := make(map[common.Address][]*txpool.LazyTransaction)
		for _, tx := range txs {
			from, err := types.Sender(signer, tx)
			require.NoError(t, err)
			groups[from] = append(groups[from], &txpool.LazyTransaction{
				Hash: tx.Hash(), Tx: tx, Time: tx.Time(),
				GasFeeCap: uint256.MustFromBig(tx.GasFeeCap()), GasTipCap: uint256.MustFromBig(tx.GasTipCap()),
				Gas: tx.Gas(),
			})
		}
		var baseFee *uint256.Int
		if work.header.BaseFee != nil {
			baseFee = uint256.MustFromBig(work.header.BaseFee)
		}
		plain := newTransactionsByPriceAndNonce(signer, groups, baseFee, nil)
		blobs := newTransactionsByPriceAndNonce(signer, nil, baseFee, nil)
		require.NoError(t, w.commitTransactions(work, plain, blobs, nil, nil))

		return work
	}
	return w, commit
}

func included(env *environment, tx *types.Transaction) bool {
	for _, got := range env.txs {
		if got.Hash() == tx.Hash() {
			return true
		}
	}
	return false
}

func TestCommitTransactionsBlockDeadlineIsNotABudgetHit(t *testing.T) {
	t.Parallel()

	cfg := testWarmConfig()
	cfg.gas = 30_000_000
	cfg.deferMax = time.Hour
	cfg.txBudget = time.Hour // only the block deadline can stop the loop
	w, commit := budgetWorker(t, cfg)

	signer := types.LatestSigner(w.chainConfig)
	price := func(n int64) *big.Int { return big.NewInt(n * params.InitialBaseFee) }
	loop := types.MustSignNewTx(testBankKey, signer, &types.LegacyTx{
		Nonce: 0, Value: big.NewInt(0), Gas: 4_000_000, GasPrice: price(10), Data: loopInitCode,
	})
	next := types.MustSignNewTx(testBankKey, signer, &types.LegacyTx{
		Nonce: 1, To: &testUserAddress, Value: big.NewInt(1), Gas: params.TxGas, GasPrice: price(10),
	})

	// Fire the block deadline only once the budgeted loop tx is executing.
	var (
		started       atomic.Bool
		budgetFlagSet atomic.Bool
		deadline      *time.Timer
	)
	w.budgetStartHook = func(env *environment) {
		if started.Swap(true) {
			return
		}
		budgetFlagSet.Store(env.evm.Interrupt() != &w.interruptBlockBuilding)
		deadline = time.AfterFunc(200*time.Microsecond, func() { w.interruptBlockBuilding.Store(true) })
	}
	defer func() {
		if deadline != nil {
			deadline.Stop()
		}
		w.interruptBlockBuilding.Store(false)
	}()

	env := commit(loop, next)

	require.True(t, started.Load(), "the loop tx ran under a budget")
	require.True(t, budgetFlagSet.Load(), "the budgeted tx ran with its own interrupt flag")
	require.False(t, included(env, loop), "the deadline stopped the loop tx")
	require.False(t, included(env, next), "the build stops after a deadline interrupt")
	require.False(t, queuedHashes(w.heavyWarm)[loop.Hash()], "a deadline kill is not queued as a budget hit")
	w.heavyWarm.mu.Lock()
	_, hit := w.heavyWarm.budgetHit[loop.Hash()]
	w.heavyWarm.mu.Unlock()
	require.False(t, hit, "a deadline kill is not recorded as a budget hit")
	require.Same(t, &w.interruptBlockBuilding, env.evm.Interrupt(), "the EVM gets its original interrupt flag back")
}

func TestCommitTransactionsBudgetCapPerBlock(t *testing.T) {
	t.Parallel()

	cfg := testWarmConfig()
	cfg.gas = 30_000_000
	cfg.deferMax = time.Hour
	cfg.txBudget = time.Millisecond
	cfg.budgetPerBlock = 1
	w, commit := budgetWorker(t, cfg)

	signer := types.LatestSigner(w.chainConfig)
	price := func(n int64) *big.Int { return big.NewInt(n * params.InitialBaseFee) }
	fund := types.MustSignNewTx(testBankKey, signer, &types.LegacyTx{
		Nonce: 0, To: &testUserAddress, Value: big.NewInt(1e17), Gas: params.TxGas, GasPrice: price(10),
	})
	bankLoop := types.MustSignNewTx(testBankKey, signer, &types.LegacyTx{
		Nonce: 1, Value: big.NewInt(0), Gas: 4_000_000, GasPrice: price(10), Data: loopInitCode,
	})
	userLoop := types.MustSignNewTx(testUserKey, signer, &types.LegacyTx{
		Nonce: 0, Value: big.NewInt(0), Gas: 4_000_000, GasPrice: price(5), Data: loopInitCode,
	})

	// One block: fund (21k gas), bank loop (interrupted, reverted: no gas),
	// user loop (4M gas, fits the 4.7M test gas limit).
	env := commit(fund, bankLoop, userLoop)
	require.True(t, included(env, fund))
	require.False(t, included(env, bankLoop), "first cold tx in the block: interrupted by the budget")
	require.Equal(t, 1, env.budgetInterrupts)
	require.True(t, included(env, userLoop), "cap reached: the next cold tx runs without a budget and is included")
}

func TestHeavyWarmShouldDeferHonorsFirstBudgetInterrupt(t *testing.T) {
	t.Parallel()

	cfg := testWarmConfig()
	cfg.deferMax = 100 * time.Millisecond
	cfg.txBudget = 10 * time.Millisecond
	w := newHeavyWarmer(cfg, params.TestChainConfig, nil, nil, nil, nil)

	heavy := warmTestTx(t, newKey(t), 0, testHeavyGas, 200, 20)

	// Warm just started, but the first budget interrupt was long ago: the
	// cold fallback wins, the tx is not deferred again.
	w.mu.Lock()
	w.running[heavy.Hash()] = time.Now()
	w.budgetHit[heavy.Hash()] = time.Now().Add(-time.Second)
	w.mu.Unlock()
	require.False(t, w.shouldDefer(heavy), "defermax counts from the first budget interrupt")

	// Recent first interrupt: the normal defer rule still applies.
	w.mu.Lock()
	w.budgetHit[heavy.Hash()] = time.Now()
	w.mu.Unlock()
	require.True(t, w.shouldDefer(heavy))
}

func TestHeavyWarmFinishedWarmExpires(t *testing.T) {
	t.Parallel()

	w := budgetTestWarmer(t)
	h := common.HexToHash("0x01")

	w.mu.Lock()
	w.done[h] = time.Now().Add(-2 * heavyWarmMemoryTTL)
	w.mu.Unlock()

	require.False(t, w.isWarm(h), "an old finished warm no longer counts")
	b, skip := w.budgetFor(h, false)
	require.Equal(t, w.cfg.txBudget, b, "expired warm: budgeted again")
	require.False(t, skip)

	w.mu.Lock()
	_, still := w.done[h]
	w.mu.Unlock()
	require.False(t, still, "expired entry removed on lookup")
}

func TestPruneMemoryDropsOldestWithHeadroom(t *testing.T) {
	t.Parallel()

	m := make(map[common.Hash]time.Time)
	now := time.Now()
	for i := 0; i <= heavyWarmMemoryMax; i++ { // one over the cap, all recent
		m[common.BigToHash(big.NewInt(int64(i)))] = now.Add(time.Duration(i) * time.Microsecond)
	}
	pruneMemory(m)

	require.LessOrEqual(t, len(m), heavyWarmMemoryMax*3/4, "prune leaves headroom")
	_, oldest := m[common.BigToHash(big.NewInt(0))]
	require.False(t, oldest, "oldest entries go first")
	_, newest := m[common.BigToHash(big.NewInt(int64(heavyWarmMemoryMax)))]
	require.True(t, newest, "newest entries stay")
}
