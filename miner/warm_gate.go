package miner

import (
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
	"github.com/holiman/uint256"
)

// Warm gate: "warm first, contain always" (research/cross-block-prefetch/
// warm-gate-position-2026-12-10.md, section 4). Under continuous building:
//
//   - Layer 1 (prevent): a tx whose warm is queued or running is skipped for
//     this pass. Heavy txs are offered to the warmer on arrival; every budget
//     or deadline interrupt re-offers the tx (any gas).
//   - Layer 2 (contain): every tx with gas > 21,000 runs under a per-tx budget,
//     never free. A fresh-warm tx (finished warm after its last interrupt, or
//     prefetched in this build) gets the warm budget; anything else the cold
//     budget. A budget hit reverts only that tx; the builder keeps filling.
//   - Per-block waste allowances Wc (cold attempts) and Ww (heavy fresh-warm
//     attempts), no clamping: a tx whose budget is above what is left of its
//     allowance is skipped for this pass. After a sender's first hit in a
//     block the sender is skipped for the rest of that block.
//
// Not in this version: repeat-offender strikes and queue aging (anti-abuse;
// they do not change the empty-block mechanics this lab run measures).
//
// The gate is off by default; when off the #2581 + budget behavior is used.

var (
	gateSkipQueuedMeter  = metrics.NewRegisteredMeter("worker/warmgate/skip/queued", nil)
	gateSkipRunningMeter = metrics.NewRegisteredMeter("worker/warmgate/skip/running", nil)
	gateSkipAllowMeter   = metrics.NewRegisteredMeter("worker/warmgate/skip/allowance", nil)
	gateSkipSenderMeter  = metrics.NewRegisteredMeter("worker/warmgate/skip/sender", nil)
	gateColdHitMeter     = metrics.NewRegisteredMeter("worker/warmgate/hit/cold", nil)
	gateWarmHitMeter     = metrics.NewRegisteredMeter("worker/warmgate/hit/warm", nil)
	gateDeadlineHitMeter = metrics.NewRegisteredMeter("worker/warmgate/hit/deadline", nil)
)

// warmGateConfig is the runtime gate setting (lab switch).
type warmGateConfig struct {
	On         bool          `json:"on"`
	ColdBudget time.Duration `json:"coldBudget"`
	WarmBudget time.Duration `json:"warmBudget"`
	ColdAllow  time.Duration `json:"coldAllow"` // Wc per block
	WarmAllow  time.Duration `json:"warmAllow"` // Ww per block
}

// warmGateStats are cumulative counters for the lab RPC.
type warmGateStats struct {
	SkipQueued   uint64 `json:"skipQueued"`
	SkipRunning  uint64 `json:"skipRunning"`
	SkipAllow    uint64 `json:"skipAllowance"`
	SkipSender   uint64 `json:"skipSender"`
	ColdRuns     uint64 `json:"coldRuns"`
	WarmRuns     uint64 `json:"warmRuns"`
	ColdHits     uint64 `json:"coldHits"`
	WarmHits     uint64 `json:"warmHits"`
	DeadlineHits uint64 `json:"deadlineHits"`
	ColdWasteMs  uint64 `json:"coldWasteMs"`
	WarmWasteMs  uint64 `json:"warmWasteMs"`
}

// warmGate holds the switch, the per-tx interrupt memory and the per-block
// allowances. A nil *warmGate is valid and off.
type warmGate struct {
	cfg atomic.Pointer[warmGateConfig]

	mu      sync.Mutex
	lastHit map[common.Hash]time.Time // last budget/deadline interrupt (revokes fresh-warm)
	blocks  map[uint64]*gateBlock     // per height: shared by refresh passes and rebuilds
	stats   warmGateStats
}

// gateBlock is the per-height allowance state.
type gateBlock struct {
	coldLeft time.Duration
	warmLeft time.Duration
	hitFrom  map[common.Address]struct{}
}

// gateKind says which budget a tx runs under.
type gateKind int

const (
	gateNone gateKind = iota // not gated (gate off, or a plain transfer)
	gateCold
	gateWarm      // fresh-warm heavy: charged to Ww
	gateWarmLight // fresh-warm light: warm budget, not charged to Ww
)

func newWarmGate() *warmGate {
	g := &warmGate{
		lastHit: make(map[common.Hash]time.Time),
		blocks:  make(map[uint64]*gateBlock),
	}
	g.cfg.Store(&warmGateConfig{})

	return g
}

// set switches the gate. Zero durations keep the lab defaults.
func (g *warmGate) set(c warmGateConfig) warmGateConfig {
	if c.ColdBudget <= 0 {
		c.ColdBudget = 100 * time.Millisecond
	}
	if c.WarmBudget <= 0 {
		c.WarmBudget = 300 * time.Millisecond
	}
	if c.ColdAllow <= 0 {
		c.ColdAllow = 300 * time.Millisecond
	}
	if c.WarmAllow <= 0 {
		c.WarmAllow = 300 * time.Millisecond
	}
	g.cfg.Store(&c)

	g.mu.Lock()
	g.blocks = make(map[uint64]*gateBlock)
	g.mu.Unlock()

	log.Warn("Warm gate switch", "on", c.On, "coldBudget", c.ColdBudget, "warmBudget", c.WarmBudget,
		"coldAllow", c.ColdAllow, "warmAllow", c.WarmAllow)

	return c
}

func (g *warmGate) on() bool {
	return g != nil && g.cfg.Load().On
}

func (g *warmGate) snapshot() warmGateStats {
	g.mu.Lock()
	defer g.mu.Unlock()

	return g.stats
}

