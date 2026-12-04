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
