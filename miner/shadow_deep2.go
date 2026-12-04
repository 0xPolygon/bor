package miner

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
)

// Lab-only deep stats, part 2: why txs were never sent, where sent txs were
// in the prefetch pipeline, and whether a prefetch run took the same path
// (outcome) as the real apply. Written only when state.DeepStats is on.

// shadowDeepMaps holds one build's per-tx plan and prefetch-run records.
type shadowDeepMaps struct {
	planned sync.Map // tx hash -> unix ns of the first plan that listed it
	cut     sync.Map // tx hash -> unix ns of the first plan that cut it (budget)
	startAt sync.Map // tx hash -> unix ns of the first prefetch run start
	outcome sync.Map // tx hash -> vm.PrefetchOutcome* of the last run

	plans, planCut, planSent    atomic.Int64
	budget, skipGas, sentGas    atomic.Uint64 // summed over plans
	lastBudget, lastSkipGas     atomic.Uint64
	lastSentGas, lastPlanSentTx atomic.Uint64
}

func newShadowDeepMaps() *shadowDeepMaps { return &shadowDeepMaps{} }

// attach wires the prefetch-run records into the prefetch EVM counters.
func (m *shadowDeepMaps) attach(c *vm.ShadowCounters) {
	if m == nil || c == nil || !state.DeepStats.Load() {
		return
	}
	c.TxStart, c.TxOutcome = &m.startAt, &m.outcome
}

// shadowPlanRec records one buildTxPlan run. Nil-safe.
type shadowPlanRec struct {
	m                *shadowDeepMaps
	now              int64
	skipGas, sentGas uint64
	nSent, nCut      int64
}

func (m *shadowDeepMaps) recorder() *shadowPlanRec {
	if m == nil || !state.DeepStats.Load() {
		return nil
	}

	return &shadowPlanRec{m: m, now: time.Now().UnixNano()}
}

func (r *shadowPlanRec) cut(h common.Hash) {
	if r == nil {
		return
	}
	r.m.cut.LoadOrStore(h, r.now)
	r.nCut++
}

func (r *shadowPlanRec) skip(gas uint64) {
	if r != nil {
		r.skipGas += gas
	}
}

func (r *shadowPlanRec) plan(h common.Hash, gas uint64) {
	if r == nil {
		return
	}
	r.m.planned.LoadOrStore(h, r.now)
	r.nSent++
	r.sentGas += gas
}

func (r *shadowPlanRec) finish(budget uint64) {
	if r == nil {
		return
	}
	m := r.m
	m.plans.Add(1)
	m.planCut.Add(r.nCut)
	m.planSent.Add(r.nSent)
	m.budget.Add(budget)
	m.skipGas.Add(r.skipGas)
	m.sentGas.Add(r.sentGas)
	m.lastBudget.Store(budget)
	m.lastSkipGas.Store(r.skipGas)
	m.lastSentGas.Store(r.sentGas)
	m.lastPlanSentTx.Store(uint64(r.nSent))
}

// shadowDeep2Probe is the per-tx state taken before apply.
type shadowDeep2Probe struct {
	planAt, cutAt, startAt int64
	outcome                uint8
}

func (m *shadowDeepMaps) probe(h common.Hash) shadowDeep2Probe {
	if m == nil {
		return shadowDeep2Probe{}
	}
	p := shadowDeep2Probe{planAt: loadNanos(&m.planned, h), cutAt: loadNanos(&m.cut, h), startAt: loadNanos(&m.startAt, h)}
	if v, ok := m.outcome.Load(h); ok {
		p.outcome, _ = v.(uint8)
	}

	return p
}

