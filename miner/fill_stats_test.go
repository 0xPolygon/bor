package miner

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/metrics"
)

// Each pass adds its busy time; a pass that added no transaction is not
// productive.
func TestFillStatsRecordPass(t *testing.T) {
	t.Parallel()

	var s fillStats

	s.recordPass(fillPass{active: 10 * time.Millisecond, gas: 21000, txs: 1}, false)
	s.recordPass(fillPass{active: 5 * time.Millisecond}, true)

	if s.active != 15*time.Millisecond {
		t.Fatalf("active = %v, want 15ms", s.active)
	}

	if len(s.passes) != 2 {
		t.Fatalf("passes = %d, want 2", len(s.passes))
	}

	if got := s.productive(); got != 1 {
		t.Fatalf("productive = %d, want 1", got)
	}

	if s.interrupted != 1 {
		t.Fatalf("interrupted = %d, want 1", s.interrupted)
	}
}

// busy is the builder's work on the block: pool passes plus adopted-window
// seeding. Idle time between passes is not busy time.
func TestFillStatsBusyExcludesIdle(t *testing.T) {
	t.Parallel()

	s := fillStats{active: 30 * time.Millisecond, seed: 5 * time.Millisecond, idle: time.Second}

	if got := s.busy(); got != 35*time.Millisecond {
		t.Fatalf("busy = %v, want 35ms", got)
	}
}

// A clone must not share the per-pass slice: commit copies the environment
// while the builder may still append passes to the original.
func TestFillStatsCloneIsDeep(t *testing.T) {
	t.Parallel()

	var s fillStats

	s.recordPass(fillPass{active: time.Millisecond, gas: 1, txs: 1}, false)

	c := s.clone()
	s.recordPass(fillPass{active: time.Millisecond}, false)
	s.passes[0].gas = 99

	if len(c.passes) != 1 || c.passes[0].gas != 1 {
		t.Fatalf("clone shares state with the original: %+v", c.passes)
	}
}

// mgaspsActive keeps the Duration encoding of worker/chain/mgasps
// (milli-gas per ns = Mgas/s) and skips blocks it cannot rate.
func TestMgaspsActive(t *testing.T) {
	t.Parallel()

	got, ok := mgaspsActive(150_000_000, 500*time.Millisecond)
	if !ok || got != time.Duration(300) {
		t.Fatalf("mgaspsActive = %v,%v, want 300,true", got, ok)
	}

	if _, ok := mgaspsActive(0, time.Second); ok {
		t.Fatal("empty block must not be rated")
	}

	if _, ok := mgaspsActive(21000, 0); ok {
		t.Fatal("zero busy time must not be rated")
	}
}

func TestFillUtilization(t *testing.T) {
	t.Parallel()

	if got := utilizationPct(30*time.Millisecond, 120*time.Millisecond); got != 25 {
		t.Fatalf("utilization = %d, want 25", got)
	}

	if got := utilizationPct(time.Millisecond, 0); got != 0 {
		t.Fatalf("utilization with no window = %d, want 0", got)
	}

	// Clock jitter can push busy a hair over the window; cap at 100.
	if got := utilizationPct(121*time.Millisecond, 120*time.Millisecond); got != 100 {
		t.Fatalf("utilization over window = %d, want 100", got)
	}
}

// commit and submitForSealing hand a copy of the environment to the sealing
// task. A field missing from copy() would silently zero every new metric.
func TestEnvironmentCopyKeepsFillStats(t *testing.T) {
	t.Parallel()

	w, _, _ := newSequencerTestWorker(t)

	work, err := w.prepareWork(&generateParams{coinbase: testBankAddress}, false)
	if err != nil {
		t.Fatalf("prepareWork: %v", err)
	}

	work.fill.recordPass(fillPass{active: 7 * time.Millisecond, gas: 21000, txs: 1}, false)
	work.fill.seed = 2 * time.Millisecond
	work.fill.idle = 90 * time.Millisecond
	work.fill.pending = time.Millisecond
	work.fill.window = 120 * time.Millisecond

	cpy := work.copy()

	if cpy.fill.active != 7*time.Millisecond || cpy.fill.seed != 2*time.Millisecond ||
		cpy.fill.idle != 90*time.Millisecond || cpy.fill.pending != time.Millisecond ||
		cpy.fill.window != 120*time.Millisecond || len(cpy.fill.passes) != 1 {
		t.Fatalf("copy lost fill stats: %+v", cpy.fill)
	}
}

