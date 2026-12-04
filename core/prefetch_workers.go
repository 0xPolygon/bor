package core

import (
	"runtime"
	"sync/atomic"
)

// prefetchWorkersOverride sets the prefetch worker pool size (lab A/B; 0 =
// default 4/5 of the CPUs). Prefetch workers mostly wait on cold state reads,
// so more workers than CPUs can add read parallelism. Applies to streams
// started after the change.
var prefetchWorkersOverride atomic.Int32

// SetPrefetchWorkers sets the override (0 restores the default) and returns
// the worker count new streams will use.
func SetPrefetchWorkers(n int) int {
	if n < 0 {
		n = 0
	}
	prefetchWorkersOverride.Store(int32(n))

	return prefetchWorkers()
}

func prefetchWorkers() int {
	if n := prefetchWorkersOverride.Load(); n > 0 {
		return int(n)
	}

	return max(1, 4*runtime.NumCPU()/5)
}