// shadowDeep2Stats is the part-2 block of shadowDeepStats.
type shadowDeep2Stats struct {
	// Why (a) never sent:
	NeverPlanned shadowDeepClass `json:"neverPlanned"` // listed by a plan, not relayed to the prefetcher before apply
	NeverCut     shadowDeepClass `json:"neverCut"`     // cut by the plan gas budget, never listed
	NeverUnseen  shadowDeepClass `json:"neverUnseen"`  // in no plan (account dropped after a cut, resolve failure, ...)
	PlanAgeP50   float64         `json:"planAgeP50"`   // never-sent planned txs: apply start - first plan, ms
	PlanAgeP90   float64         `json:"planAgeP90"`

	// Where (b) sent-not-done txs were:
	SentQueued  shadowDeepClass `json:"sentQueued"`  // no run started (queued, or skipped after an abort)
	SentRunning shadowDeepClass `json:"sentRunning"` // run started, not finished
	SentFailed  shadowDeepClass `json:"sentFailed"`  // run failed (consensus error): never marked done

	// Prefetch pipeline, all txs with the times known, ms:
	QueueP50 float64 `json:"queueP50"` // run start - first send
	QueueP90 float64 `json:"queueP90"`
	RunP50   float64 `json:"runP50"` // done - run start
	RunP90   float64 `json:"runP90"`

	// Ready txs by prefetch-run outcome vs real apply outcome (prefetch twice target):
	ReadySame   shadowDeepClass `json:"readySame"`   // same outcome
	ReadyRevOK  shadowDeepClass `json:"readyRevOK"`  // prefetch reverted / interrupted, apply succeeded
	ReadyOKRev  shadowDeepClass `json:"readyOKRev"`  // prefetch succeeded, apply reverted
	ReadyNoInfo shadowDeepClass `json:"readyNoInfo"` // no outcome recorded

	// Plan accounting (all buildTxPlan runs of this build):
	Plans       int64   `json:"plans"`
	PlanSentTx  int64   `json:"planSentTx"`
	PlanCutTx   int64   `json:"planCutTx"`
	BudgetMgas  float64 `json:"budgetMgas"`  // sum of plan budgets
	SkipMgas    float64 `json:"skipMgas"`    // budget spent on already-prefetched txs
	SentMgas    float64 `json:"sentMgas"`    // budget spent on listed txs
	LastBudgetM float64 `json:"lastBudgetM"` // last plan of the build
	LastSkipM   float64 `json:"lastSkipM"`
	LastSentM   float64 `json:"lastSentM"`
	LastSentTx  uint64  `json:"lastSentTx"`

	planAge, queue, run []float64
}

func mgas(g uint64) float64 { return float64(g) / 1e6 }

// planFrom copies the plan accounting of the build.
func (d *shadowDeep2Stats) planFrom(m *shadowDeepMaps) {
	if m == nil {
		return
	}
	d.Plans, d.PlanSentTx, d.PlanCutTx = m.plans.Load(), m.planSent.Load(), m.planCut.Load()
	d.BudgetMgas, d.SkipMgas, d.SentMgas = mgas(m.budget.Load()), mgas(m.skipGas.Load()), mgas(m.sentGas.Load())
	d.LastBudgetM, d.LastSkipM, d.LastSentM = mgas(m.lastBudget.Load()), mgas(m.lastSkipGas.Load()), mgas(m.lastSentGas.Load())
	d.LastSentTx = m.lastPlanSentTx.Load()
}

func (d *shadowDeep2Stats) finish() {
	d.PlanAgeP50, d.PlanAgeP90 = pct(d.planAge, .5), pct(d.planAge, .9)
	d.QueueP50, d.QueueP90 = pct(d.queue, .5), pct(d.queue, .9)
	d.RunP50, d.RunP90 = pct(d.run, .5), pct(d.run, .9)
}

// appliedOK reports whether the tx just applied made it into the block
// with a successful receipt.
func appliedOK(env *environment, err error) bool {
	if err != nil || len(env.receipts) == 0 {
		return false
	}

	return env.receipts[len(env.receipts)-1].Status == types.ReceiptStatusSuccessful
}

// sub picks the part-2 class of one tx and records its pipeline times.
// cls is the part-1 class already chosen for the tx.
func (d *shadowDeep2Stats) sub(p shadowTxProbe, applyOK bool) *shadowDeepClass {
	q, start := p.deep.d2, p.start.UnixNano()
	if p.deep.sentAt > 0 && q.startAt > 0 {
		d.queue = append(d.queue, ms(time.Duration(q.startAt-p.deep.sentAt)))
	}
	if q.startAt > 0 && p.deep.doneAt > 0 {
		d.run = append(d.run, ms(time.Duration(p.deep.doneAt-q.startAt)))
	}

	switch {
	case !p.ready && !p.sent:
		switch {
		case q.planAt > 0:
			d.planAge = append(d.planAge, ms(time.Duration(start-q.planAt)))
			return &d.NeverPlanned
		case q.cutAt > 0:
			return &d.NeverCut
		default:
			return &d.NeverUnseen
		}
	case !p.ready:
		switch {
		case q.outcome == vm.PrefetchOutcomeFailed:
			return &d.SentFailed
		case q.startAt > 0:
			return &d.SentRunning
		default:
			return &d.SentQueued
		}
	default:
		pfOK := q.outcome == vm.PrefetchOutcomeOK
		switch {
		case q.outcome == 0:
			return &d.ReadyNoInfo
		case pfOK == applyOK:
			return &d.ReadySame
		case applyOK:
			return &d.ReadyRevOK
		default:
			return &d.ReadyOKRev
		}
	}
}