// Under continuous building the loop runs several passes with idle gaps;
// busy time must stay below the window the loop held the block open.
func TestFillBlockLoopRecordsPassesAndIdle(t *testing.T) {
	t.Parallel()

	w, b, rec := newSequencerTestWorker(t)
	rec.refresh = 50 * time.Millisecond
	w.start()

	genParams := &generateParams{coinbase: testBankAddress}

	work, err := w.prepareWork(genParams, false)
	if err != nil {
		t.Fatalf("prepareWork: %v", err)
	}

	b.txPool.Add([]*types.Transaction{b.newRandomTxWithNonce(false, 0)}, true)
	waitFor(t, 5*time.Second, func() bool { return countPendingTransactions(b) >= 1 })

	work.header.ActualTime = time.Now().Add(sealMargin + 400*time.Millisecond)

	if err := w.fillBlock(nil, work, genParams); err != nil {
		t.Fatalf("fillBlock: %v", err)
	}

	f := work.fill
	if len(f.passes) < 2 {
		t.Fatalf("passes = %d, want >= 2", len(f.passes))
	}

	if f.idle <= 0 {
		t.Fatalf("idle = %v, want > 0", f.idle)
	}

	if f.window <= 0 || f.busy() >= f.window {
		t.Fatalf("busy %v must be below window %v", f.busy(), f.window)
	}

	if f.busy()+f.idle > f.window {
		t.Fatalf("busy %v + idle %v exceeds window %v", f.busy(), f.idle, f.window)
	}

	var gas uint64

	txs := 0

	for _, p := range f.passes {
		gas += p.gas
		txs += p.txs
	}

	if gas != work.header.GasUsed || txs != work.tcount {
		t.Fatalf("per-pass sums gas=%d txs=%d, want header gas=%d tcount=%d", gas, txs, work.header.GasUsed, work.tcount)
	}

	if f.productive() < 1 {
		t.Fatal("the pass that committed the pool tx must count as productive")
	}
}

// The stock path (poll=0) is one pass and no idle: mgasps_active then
// continues the pre-LLS worker/chain/mgasps series.
func TestFillBlockZeroPollRecordsOnePass(t *testing.T) {
	t.Parallel()

	w, _, rec := newSequencerTestWorker(t)
	rec.refresh = 0
	w.start()

	genParams := &generateParams{coinbase: testBankAddress}

	work, err := w.prepareWork(genParams, false)
	if err != nil {
		t.Fatalf("prepareWork: %v", err)
	}

	work.header.ActualTime = time.Now().Add(2 * time.Second)

	if err := w.fillBlock(nil, work, genParams); err != nil {
		t.Fatalf("fillBlock: %v", err)
	}

	if len(work.fill.passes) != 1 || work.fill.idle != 0 || work.fill.window <= 0 {
		t.Fatalf("stock fill stats = %+v, want 1 pass, 0 idle, window > 0", work.fill)
	}
}

