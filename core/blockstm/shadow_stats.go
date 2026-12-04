package blockstm

import (
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Lab-only (live shadow) instrumentation and switches for the V2 executor.
// Both are off by default; production never sets them.

// ShadowStats turns on per-block executor stats (exec CPU, chain waits,
// re-execution conflict keys). Costs two clock reads per execution and a
// validation diagnosis per re-execution.
var ShadowStats atomic.Bool

// ShadowToChain overrides the dependency prediction in computeToPrev:
// 0 = stock, 1 = no same-To chaining (conflict-address chain kept),
// 2 = no prediction chains at all.
var ShadowToChain atomic.Int32

// ShadowConflictKeyer is implemented by tx states that can name the keys
// that made their validation fail ("storage <addr> <slot>", "balance <addr>", ...).
type ShadowConflictKeyer interface {
	ShadowConflictKeys() []string
}

// ShadowConflict is one conflict key and how many re-executions it caused.
type ShadowConflict struct {
	Key string `json:"key"`
	N   int    `json:"n"`
}

// ShadowV2Stats is what one V2 execution measured.
type ShadowV2Stats struct {
	Tasks      int            `json:"tasks"`
	Chained    int            `json:"chained"` // tasks with a predicted predecessor (toPrev >= 0)
	ToChain    int32          `json:"toChain"` // ShadowToChain mode used
	ExecCount  int            `json:"execCount"`
	VFailCount int            `json:"vfailCount"`
	VFailCats  map[string]int `json:"vfailCats"`

	Phase1Ms    float64 `json:"phase1Ms"`
	ExecCPUMs   float64 `json:"execCpuMs"`   // sum of env.Execute wall time over all incarnations
	ChainWaitMs float64 `json:"chainWaitMs"` // sum of time tasks waited for a predicted predecessor
	ValWaitMs   float64 `json:"valWaitMs"`
	ValCheckMs  float64 `json:"valCheckMs"`
	ValReexMs   float64 `json:"valReexMs"`
	SettleMs    float64 `json:"settleMs"`
	Width       float64 `json:"width"` // ExecCPUMs / Phase1Ms: average busy executions

	ConflictKeys int              `json:"conflictKeys"` // distinct keys
	Conflicts    int              `json:"conflicts"`    // key hits (one re-exec can hit several keys)
	Top          []ShadowConflict `json:"top"`          // most frequent keys, up to 20
}

// shadowExec is the per-execution collector (nil when ShadowStats is off).
type shadowExec struct {
	execNanos      atomic.Int64
	chainWaitNanos atomic.Int64

	mu        sync.Mutex
	conflicts map[string]int
}

func newShadowExec() *shadowExec {
	if !ShadowStats.Load() {
		return nil
	}

	return &shadowExec{conflicts: make(map[string]int)}
}

func (s *shadowExec) noteConflicts(st V2TxState) {
	if s == nil || st == nil {
		return
	}
	k, ok := st.(ShadowConflictKeyer)
	if !ok {
		return
	}
	keys := k.ShadowConflictKeys()
	s.mu.Lock()
	for _, key := range keys {
		s.conflicts[key]++
	}
	s.mu.Unlock()
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func (s *shadowExec) result(x *v2ExecCtx, r *V2ExecutionResult) *ShadowV2Stats {
	if s == nil {
		return nil
	}
	out := &ShadowV2Stats{
		Tasks:       x.n,
		ToChain:     ShadowToChain.Load(),
		ExecCount:   r.ExecCount,
		VFailCount:  r.VFailCount,
		VFailCats:   r.VFailCats,
		Phase1Ms:    ms(r.Phase1),
		ExecCPUMs:   ms(time.Duration(s.execNanos.Load())),
		ChainWaitMs: ms(time.Duration(s.chainWaitNanos.Load())),
		ValWaitMs:   ms(r.ValWaitDur),
		ValCheckMs:  ms(r.ValCheckDur),
		ValReexMs:   ms(r.ValReexDur),
		SettleMs:    ms(r.SettleDur),
	}
	for _, p := range x.toPrev {
		if p >= 0 {
			out.Chained++
		}
	}
	if out.Phase1Ms > 0 {
		out.Width = out.ExecCPUMs / out.Phase1Ms
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	all := make([]ShadowConflict, 0, len(s.conflicts))
	for k, n := range s.conflicts {
		all = append(all, ShadowConflict{Key: k, N: n})
		out.Conflicts += n
	}
	out.ConflictKeys = len(all)
	sort.Slice(all, func(i, j int) bool {
		if all[i].N != all[j].N {
			return all[i].N > all[j].N
		}
		return all[i].Key < all[j].Key
	})
	if len(all) > 20 {
		all = all[:20]
	}
	out.Top = all

	return out
}
