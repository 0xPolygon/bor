package miner

import (
	"math"
	"sync/atomic"
)

// planGasMul scales the gas budget of the builder's prefetch plan (lab A/B;
// 0 or 1 = stock). The plan is budgeted by declared gas limits, but the
// builder fills by gas used; Polymarket txs declare ~4x what they use, so a
// stock plan covers only part of what the builder will include and the rest
// reaches the builder never prefetched.
var planGasMul atomic.Int32

// SetPlanGasMul sets the multiplier and returns the value in effect.
func SetPlanGasMul(k int) int {
	if k < 0 {
		k = 0
	}
	planGasMul.Store(int32(k))

	return max(1, k)
}

// Adaptive plan budget (lab A/B): scale the budget by the declared/used gas
// ratio the builder has seen, so the plan covers what will really fit.
var (
	planAdaptive       atomic.Bool
	lastPlanRatioMilli atomic.Uint64 // declared/used ×1000 of the latest build with enough data
)

const (
	planAdaptiveMinUsed   = 20_000_000 // gas used in this build before its own ratio is trusted
	planAdaptiveMarginPct = 125        // budget margin over the observed ratio
	planAdaptiveMaxMilli  = 50_000     // never scale by more than 50x
)

// SetPlanAdaptive switches the adaptive plan budget (it wins over planGasMul).
func SetPlanAdaptive(on bool) { planAdaptive.Store(on) }

// planBudgetFor returns the gas budget of the next prefetch plan for env.
func planBudgetFor(env *environment, gasLimit uint64) uint64 {
	if !planAdaptive.Load() || env == nil {
		return planBudget(gasLimit)
	}

	r := lastPlanRatioMilli.Load()
	if env.planUsed >= planAdaptiveMinUsed && env.planDecl > 0 {
		r = env.planDecl * 1000 / env.planUsed
		lastPlanRatioMilli.Store(r)
	}

	r = r * planAdaptiveMarginPct / 100
	r = min(max(r, 1000), planAdaptiveMaxMilli)

	if gasLimit > math.MaxUint64/r {
		return math.MaxUint64
	}

	return gasLimit * r / 1000
}

func planBudget(gasLimit uint64) uint64 {
	k := uint64(planGasMul.Load())
	if k <= 1 {
		return gasLimit
	}
	if gasLimit > math.MaxUint64/k {
		return math.MaxUint64
	}

	return gasLimit * k
}

// planAll (lab A/B, "send every tx once"): the builder plan lists every pending
// tx not yet prefetched or sent in this build, with no gas budget (only a
// per-pass count cap). Already prefetched / sent txs are skipped for free.
var (
	planAll    atomic.Bool
	planAllCap atomic.Int32
)

const (
	planAllDefaultCap = 4096
	planAllChanSize   = 16384 // builder plan and prefetch stream channels under planAll
)

// SetPlanAll switches planAll; capPerPass <= 0 keeps the default cap.
func SetPlanAll(on bool, capPerPass int) (bool, int) {
	if capPerPass <= 0 {
		capPerPass = planAllDefaultCap
	}
	planAllCap.Store(int32(capPerPass))
	planAll.Store(on)

	return on, capPerPass
}

func prefetchChanSize() int {
	if planAll.Load() {
		return planAllChanSize
	}

	return prefetchChanBufSize
}
