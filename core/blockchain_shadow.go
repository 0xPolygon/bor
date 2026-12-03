package core

import (
	"bytes"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/metrics"
)

// Lab-only live shadow, importer side. A shadow block is built by a peer on
// top of a real block, with synthetic transactions, an overlay and a remapped
// ecrecover. The importer executes and validates it like a real import, but
// skips header/seal verification and writes nothing: the state is committed
// in dry mode only (Level 0, counted bytes).

var (
	ErrShadowSprintStart   = errors.New("shadow: sprint-start height skipped")
	ErrShadowUnknownParent = errors.New("shadow: parent block or state not available")
	ErrShadowClosed        = errors.New("shadow: blockchain is stopped")

	shadowImportTimer       = metrics.NewRegisteredTimer("shadow/import/total", nil)
	shadowImportProcTimer   = metrics.NewRegisteredTimer("shadow/import/process", nil)
	shadowImportWitTimer    = metrics.NewRegisteredTimer("shadow/import/witness_encode", nil)
	shadowImportCommitTimer = metrics.NewRegisteredTimer("shadow/import/dry_commit", nil)
	shadowImportOkMeter     = metrics.NewRegisteredMeter("shadow/import/ok", nil)
	shadowImportFailMeter   = metrics.NewRegisteredMeter("shadow/import/fail", nil)
	shadowImportSkipMeter   = metrics.NewRegisteredMeter("shadow/import/skipped", nil)
)

// ShadowImportOpts carries the lab-only inputs of a shadow import.
type ShadowImportOpts struct {
	Table   *vm.ShadowEcrecoverTable // ecrecover remap, must match the producer's
	Overlay *state.ShadowOverlay     // set-only state edits, must match the producer's
}

// ShadowImportStats is what one shadow import measured.
type ShadowImportStats struct {
	Number        uint64
	Hash          common.Hash
	GasUsed       uint64
	Txs           int
	LockWait      time.Duration // time waiting for chainmu (a real import was running)
	Validate      time.Duration // ValidateBody
	Process       time.Duration // execute + state validation (ProcessBlock)
	WitnessEncode time.Duration
	WitnessBytes  int
	DryCommit     time.Duration
	Commit        state.DryCommitStats
	Total         time.Duration // from lock acquired to the end
}

// ProcessShadowBlock executes and validates a shadow block on top of its real
// parent and returns the measurements. Nothing is written to the database
// and the canonical chain is not touched.
func (bc *BlockChain) ProcessShadowBlock(block *types.Block, opts ShadowImportOpts) (ShadowImportStats, error) {
	stats := ShadowImportStats{Number: block.NumberU64(), Hash: block.Hash(), Txs: len(block.Transactions())}

	// Finalize at a sprint start calls SetStateSync on the chain, which would
	// overwrite the real block's state-sync data.
	if bor := bc.chainConfig.Bor; bor != nil && bor.IsSprintStart(block.NumberU64()) {
		shadowImportSkipMeter.Mark(1)
		return stats, ErrShadowSprintStart
	}

	waitStart := time.Now()
	if !bc.chainmu.TryLock() {
		return stats, ErrShadowClosed
	}
	defer bc.chainmu.Unlock()

	start := time.Now()
	stats.LockWait = start.Sub(waitStart)

	parent := bc.GetHeader(block.ParentHash(), block.NumberU64()-1)
	if parent == nil || !bc.HasState(parent.Root) {
		shadowImportFailMeter.Mark(1)
		return stats, ErrShadowUnknownParent
	}

	if err := bc.validator.ValidateBody(block); err != nil {
		shadowImportFailMeter.Mark(1)
		return stats, fmt.Errorf("shadow: body: %w", err)
	}
	stats.Validate = time.Since(start)

	witness, err := stateless.NewWitness(block.Header(), bc)
	if err != nil {
		shadowImportFailMeter.Mark(1)
		return stats, fmt.Errorf("shadow: witness: %w", err)
	}

	baseCfg := bc.cfg.VmConfig
	baseCfg.ShadowEcrecover = opts.Table

	var followupInterrupt atomic.Bool

	procStart := time.Now()
	// pipeOpts nil: never the pipelined state-root path.
	_, _, usedGas, statedb, _, err := bc.processBlockWithConfig(block, parent, witness, &followupInterrupt, nil, baseCfg, opts.Overlay)
	followupInterrupt.Store(true)
	stats.Process = time.Since(procStart)
	if statedb != nil {
		defer statedb.StopPrefetcher()
	}
	if err != nil {
		shadowImportFailMeter.Mark(1)
		return stats, fmt.Errorf("shadow: process: %w", err)
	}
	stats.GasUsed = usedGas

	// Same order as the producer: encode the witness, then the dry commit.
	if w := statedb.Witness(); w != nil {
		encStart := time.Now()
		var buf bytes.Buffer
		if err := w.EncodeRLP(&buf); err == nil {
			stats.WitnessEncode = time.Since(encStart)
			stats.WitnessBytes = buf.Len()
		}
	}

	commitStart := time.Now()
	cs, err := statedb.DryCommitStats(block.NumberU64(), bc.chainConfig.IsEIP158(block.Number()), bc.chainConfig.IsCancun(block.Number()))
	stats.DryCommit = time.Since(commitStart)
	if err != nil {
		shadowImportFailMeter.Mark(1)
		return stats, fmt.Errorf("shadow: dry commit: %w", err)
	}
	stats.Commit = cs
	stats.Total = time.Since(start)

	shadowImportOkMeter.Mark(1)
	shadowImportTimer.Update(stats.Total)
	shadowImportProcTimer.Update(stats.Process)
	shadowImportWitTimer.Update(stats.WitnessEncode)
	shadowImportCommitTimer.Update(stats.DryCommit)

	return stats, nil
}