// block returns the allowance state of height number. Caller holds mu.
func (g *warmGate) blockLocked(number uint64) *gateBlock {
	b, ok := g.blocks[number]
	if !ok {
		c := g.cfg.Load()
		b = &gateBlock{coldLeft: c.ColdAllow, warmLeft: c.WarmAllow, hitFrom: make(map[common.Address]struct{})}
		g.blocks[number] = b
		for n := range g.blocks {
			if n+16 < number {
				delete(g.blocks, n)
			}
		}
	}

	return b
}

// decide is the gate for one tx in one pass. It returns the budget to run tx
// with and the kind, or skip = true to leave it for a later pass/block.
func (g *warmGate) decide(hw *heavyWarmer, number uint64, tx *types.Transaction, from common.Address, prefetched bool) (time.Duration, gateKind, bool) {
	c := g.cfg.Load()
	hash := tx.Hash()

	// Layer 1: never start a tx whose warm is queued or running.
	if queued, running := hw.warmPending(hash); queued || running {
		g.mu.Lock()
		if queued {
			g.stats.SkipQueued++
			gateSkipQueuedMeter.Mark(1)
		} else {
			g.stats.SkipRunning++
			gateSkipRunningMeter.Mark(1)
		}
		g.mu.Unlock()

		return 0, gateNone, true
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	b := g.blockLocked(number)
	if _, hit := b.hitFrom[from]; hit {
		g.stats.SkipSender++
		gateSkipSenderMeter.Mark(1)

		return 0, gateNone, true
	}

	// Fresh-warm: a finished warm after the last interrupt of this tx. A
	// prefetch run in this build counts only if the tx was never interrupted
	// (the prefetch set carries no time to compare with the interrupt).
	last, hit := g.lastHit[hash]
	at, done := hw.warmDoneAt(hash)
	fresh := (done && (!hit || at.After(last))) || (prefetched && !hit)

	switch {
	case fresh && tx.Gas() < hw.cfg.gas:
		g.stats.WarmRuns++
		return c.WarmBudget, gateWarmLight, false
	case fresh:
		if c.WarmBudget > b.warmLeft {
			g.stats.SkipAllow++
			gateSkipAllowMeter.Mark(1)

			return 0, gateNone, true
		}
		g.stats.WarmRuns++

		return c.WarmBudget, gateWarm, false
	default:
		if c.ColdBudget > b.coldLeft {
			g.stats.SkipAllow++
			gateSkipAllowMeter.Mark(1)

			return 0, gateNone, true
		}
		g.stats.ColdRuns++

		return c.ColdBudget, gateCold, false
	}
}

// onBudgetHit charges the attempt to its allowance, skips the sender for the
// rest of the block, revokes fresh-warm and re-offers the tx (any gas).
func (g *warmGate) onBudgetHit(hw *heavyWarmer, number uint64, tx *types.Transaction, from common.Address, kind gateKind, ran time.Duration,
	baseFee *big.Int, signer types.Signer, minTip *uint256.Int) {
	g.mu.Lock()
	b := g.blockLocked(number)
	switch kind {
	case gateCold:
		b.coldLeft -= ran
		g.stats.ColdHits++
		g.stats.ColdWasteMs += uint64(ran.Milliseconds())
		gateColdHitMeter.Mark(1)
	case gateWarm, gateWarmLight:
		if kind == gateWarm {
			b.warmLeft -= ran
		}
		g.stats.WarmHits++
		g.stats.WarmWasteMs += uint64(ran.Milliseconds())
		gateWarmHitMeter.Mark(1)
	}
	b.hitFrom[from] = struct{}{}
	g.lastHit[tx.Hash()] = time.Now()
	pruneMemory(g.lastHit)
	g.mu.Unlock()

	log.Info("Warm gate budget hit", "number", number, "hash", tx.Hash(), "kind", kind, "ran", ran)
	hw.reoffer(tx, baseFee, signer, minTip)
}

// onDeadlineHit records a block-deadline interrupt that fired while tx ran:
// it revokes fresh-warm and re-offers the tx. It is not charged to Wc/Ww and
// does not skip the sender (the deadline, not the tx, ended the attempt).
func (g *warmGate) onDeadlineHit(hw *heavyWarmer, number uint64, tx *types.Transaction, ran time.Duration,
	baseFee *big.Int, signer types.Signer, minTip *uint256.Int) {
	g.mu.Lock()
	g.lastHit[tx.Hash()] = time.Now()
	pruneMemory(g.lastHit)
	g.stats.DeadlineHits++
	gateDeadlineHitMeter.Mark(1)
	g.mu.Unlock()

	log.Info("Warm gate deadline hit", "number", number, "hash", tx.Hash(), "ran", ran)
	hw.reoffer(tx, baseFee, signer, minTip)
}

// logGateHitDetail (lab) splits a gate hit's run time into state reads and
// the rest (EVM/CPU), and says how old the tx's last finished warm was.
func (w *worker) logGateHitDetail(what string, env *environment, tx *types.Transaction, kind gateKind, ran, reads time.Duration) {
	warmAge := time.Duration(-1)
	if at, ok := w.heavyWarm.warmDoneAt(tx.Hash()); ok {
		warmAge = time.Since(at)
	}
	q, r := w.heavyWarm.warmPending(tx.Hash())
	log.Info("Warm gate hit detail", "what", what, "number", env.header.Number, "hash", tx.Hash(), "kind", kind,
		"index", env.tcount, "ran", ran, "reads", reads, "other", ran-reads, "warmAge", warmAge, "queued", q, "running", r)
}
