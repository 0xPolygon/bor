package miner

import (
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/metrics"
)

// Prefetch gate (experimental, off by default; set live for A/B tests).
//
// With continuous fill the builder can run ahead of the build prefetcher, and
// a tx whose prefetch has not finished reads cold storage on the critical
// path. The gate defers such a tx to a later fill pass (its sender returns
// with the next pending snapshot) so the builder applies prefetched txs
// first. Two limits keep it from starving or under-filling the block:
//   - grace: a tx that arrived at least this long ago is applied anyway;
//   - tail: within this time of the block deadline the gate is off.
// Cost: txs can leave strict price order while they wait (at most grace).

type prefetchGateCfg struct {
	on    bool
	grace time.Duration
	tail  time.Duration
}

var (
	prefetchGate atomic.Pointer[prefetchGateCfg]

	prefetchGateDeferredMeter = metrics.NewRegisteredMeter("miner/prefetchgate/deferred", nil)
	prefetchGateGraceMeter    = metrics.NewRegisteredMeter("miner/prefetchgate/grace", nil)
	prefetchGateTailMeter     = metrics.NewRegisteredMeter("miner/prefetchgate/tail", nil)
)

// SetPrefetchGate switches the gate. It applies from the next tx considered.
func SetPrefetchGate(on bool, grace, tail time.Duration) {
	prefetchGate.Store(&prefetchGateCfg{on: on, grace: grace, tail: tail})
}

// PrefetchGateConfig returns the current gate settings.
func PrefetchGateConfig() (on bool, grace, tail time.Duration) {
	if g := prefetchGate.Load(); g != nil {
		return g.on, g.grace, g.tail
	}

	return false, 0, 0
}

// prefetchGateDefer reports whether the builder should skip this tx for now.
func (env *environment) prefetchGateDefer(ltx *txpool.LazyTransaction, hash common.Hash) bool {
	g := prefetchGate.Load()
	if g == nil || !g.on || env.prefetchedTxHashes == nil {
		return false
	}

	if _, ok := env.prefetchedTxHashes.Load(hash); ok {
		return false
	}

	if env.header != nil && time.Until(env.header.GetActualTime()) <= g.tail {
		prefetchGateTailMeter.Mark(1)
		return false
	}

	if ltx != nil && !ltx.Time.IsZero() && time.Since(ltx.Time) >= g.grace {
		prefetchGateGraceMeter.Mark(1)
		return false
	}

	prefetchGateDeferredMeter.Mark(1)

	if env.shadowApply != nil {
		env.shadowApply.GateDeferred++
	}

	return true
}
