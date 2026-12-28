package miner

import (
	"time"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/metrics"
)

// Builder busy-time metrics. Under continuous building (sequencer poll > 0)
// the builder runs fillTransactions many times per block and sleeps between
// passes, so productionElapsed measures the window the block was held open,
// not how fast the builder executed. worker/chain/mgasps and
// worker/chain/execution keep their old meaning; the metrics below rate the
// builder on its busy time only.
//
// "Busy" is builder-goroutine wall time inside the fill passes and the
// adopted-window seeding: pool snapshot, heap build and transaction
// execution. It is not pure EVM time, and it excludes prefetcher work, which
// runs on other goroutines.

// fillMetrics is the busy-time metric set. emitFillMetrics reports into the
// instance registered on the default registry; tests build their own on a
// fresh registry so samples from other tests never share a reservoir.
type fillMetrics struct {
	// mgaspsActive is gas / (busy + finalize + write), encoded like
	// worker/chain/mgasps (milli-gas per ns = Mgas/s). With one pass and no
	// idle it is comparable to the pre-continuous-building mgasps series,
	// minus the seal-barrier wait and environment-copy overhead that
	// productionElapsed also counts.
	mgaspsActive *metrics.ResettingTimer
	// executionActive is busy + finalize minus trie reads, Bor consensus and
	// IntermediateRoot: worker/chain/execution on busy time.
	executionActive *metrics.Timer

	active      *metrics.Timer // pool passes only
	seed        *metrics.Timer // adopted-window seeding
	idle        *metrics.Timer
	window      *metrics.Timer
	pending     *metrics.Timer
	utilization metrics.Histogram
	passes      metrics.Histogram
	productive  metrics.Histogram
	passActive  *metrics.Timer
	passGas     metrics.Histogram
	passTxs     metrics.Histogram
}

func newFillMetrics(r metrics.Registry) *fillMetrics {
	hist := func(name string) metrics.Histogram {
		return metrics.NewRegisteredHistogram(name, r, metrics.NewExpDecaySample(1028, 0.015))
	}

	return &fillMetrics{
		mgaspsActive:    metrics.NewRegisteredResettingTimer("worker/chain/mgasps_active", r),
		executionActive: metrics.NewRegisteredTimer("worker/chain/execution_active", r),
		active:          metrics.NewRegisteredTimer("worker/chain/fill/active", r),
		seed:            metrics.NewRegisteredTimer("worker/chain/fill/seed", r),
		idle:            metrics.NewRegisteredTimer("worker/chain/fill/idle", r),
		window:          metrics.NewRegisteredTimer("worker/chain/fill/window", r),
		pending:         metrics.NewRegisteredTimer("worker/chain/fill/pending", r),
		utilization:     hist("worker/chain/fill/utilization"),
		passes:          hist("worker/chain/fill/passes"),
		productive:      hist("worker/chain/fill/passes_productive"),
		passActive:      metrics.NewRegisteredTimer("worker/chain/fill/pass/active", r),
		passGas:         hist("worker/chain/fill/pass/gas"),
		passTxs:         hist("worker/chain/fill/pass/txs"),
	}
}

var (
	workerFillMetrics = newFillMetrics(nil)

	// sealBarrierTimer is the store wait in sealBarrier (AwaitSequenced);
	// bypasses that never wait are not sampled.
	sealBarrierTimer = metrics.NewRegisteredTimer("worker/sealBarrier", nil)
)

// fillPass is one fillTransactions call: its busy time and what it added.
type fillPass struct {
	active time.Duration
	gas    uint64
	txs    int
}

// fillStats accumulates one block's fill work. It lives on the environment
// and is written only by the builder goroutine.
type fillStats struct {
	active  time.Duration // sum of pass busy time
	seed    time.Duration // adopted-window seeding
	idle    time.Duration // sleeps between passes
	pending time.Duration // sum of pool snapshot time (inside active)
	window  time.Duration // fillBlock start to return; zero if fillBlock never ran
	passes  []fillPass
}

func (s *fillStats) recordPass(p fillPass) {
	s.active += p.active
	s.passes = append(s.passes, p)
}

// productive counts the passes that added at least one transaction.
func (s *fillStats) productive() int {
	n := 0

	for _, p := range s.passes {
		if p.txs > 0 {
			n++
		}
	}

	return n
}

// busy is the builder's work on the block, excluding idle time.
func (s *fillStats) busy() time.Duration {
	return s.active + s.seed
}

// clone returns a copy that shares no state with s.
func (s fillStats) clone() fillStats {
	s.passes = append([]fillPass(nil), s.passes...)

	return s
}

// mgaspsActive rates gas over busy time in the worker/chain/mgasps encoding.
// Empty blocks and zero durations are not rated, like the import path.
func mgaspsActive(gas uint64, busy time.Duration) (time.Duration, bool) {
	if gas == 0 || busy <= 0 {
		return 0, false
	}

	return time.Duration(float64(gas) * 1000 / float64(busy)), true
}

// utilizationPct is the share of the window the builder was busy, 0–100.
func utilizationPct(busy, window time.Duration) int64 {
	if window <= 0 {
		return 0
	}

	return min(int64(busy*100/window), 100)
}

// emitFillMetrics reports a written block's fill stats. Blocks that never went
// through fillBlock (the pre-Rio empty pre-seal copy) carry a zero window and
// are skipped.
func emitFillMetrics(task *task, block *types.Block, writeElapsed time.Duration) {
	workerFillMetrics.emit(task, block, writeElapsed)
}

func (m *fillMetrics) emit(task *task, block *types.Block, writeElapsed time.Duration) {
	f := &task.fill
	if f.window <= 0 {
		return
	}

	if v, ok := mgaspsActive(block.GasUsed(), f.busy()+task.finalizeElapsed+writeElapsed); ok {
		m.mgaspsActive.Update(v)
	}

	if v, ok := executionActive(task); ok {
		m.executionActive.Update(v)
	}

	m.active.Update(f.active)
	m.seed.Update(f.seed)
	m.idle.Update(f.idle)
	m.window.Update(f.window)
	m.pending.Update(f.pending)
	m.utilization.Update(utilizationPct(f.busy(), f.window))
	m.passes.Update(int64(len(f.passes)))
	m.productive.Update(int64(f.productive()))

	for _, p := range f.passes {
		m.passActive.Update(p.active)
		m.passGas.Update(int64(p.gas))
		m.passTxs.Update(int64(p.txs))
	}
}

// executionActive is worker/chain/execution computed on busy time: the
// fill work plus FinalizeAndAssemble, minus trie reads, Bor consensus and
// IntermediateRoot. ok is false for blocks that never went through fillBlock.
func executionActive(task *task) (time.Duration, bool) {
	if task.fill.window <= 0 {
		return 0, false
	}

	s := task.state
	trieRead := s.SnapshotAccountReads + s.AccountReads + s.SnapshotStorageReads + s.StorageReads

	return max(task.fill.busy()+task.finalizeElapsed-trieRead-s.BorConsensusTime-task.intermediateRootTime, 0), true
}