// A complete adopted window is seeded, never filled from the pool: its
// cost is seed time, with zero passes.
func TestFillBlockCompleteWindowRecordsSeed(t *testing.T) {
	t.Parallel()

	w, b, _ := newSequencerTestWorker(t)

	genParams := &generateParams{coinbase: testBankAddress}

	work, err := w.prepareWork(genParams, false)
	if err != nil {
		t.Fatalf("prepareWork: %v", err)
	}

	parent := b.chain.CurrentBlock()
	genParams.adoption = &AdoptedWindow{
		Number:     work.header.Number.Uint64(),
		Timestamp:  work.header.Time,
		ParentHash: parent.Hash(),
		GasLimit:   work.header.GasLimit,
		BaseFee:    eip1559.CalcBaseFee(b.chain.Config(), parent),
		Txs:        []*types.Transaction{b.newRandomTxWithNonce(false, 0)},
		Complete:   true,
	}

	if err := w.fillBlock(nil, work, genParams); err != nil {
		t.Fatalf("fillBlock: %v", err)
	}

	if work.fill.seed <= 0 || len(work.fill.passes) != 0 || work.fill.window <= 0 {
		t.Fatalf("complete window fill stats = %+v, want seed > 0, 0 passes, window > 0", work.fill)
	}
}

// A pass that ends with the block-time interrupt raised is counted.
func TestFillTransactionsCountsInterruptedPass(t *testing.T) {
	t.Parallel()

	w, _, _ := newSequencerTestWorker(t)

	work, err := w.prepareWork(&generateParams{coinbase: testBankAddress}, false)
	if err != nil {
		t.Fatalf("prepareWork: %v", err)
	}

	flag, _ := w.interruptStateForEnv(work)
	flag.Store(true)

	defer flag.Store(false)

	if err := w.fillTransactions(new(atomic.Int32), work, nil); err != nil {
		t.Fatalf("fillTransactions: %v", err)
	}

	if work.fill.interrupted != 1 || len(work.fill.passes) != 1 {
		t.Fatalf("fill stats = %+v, want 1 interrupted pass", work.fill)
	}
}

// emitFillMetrics rates only blocks that went through fillBlock and carry
// gas; the fill family is emitted for every filled block.
func TestEmitFillMetrics(t *testing.T) {
	metrics.Enable()

	w, _, _ := newSequencerTestWorker(t)

	work, err := w.prepareWork(&generateParams{coinbase: testBankAddress}, false)
	if err != nil {
		t.Fatalf("prepareWork: %v", err)
	}

	header := types.CopyHeader(work.header)
	header.GasUsed = 21000
	block := types.NewBlockWithHeader(header)

	filled := &task{state: work.state, fill: fillStats{window: 100 * time.Millisecond}, finalizeElapsed: time.Millisecond}
	filled.fill.recordPass(fillPass{active: 10 * time.Millisecond, gas: 21000, txs: 1}, false)

	passesBefore := fillPassesHistogram.Snapshot().Count()
	workerMgaspsActiveTimer.Snapshot() // a ResettingTimer snapshot drains it

	emitFillMetrics(filled, block, time.Millisecond)

	if fillPassesHistogram.Snapshot().Count() != passesBefore+1 {
		t.Fatal("fill/passes not emitted for a filled block")
	}

	if workerMgaspsActiveTimer.Snapshot().Count() != 1 {
		t.Fatal("mgasps_active not emitted for a filled block with gas")
	}

	// A copy that never went through fillBlock (pre-Rio empty pre-seal)
	// must not touch the fill family.
	passesBefore = fillPassesHistogram.Snapshot().Count()

	emitFillMetrics(&task{state: work.state}, block, time.Millisecond)

	if fillPassesHistogram.Snapshot().Count() != passesBefore {
		t.Fatal("fill metrics emitted for a block that was never filled")
	}

	// An empty block is not rated, like the import path.
	empty := types.NewBlockWithHeader(types.CopyHeader(work.header))
	workerMgaspsActiveTimer.Snapshot()

	emitFillMetrics(filled, empty, time.Millisecond)

	if workerMgaspsActiveTimer.Snapshot().Count() != 0 {
		t.Fatal("mgasps_active emitted for an empty block")
	}
}

