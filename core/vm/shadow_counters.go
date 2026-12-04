package vm

import (
	"sync"
	"sync/atomic"
	"time"
)

// ShadowCounters is LAB-ONLY (live-shadow load test) per-block instrumentation.
// One instance is owned by one shadow build or shadow import and reached
// through Config.ShadowCounters; nil on every production config, so the hot
// paths pay one nil check. Counters are atomic because prefetch and V2 workers
// share the config across goroutines.
type ShadowCounters struct {
	// MulmodMemoOff makes MULMOD call stock uint256.MulMod (A/B "off" arm).
	MulmodMemoOff bool

	MulmodHit    atomic.Int64 // full-width modulus, reciprocal reused
	MulmodMiss   atomic.Int64 // full-width modulus, reciprocal recomputed
	MulmodNarrow atomic.Int64 // modulus < 2^192 (or zero): memo not applicable
	MulmodOff    atomic.Int64 // full-width modulus with the memo switched off

	EcrecoverCalls     atomic.Int64 // calls to precompile 0x01
	EcrecoverNanos     atomic.Int64 // wall time inside those calls (incl. cache lookups)
	EcrecoverCacheHit  atomic.Int64 // shared result cache hit
	EcrecoverCacheMiss atomic.Int64 // shared result cache miss

	PrefetchTxs         atomic.Int64 // prefetch tx executions that returned without a consensus error
	PrefetchInterrupted atomic.Int64 // ...of which the EVM was interrupted (still counted as done)
	PrefetchReverted    atomic.Int64 // ...of which the tx reverted or failed in the EVM (not interrupt)
	PrefetchFailed      atomic.Int64 // prefetch executions that returned a consensus error or were skipped

	lastRevert atomic.Pointer[shadowRevert]

	// Deep stats (set by the miner only when they are on): per-tx prefetch
	// run start (unix ns, first run) and outcome of the last run.
	TxStart   *sync.Map // common.Hash -> int64
	TxOutcome *sync.Map // common.Hash -> uint8 (PrefetchOutcome*)
}

// Prefetch run outcomes recorded in ShadowCounters.TxOutcome.
const (
	PrefetchOutcomeOK          uint8 = 1
	PrefetchOutcomeReverted    uint8 = 2
	PrefetchOutcomeInterrupted uint8 = 3
	PrefetchOutcomeFailed      uint8 = 4 // consensus error or skipped: never marked done
)

// NewShadowCounters returns a fresh counter set.
func NewShadowCounters(mulmodMemoOff bool) *ShadowCounters {
	return &ShadowCounters{MulmodMemoOff: mulmodMemoOff}
}

// ShadowCountersSnapshot is a plain copy for records/JSON.
type ShadowCountersSnapshot struct {
	MulmodHit           int64   `json:"mulmodHit"`
	MulmodMiss          int64   `json:"mulmodMiss"`
	MulmodNarrow        int64   `json:"mulmodNarrow"`
	MulmodOff           int64   `json:"mulmodOff"`
	EcrecoverCalls      int64   `json:"ecrecoverCalls"`
	EcrecoverMs         float64 `json:"ecrecoverMs"`
	EcrecoverCacheHit   int64   `json:"ecrecoverCacheHit"`
	EcrecoverCacheMiss  int64   `json:"ecrecoverCacheMiss"`
	PrefetchTxs         int64   `json:"prefetchTxs"`
	PrefetchInterrupted int64   `json:"prefetchInterrupted"`
	PrefetchReverted    int64   `json:"prefetchReverted"`
	PrefetchFailed      int64   `json:"prefetchFailed"`
}

// Snapshot copies the counters. Nil-safe (returns zeros).
func (c *ShadowCounters) Snapshot() ShadowCountersSnapshot {
	if c == nil {
		return ShadowCountersSnapshot{}
	}

	return ShadowCountersSnapshot{
		MulmodHit:           c.MulmodHit.Load(),
		MulmodMiss:          c.MulmodMiss.Load(),
		MulmodNarrow:        c.MulmodNarrow.Load(),
		MulmodOff:           c.MulmodOff.Load(),
		EcrecoverCalls:      c.EcrecoverCalls.Load(),
		EcrecoverMs:         float64(c.EcrecoverNanos.Load()) / float64(time.Millisecond),
		EcrecoverCacheHit:   c.EcrecoverCacheHit.Load(),
		EcrecoverCacheMiss:  c.EcrecoverCacheMiss.Load(),
		PrefetchTxs:         c.PrefetchTxs.Load(),
		PrefetchInterrupted: c.PrefetchInterrupted.Load(),
		PrefetchReverted:    c.PrefetchReverted.Load(),
		PrefetchFailed:      c.PrefetchFailed.Load(),
	}
}

// shadowRevert is the last top-level call failure seen by this counter set.
type shadowRevert struct {
	ret []byte
	err error
}

// SetLastRevert records a top-level call failure (lab-only, nil-safe). Only
// the sealing EVM's counters are read back, and that EVM runs one tx at a time.
func (c *ShadowCounters) SetLastRevert(ret []byte, err error) {
	if c == nil {
		return
	}

	c.lastRevert.Store(&shadowRevert{ret: append([]byte(nil), ret...), err: err})
}

// TakeLastRevert returns and clears the last recorded failure.
func (c *ShadowCounters) TakeLastRevert() ([]byte, error) {
	if c == nil {
		return nil, nil
	}

	r := c.lastRevert.Swap(nil)
	if r == nil {
		return nil, nil
	}

	return r.ret, r.err
}
