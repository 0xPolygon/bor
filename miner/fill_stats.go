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
var (
	// workerMgaspsActiveTimer is gas / (busy + finalize + write), encoded
	// like worker/chain/mgasps (milli-gas per ns = Mgas/s). With one pass and
	// no idle it continues the pre-continuous-building mgasps series.
	workerMgaspsActiveTimer = metrics.NewRegisteredResettingTimer("worker/chain/mgasps_active", nil)
	// workerExecutionActiveTimer is busy + finalize minus trie reads, Bor
	// consensus and IntermediateRoot: worker/chain/execution on busy time.
	workerExecutionActiveTimer = metrics.NewRegisteredTimer("worker/chain/execution_active", nil)

	fillActiveTimer          = metrics.NewRegisteredTimer("worker/chain/fill/active", nil)
	fillIdleTimer            = metrics.NewRegisteredTimer("worker/chain/fill/idle", nil)
	fillWindowTimer          = metrics.NewRegisteredTimer("worker/chain/fill/window", nil)
	fillPendingTimer         = metrics.NewRegisteredTimer("worker/chain/fill/pending", nil)
	fillUtilizationHistogram = metrics.NewRegisteredHistogram("worker/chain/fill/utilization", nil, metrics.NewExpDecaySample(1028, 0.015))
	fillPassesHistogram      = metrics.NewRegisteredHistogram("worker/chain/fill/passes", nil, metrics.NewExpDecaySample(1028, 0.015))
	fillProductiveHistogram  = metrics.NewRegisteredHistogram("worker/chain/fill/passes_productive", nil, metrics.NewExpDecaySample(1028, 0.015))
	fillInterruptedCounter   = metrics.NewRegisteredCounter("worker/chain/fill/interrupted_passes", nil)
	fillPassActiveTimer      = metrics.NewRegisteredTimer("worker/chain/fill/pass/active", nil)
	fillPassGasHistogram     = metrics.NewRegisteredHistogram("worker/chain/fill/pass/gas", nil, metrics.NewExpDecaySample(1028, 0.015))
	fillPassTxsHistogram     = metrics.NewRegisteredHistogram("worker/chain/fill/pass/txs", nil, metrics.NewExpDecaySample(1028, 0.015))
	sealBarrierTimer         = metrics.NewRegisteredTimer("worker/sealBarrier", nil)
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
	active      time.Duration // sum of pass busy time
	seed        time.Duration // adopted-window seeding
	idle        time.Duration // sleeps between passes
	pending     time.Duration // sum of pool snapshot time (inside active)
	window      time.Duration // fillBlock start to return; zero if fillBlock never ran
	interrupted int           // passes that ended with the block-time interrupt raised
	passes      []fillPass
}

func (s *fillStats) recordPass(p fillPass, interrupted bool) {
	s.active += p.active
	s.passes = append(s.passes, p)

	if interrupted {
		s.interrupted++
	}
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
	f := &task.fill
	if f.window <= 0 {
		return
	}

	if v, ok := mgaspsActive(block.GasUsed(), f.busy()+task.finalizeElapsed+writeElapsed); ok {
		workerMgaspsActiveTimer.Update(v)
	}

	if v, ok := executionActive(task); ok {
		workerExecutionActiveTimer.Update(v)
	}

	fillActiveTimer.Update(f.busy())
	fillIdleTimer.Update(f.idle)
	fillWindowTimer.Update(f.window)
	fillPendingTimer.Update(f.pending)
	fillUtilizationHistogram.Update(utilizationPct(f.busy(), f.window))
	fillPassesHistogram.Update(int64(len(f.passes)))
	fillProductiveHistogram.Update(int64(f.productive()))

	if f.interrupted > 0 {
		fillInterruptedCounter.Inc(int64(f.interrupted))
	}

	for _, p := range f.passes {
		fillPassActiveTimer.Update(p.active)
		fillPassGasHistogram.Update(int64(p.gas))
		fillPassTxsHistogram.Update(int64(p.txs))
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