// End to end: a sealed block carries its fill stats from fillBlock through
// commit's environment copy into the task, so resultLoop emits them.
func TestSealedBlockEmitsFillMetrics(t *testing.T) {
	metrics.Enable()

	w, b, rec := newSequencerTestWorker(t)
	rec.refresh = 50 * time.Millisecond

	head := b.chain.CurrentBlock()
	b.setMilestone(head.Number.Uint64(), head.Hash())
	w.noempty.Store(true)

	before := fillPassesHistogram.Snapshot().Count()

	w.start()
	defer w.stop()

	b.txPool.Add([]*types.Transaction{b.newRandomTxWithNonce(false, 0)}, true)

	waitFor(t, 15*time.Second, func() bool {
		return fillPassesHistogram.Snapshot().Count() > before
	})
}

// The store barrier wait was hidden inside productionElapsed; it gets its
// own timer. Only a real store wait is a sample: the inactive-sequencing
// bypass returns at once and must not dilute the wait distribution.
func TestSealBarrierTimesOnlyTheStoreWait(t *testing.T) {
	metrics.Enable()

	w, _, _ := newSequencerTestWorker(t)

	work, err := w.prepareWork(&generateParams{coinbase: testBankAddress}, false)
	if err != nil {
		t.Fatalf("prepareWork: %v", err)
	}

	// Not running: sequencing is inactive, the barrier is bypassed.
	before := sealBarrierTimer.Snapshot().Count()

	if !w.sealBarrier(work) {
		t.Fatal("inactive sequencing must not block sealing")
	}

	if got := sealBarrierTimer.Snapshot().Count(); got != before {
		t.Fatalf("bypassed barrier recorded a wait sample (%d -> %d)", before, got)
	}

	w.start()
	defer w.stop()

	before = sealBarrierTimer.Snapshot().Count()

	w.sealBarrier(work)

	if sealBarrierTimer.Snapshot().Count() < before+1 {
		t.Fatal("store wait not timed")
	}
}

// execution_active is worker/chain/execution on busy time: idle between
// passes and the window around it never count.
func TestExecutionActive(t *testing.T) {
	t.Parallel()

	w, _, _ := newSequencerTestWorker(t)

	work, err := w.prepareWork(&generateParams{coinbase: testBankAddress}, false)
	if err != nil {
		t.Fatalf("prepareWork: %v", err)
	}

	tk := &task{
		state:                work.state,
		finalizeElapsed:      4 * time.Millisecond,
		intermediateRootTime: 3 * time.Millisecond,
		fill:                 fillStats{window: time.Second, idle: 900 * time.Millisecond},
	}
	tk.fill.recordPass(fillPass{active: 20 * time.Millisecond}, false)
	tk.state.AccountReads = 2 * time.Millisecond

	got, ok := executionActive(tk)
	if !ok || got != 19*time.Millisecond {
		t.Fatalf("executionActive = %v,%v, want 19ms,true", got, ok)
	}

	if _, ok := executionActive(&task{state: work.state}); ok {
		t.Fatal("a block that was never filled must not be rated")
	}
}

// execution_active follows the written-block rule of the other busy-time
// metrics: emitExecutionMetrics runs before the chain write and must not
// emit it; emitCommitMetrics runs after a successful write and does.
func TestExecutionActiveEmittedOnlyAfterWrite(t *testing.T) {
	metrics.Enable()

	w, _, _ := newSequencerTestWorker(t)

	work, err := w.prepareWork(&generateParams{coinbase: testBankAddress}, false)
	if err != nil {
		t.Fatalf("prepareWork: %v", err)
	}

	tk := &task{state: work.state, fill: fillStats{window: time.Second}}
	tk.fill.recordPass(fillPass{active: 20 * time.Millisecond}, false)

	before := workerExecutionActiveTimer.Snapshot().Count()

	emitExecutionMetrics(tk)

	if got := workerExecutionActiveTimer.Snapshot().Count(); got != before {
		t.Fatalf("execution_active emitted before the write (%d -> %d)", before, got)
	}

	emitCommitMetrics(tk, types.NewBlockWithHeader(types.CopyHeader(work.header)), time.Millisecond)

	if workerExecutionActiveTimer.Snapshot().Count() != before+1 {
		t.Fatal("execution_active not emitted after the write")
	}
}
