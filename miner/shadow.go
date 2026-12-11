package miner

// LAB-ONLY: live-shadow load test (agent-zero investigations/polymarket-shadowfork).
//
// A non-validator node that follows mainnet already runs the full block build
// on every head and stops at Seal (unauthorized signer). With a ShadowSource
// attached, the build also includes synthetic transactions from the load
// generator, the build state gets a deterministic overlay (operator balance and
// roles), the header gas limit can be overridden, and the finished
// (unsigned) block is handed to a sender instead of being dropped.
//
// Synthetic transactions never enter the txpool, so they are never gossiped.
// Each operator key has nonce 0 on the real chain (shadow blocks are never
// kept), so each operator contributes at most one nonce-0 transaction per
// shadow block and every pre-signed transaction stays valid in any block.

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
	"github.com/holiman/uint256"
)

var (
	shadowDroppedRealMeter   = metrics.NewRegisteredMeter("shadow/txs/dropped_real", nil)
	shadowSynthRevertedMeter = metrics.NewRegisteredMeter("shadow/txs/synthetic_reverted", nil)
	shadowSubmittedMeter     = metrics.NewRegisteredMeter("shadow/txs/submitted", nil)
	shadowRejectedMeter      = metrics.NewRegisteredMeter("shadow/txs/rejected", nil)
	shadowIncludedMeter      = metrics.NewRegisteredMeter("shadow/txs/included", nil)
	shadowExpiredMeter       = metrics.NewRegisteredMeter("shadow/txs/expired", nil)
	shadowQueuedGauge        = metrics.NewRegisteredGauge("shadow/txs/queued", nil)
	shadowBlocksMeter        = metrics.NewRegisteredMeter("shadow/blocks/built", nil)
	shadowNewHeadCutMeter    = metrics.NewRegisteredMeter("shadow/blocks/newhead_cut", nil)
	shadowHandoffDropMeter   = metrics.NewRegisteredMeter("shadow/blocks/handoff_dropped", nil)
	shadowReplacedMeter      = metrics.NewRegisteredMeter("shadow/blocks/replaced", nil)
	shadowStaleMeter         = metrics.NewRegisteredMeter("shadow/blocks/stale", nil)
	shadowLateMeter          = metrics.NewRegisteredMeter("shadow/blocks/late", nil)
	shadowBlockGasHist       = metrics.NewRegisteredHistogram("shadow/block/gas", nil, metrics.NewExpDecaySample(1028, 0.015))
	shadowBlockBytesHist     = metrics.NewRegisteredHistogram("shadow/block/rlp_bytes", nil, metrics.NewExpDecaySample(1028, 0.015))
	shadowWitnessBytesHist   = metrics.NewRegisteredHistogram("shadow/block/witness_bytes", nil, metrics.NewExpDecaySample(1028, 0.015))
	shadowCommitBytesHist    = metrics.NewRegisteredHistogram("shadow/block/commit_bytes", nil, metrics.NewExpDecaySample(1028, 0.015))
	shadowDryCommitTimer     = metrics.NewRegisteredTimer("shadow/block/dry_commit", nil)
	shadowWitnessEncTimer    = metrics.NewRegisteredTimer("shadow/block/witness_encode", nil)
)

var errShadowNotOperator = errors.New("shadow: sender is not a configured operator")

// ShadowBuild carries one shadow block and its build measurements to the sender.
type ShadowBuild struct {
	Block    *types.Block
	Receipts []*types.Receipt

	BuildStart           time.Time
	BuildDoneAt          time.Time     // when the worker handed the task to the shadow source
	Deadline             time.Time     // header actual time: when a real producer seals
	Slack                time.Duration // Deadline - BuildDoneAt (negative = the build missed the deadline)
	Replaced             int           // earlier builds of this height that this one replaced
	ReleasedEarly        bool          // released before the deadline: the real block of this height (or a higher build) arrived
	HandoffAt            time.Time     // release time (deadline, or earlier/later as above)
	ProductionElapsed    time.Duration
	IntermediateRootTime time.Duration
	FinalizeElapsed      time.Duration
	FillActive           time.Duration
	FillPending          time.Duration
	FillPasses           int
	NewHeadCut           bool
	SyntheticReverted    int                 // synthetic txs included with receipt status 0
	SyntheticGas         uint64              // gas used by included synthetic txs
	Measure              *ShadowBuildMeasure // block-owned reader/prefetch/VM numbers (nil if not collected)

	SyntheticIncluded int
	BlockRLPBytes     int
	WitnessBytes      int
	WitnessEncode     time.Duration
	Commit            state.DryCommitStats
	DryCommitTime     time.Duration
}

// ShadowSource holds the live-shadow configuration and the synthetic tx queue.
type ShadowSource struct {
	overlay       *state.ShadowOverlay
	table         *vm.ShadowEcrecoverTable
	gasLimit      uint64        // 0 = keep the normal header gas limit
	fillPoll      time.Duration // >0: refill until announce like a sequencing BP
	mulmodMemoOff bool          // A/B: MULMOD without the reciprocal memo
	maxAge        time.Duration
	signer        types.Signer

	operators  map[common.Address]struct{}
	pm         map[common.Address]struct{}
	dropRealPM bool

	mu     sync.Mutex
	queues map[common.Address][]shadowQueued

	handoff chan shadowJob
	send    func(*ShadowBuild)

	// onSubmit, when set, sees every accepted synthetic tx (outside mu): the
	// heavy-tx warmer subscribes here because synthetic txs skip the pool.
	onSubmit func([]*types.Transaction)

	// Deadline gate: one shadow block per height, released at the time a
	// real producer would seal it (header actual time).
	gateMu       sync.Mutex
	gated        *shadowJob
	gateTimer    *time.Timer
	lastReleased uint64 // highest height already handed off; later builds of it are dropped
	lastHead     uint64 // highest real head seen; a build at or below it goes out at once
}

type shadowQueued struct {
	tx    *types.Transaction
	added time.Time
}

// ShadowConfig configures a ShadowSource.
type ShadowConfig struct {
	Overlay       *state.ShadowOverlay
	Table         *vm.ShadowEcrecoverTable
	GasLimit      uint64
	FillPoll      time.Duration    // >0: refill from the txpool every FillPoll until announce (active-BP style)
	MulmodMemoOff bool             // A/B: MULMOD without the reciprocal memo
	PMExchanges   []common.Address // Polymarket exchange addresses (tx classification)
	DropRealPM    bool             // leave real txs to PMExchanges out of shadow blocks (exact load multiplier)
	MaxAge        time.Duration    // synthetic txs older than this are dropped (0 = 2 minutes)
	Signer        types.Signer
	Operators     []common.Address
	Send          func(*ShadowBuild) // called from one background goroutine, in build order
}

// NewShadowSource builds a source and starts its hand-off goroutine.
func NewShadowSource(cfg ShadowConfig) *ShadowSource {
	s := &ShadowSource{
		overlay:       cfg.Overlay,
		table:         cfg.Table,
		gasLimit:      cfg.GasLimit,
		fillPoll:      cfg.FillPoll,
		mulmodMemoOff: cfg.MulmodMemoOff,
		pm:            make(map[common.Address]struct{}, len(cfg.PMExchanges)),
		dropRealPM:    cfg.DropRealPM,
		maxAge:        cfg.MaxAge,
		signer:        cfg.Signer,
		operators:     make(map[common.Address]struct{}, len(cfg.Operators)),
		queues:        make(map[common.Address][]shadowQueued),
		handoff:       make(chan shadowJob, 16),
		send:          cfg.Send,
	}
	if s.maxAge == 0 {
		s.maxAge = 2 * time.Minute
	}

	for _, op := range cfg.Operators {
		s.operators[op] = struct{}{}
	}

	for _, a := range cfg.PMExchanges {
		s.pm[a] = struct{}{}
	}

	go s.handoffLoop()

	return s
}

// Table returns the ecrecover remap table (shared with the RPC that registers digests).
func (s *ShadowSource) Table() *vm.ShadowEcrecoverTable { return s.table }

// Submit queues pre-signed synthetic transactions. Each must be a nonce-0
// transaction from a configured operator. Sender recovery happens here, like
// txpool admission, so the build path finds the sender already cached.
func (s *ShadowSource) Submit(txs []*types.Transaction) (accepted int, errs []error) {
	now := time.Now()

	var ok []*types.Transaction
	defer func() {
		if s.onSubmit != nil && len(ok) > 0 {
			s.onSubmit(ok)
		}
	}()

	s.mu.Lock()
	defer s.mu.Unlock()

	for _, tx := range txs {
		from, err := types.Sender(s.signer, tx)
		if err == nil {
			if _, ok := s.operators[from]; !ok {
				err = errShadowNotOperator
			} else if tx.Nonce() != 0 {
				err = errors.New("shadow: synthetic txs must use nonce 0")
			}
		}

		if err != nil {
			shadowRejectedMeter.Mark(1)

			errs = append(errs, err)

			continue
		}

		s.queues[from] = append(s.queues[from], shadowQueued{tx: tx, added: now})
		ok = append(ok, tx)
		accepted++
	}

	shadowSubmittedMeter.Mark(int64(accepted))
	shadowQueuedGauge.Update(int64(s.queuedLocked()))

	return accepted, errs
}

// has reports whether hash is a queued synthetic tx. Nil-safe.
func (s *ShadowSource) has(hash common.Hash) bool {
	if s == nil {
		return false
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	for _, q := range s.queues {
		for _, e := range q {
			if e.tx.Hash() == hash {
				return true
			}
		}
	}

	return false
}

func (s *ShadowSource) queuedLocked() int {
	n := 0
	for _, q := range s.queues {
		n += len(q)
	}

	return n
}

var (
	dropSendersOnce sync.Once
	dropSenders     map[common.Address]struct{}
)

// shadowDropSenders reads SHADOW_DROP_SENDERS (comma-separated addresses) once.
// Lab only: real pool senders whose stuck txs the real BPs never include but
// that would still sort first in every shadow block.
func shadowDropSenders() map[common.Address]struct{} {
	dropSendersOnce.Do(func() {
		dropSenders = make(map[common.Address]struct{})
		for _, a := range strings.Split(os.Getenv("SHADOW_DROP_SENDERS"), ",") {
			if a = strings.TrimSpace(a); common.IsHexAddress(a) {
				dropSenders[common.HexToAddress(a)] = struct{}{}
			}
		}
		if len(dropSenders) > 0 {
			log.Warn("Shadow drops real pool senders", "count", len(dropSenders))
		}
	})

	return dropSenders
}

// mergePending adds the head synthetic tx of every operator queue to a pending
// map built from the txpool. Operators never appear in the real pool.
func (s *ShadowSource) mergePending(pending map[common.Address][]*txpool.LazyTransaction, baseFee *uint256.Int) {
	if s == nil || pending == nil {
		return
	}

	for from := range shadowDropSenders() {
		delete(pending, from)
	}

	if s.dropRealPM && len(s.pm) > 0 {
		dropped := 0
		for from, txs := range pending {
			if len(txs) == 0 {
				continue
			}
			if tx := txs[0].Resolve(); tx != nil && tx.To() != nil {
				if _, ok := s.pm[*tx.To()]; ok {
					delete(pending, from)
					dropped += len(txs)
				}
			}
		}
		if dropped > 0 {
			shadowDroppedRealMeter.Mark(int64(dropped))
		}
	}

	cutoff := time.Now().Add(-s.maxAge)

	s.mu.Lock()
	defer s.mu.Unlock()

	for op, q := range s.queues {
		expired := 0
		for len(q) > 0 && q[0].added.Before(cutoff) {
			q = q[1:]
			expired++
		}

		if expired > 0 {
			shadowExpiredMeter.Mark(int64(expired))
		}

		if len(q) == 0 {
			delete(s.queues, op)
			continue
		}

		s.queues[op] = q

		tx := q[0].tx
		if baseFee != nil && tx.GasFeeCap().Cmp(baseFee.ToBig()) < 0 {
			continue
		}

		pending[op] = []*txpool.LazyTransaction{{
			Hash:      tx.Hash(),
			Tx:        tx,
			Time:      q[0].added,
			GasFeeCap: uint256.MustFromBig(tx.GasFeeCap()),
			GasTipCap: uint256.MustFromBig(tx.GasTipCap()),
			Gas:       tx.Gas(),
		}}
	}
}

// consume removes the synthetic txs included in a handed-off shadow block.
func (s *ShadowSource) consume(block *types.Block) int {
	included := 0

	s.mu.Lock()
	defer s.mu.Unlock()

	for _, tx := range block.Transactions() {
		from, err := types.Sender(s.signer, tx)
		if err != nil {
			continue
		}

		q, ok := s.queues[from]
		if !ok || len(q) == 0 || q[0].tx.Hash() != tx.Hash() {
			continue
		}

		log.Info("Shadow synthetic included", "number", block.Number(), "hash", tx.Hash(),
			"waitMs", time.Since(q[0].added).Milliseconds())

		if len(q) == 1 {
			delete(s.queues, from)
		} else {
			s.queues[from] = q[1:]
		}

		included++
	}

	shadowIncludedMeter.Mark(int64(included))
	shadowQueuedGauge.Update(int64(s.queuedLocked()))

	return included
}

// applyOverlay writes the overlay into a build state.
func (s *ShadowSource) applyOverlay(st *state.StateDB) {
	if s != nil {
		s.overlay.Apply(st)
	}
}

// applyOverlayPrefetch writes the overlay into a prefetch-only state
// (FlatDiff form when state.ShadowOverlayFlat is on).
func (s *ShadowSource) applyOverlayPrefetch(st *state.StateDB) {
	if s != nil {
		s.overlay.ApplyPrefetch(st)
	}
}

// headerGasLimit returns the gas limit for a shadow header.
func (s *ShadowSource) headerGasLimit(normal uint64) uint64 {
	if s == nil || s.gasLimit == 0 {
		return normal
	}

	return s.gasLimit
}

// shadowJob is one handed-off shadow task. state is the task's private state
// copy (worker.commit copies env before FinalizeAndAssemble), so the hand-off
// goroutine may read its witness and then dry-commit it.
type shadowJob struct {
	b     *ShadowBuild
	state *state.StateDB
}

// onTask is the worker's skipSealHook in shadow mode. It only queues the task:
// all measurements run on the hand-off goroutine, so the task loop is not slowed.
func (s *ShadowSource) onTask(t *task, newHeadCut bool) bool {
	// The empty pre-seal block (committed before filling, no fill passes) is
	// not a sample. A block that ran the fill and still ended with 0 txs is
	// kept: that is the empty-block case (a heavy tx ate the whole window).
	if len(t.block.Transactions()) == 0 && len(t.fill.passes) == 0 {
		return true
	}

	now := time.Now()
	deadline := t.block.Header().GetActualTime()
	b := &ShadowBuild{
		Block:                t.block,
		Receipts:             t.receipts,
		BuildStart:           t.createdAt.Add(-t.productionElapsed),
		BuildDoneAt:          now,
		Deadline:             deadline,
		Slack:                deadline.Sub(now),
		ProductionElapsed:    t.productionElapsed,
		IntermediateRootTime: t.intermediateRootTime,
		FinalizeElapsed:      t.finalizeElapsed,
		FillActive:           t.fill.active,
		FillPending:          t.fill.pending,
		FillPasses:           len(t.fill.passes),
		NewHeadCut:           newHeadCut,
		Measure:              t.shadowMeasure,
	}

	s.gate(shadowJob{b: b, state: t.state})

	return true // never seal or keep a shadow task
}

// gate keeps the newest build of the current height and releases it at its
// deadline, like a real producer that seals once at header time. A build for
// a higher height releases the waiting one at once (the real next block is
// in); builds for lower heights are stale and dropped.
func (s *ShadowSource) gate(job shadowJob) {
	s.gateMu.Lock()
	defer s.gateMu.Unlock()

	n := job.b.Block.NumberU64()

	// This height already went out (a recommit build that finished late).
	if n <= s.lastReleased {
		shadowStaleMeter.Mark(1)
		return
	}

	if g := s.gated; g != nil {
		switch gn := g.b.Block.NumberU64(); {
		case n < gn:
			shadowStaleMeter.Mark(1)
			return
		case n == gn:
			// Same height rebuilt (recommit): keep the newer build and the timer.
			job.b.Replaced = g.b.Replaced + 1
			shadowReplacedMeter.Mark(1)
			s.gated = &job

			return
		default:
			g.b.ReleasedEarly = true
			s.releaseLocked()
		}
	}

	s.gated = &job

	// The real block of this height is already in (the build was cut by the
	// new head, or was slow): the real producer has broadcast, so go now.
	if n <= s.lastHead {
		job.b.ReleasedEarly = time.Now().Before(job.b.Deadline)
		s.releaseLocked()

		return
	}

	delay := time.Until(job.b.Deadline)
	if delay <= 0 {
		shadowLateMeter.Mark(1)
		s.releaseLocked()

		return
	}

	s.gateTimer = time.AfterFunc(delay, func() {
		s.gateMu.Lock()
		defer s.gateMu.Unlock()

		if s.gated != nil && s.gated.b.Block.NumberU64() == n {
			s.releaseLocked()
		}
	})
}

// onNewHead releases a waiting shadow block once the real block of the same
// (or a higher) height is in: that is when the real producer broadcast it,
// often before the header time (early announce). Nil-safe.
func (s *ShadowSource) onNewHead(number uint64) {
	if s == nil {
		return
	}

	s.gateMu.Lock()
	defer s.gateMu.Unlock()

	if number > s.lastHead {
		s.lastHead = number
	}

	if g := s.gated; g != nil && g.b.Block.NumberU64() <= number {
		g.b.ReleasedEarly = time.Now().Before(g.b.Deadline)
		s.releaseLocked()
	}
}

// releaseLocked sends the gated job to the hand-off goroutine. gateMu held.
func (s *ShadowSource) releaseLocked() {
	if s.gateTimer != nil {
		s.gateTimer.Stop()
		s.gateTimer = nil
	}

	job := s.gated
	s.gated = nil

	if job == nil {
		return
	}

	if n := job.b.Block.NumberU64(); n > s.lastReleased {
		s.lastReleased = n
	}

	job.b.HandoffAt = time.Now()

	select {
	case s.handoff <- *job:
	default:
		shadowHandoffDropMeter.Mark(1)
		log.Warn("Shadow hand-off queue full, dropping shadow block", "number", job.b.Block.NumberU64())
	}
}

func (s *ShadowSource) handoffLoop() {
	for job := range s.handoff {
		b := job.b

		b.SyntheticIncluded = s.consume(b.Block)
		s.syntheticOutcome(b)
		b.BlockRLPBytes = int(b.Block.Size())

		shadowBlocksMeter.Mark(1)
		shadowBlockBytesHist.Update(int64(b.BlockRLPBytes))
		shadowBlockGasHist.Update(int64(b.Block.GasUsed()))

		if b.NewHeadCut {
			shadowNewHeadCutMeter.Mark(1)
		}

		// Witness first: the dry commit resets the state's mutation tracking.
		encodeWitness(b, job.state)
		dryCommit(b, job.state, true)

		if s.send != nil {
			s.send(b)
		}
	}
}

// dryCommit measures write Level 0 on the task's private state, then it is discarded.
func dryCommit(b *ShadowBuild, st *state.StateDB, deleteEmpty bool) {
	start := time.Now()

	stats, err := st.DryCommitStats(b.Block.NumberU64(), deleteEmpty, false)
	if err != nil {
		log.Warn("Shadow dry commit failed", "number", b.Block.NumberU64(), "err", err)
		return
	}

	b.Commit = stats
	b.DryCommitTime = time.Since(start)

	shadowDryCommitTimer.Update(b.DryCommitTime)
	shadowCommitBytesHist.Update(int64(stats.TotalWriteBytes))
}

// encodeWitness measures the witness size and encode time, if the build made one.
func encodeWitness(b *ShadowBuild, st *state.StateDB) {
	w := st.Witness()
	if w == nil {
		return
	}

	start := time.Now()

	var buf bytes.Buffer
	if err := w.EncodeRLP(&buf); err != nil {
		log.Warn("Shadow witness encode failed", "number", b.Block.NumberU64(), "err", err)
		return
	}

	b.WitnessEncode = time.Since(start)
	b.WitnessBytes = buf.Len()

	shadowWitnessEncTimer.Update(b.WitnessEncode)
	shadowWitnessBytesHist.Update(int64(b.WitnessBytes))
}

// SetShadow attaches a live-shadow source (lab-only). Call it before mining
// starts. Every task then goes to the source instead of sealing.
func (m *Miner) SetShadow(s *ShadowSource) {
	m.worker.shadow = s
	m.worker.skipSealHook = func(t *task) bool { return s.onTask(t, t.shadowNewHeadCut) }

	// The heavy-tx warmer must see synthetic txs (they skip the pool), warm
	// them on the overlay state, and run although the shadow worker never
	// reports running (it never seals).
	if hw := m.worker.heavyWarm; hw != nil {
		hw.shadowKnown = s.has
		hw.shadowPrepare = s.applyOverlay
		hw.active = func() bool { return true }
		s.onSubmit = hw.offerAll
	}
}

// SetWarmGate switches the lab warm gate and returns the applied setting.
func (m *Miner) SetWarmGate(on bool, coldBudget, warmBudget, coldAllow, warmAllow time.Duration) (warmGateConfig, bool) {
	if m.worker.warmGate == nil {
		return warmGateConfig{}, false
	}

	return m.worker.warmGate.set(warmGateConfig{On: on, ColdBudget: coldBudget, WarmBudget: warmBudget,
		ColdAllow: coldAllow, WarmAllow: warmAllow}), true
}

// SetDeferNoLimit (lab) switches the #2581 no-limit defer rule; returns the
// applied value and false when the warmer is off.
func (m *Miner) SetDeferNoLimit(on bool) (bool, bool) {
	if m.worker.heavyWarm == nil {
		return false, false
	}
	m.worker.heavyWarm.deferNoLimit.Store(on)

	return on, true
}

// WarmGateStats returns the cumulative warm gate counters.
func (m *Miner) WarmGateStats() (warmGateStats, warmGateConfig) {
	if m.worker.warmGate == nil {
		return warmGateStats{}, warmGateConfig{}
	}

	return m.worker.warmGate.snapshot(), *m.worker.warmGate.cfg.Load()
}

// fillPollInterval is the shadow refill cadence (0 = stock one-shot fill). Nil-safe.
func (s *ShadowSource) fillPollInterval() time.Duration {
	if s == nil {
		return 0
	}

	return s.fillPoll
}

// Tx classes for per-tx measurements.
const (
	shadowClassOther = iota
	shadowClassSynth
	shadowClassRealPM
)

// classify returns the tx class: synthetic (operator sender), real Polymarket
// (to a PM exchange) or other. Nil-safe.
func (s *ShadowSource) classify(tx *types.Transaction, from common.Address) int {
	if s == nil {
		return shadowClassOther
	}
	if _, ok := s.operators[from]; ok {
		return shadowClassSynth
	}
	if to := tx.To(); to != nil {
		if _, ok := s.pm[*to]; ok {
			return shadowClassRealPM
		}
	}

	return shadowClassOther
}

// syntheticOutcome counts reverted synthetic txs and their gas.
func (s *ShadowSource) syntheticOutcome(b *ShadowBuild) {
	txs := b.Block.Transactions()
	if len(b.Receipts) != len(txs) {
		return
	}

	for i, tx := range txs {
		from, err := types.Sender(s.signer, tx)
		if err != nil {
			continue
		}
		if _, ok := s.operators[from]; !ok {
			continue
		}
		b.SyntheticGas += b.Receipts[i].GasUsed
		if b.Receipts[i].Status == types.ReceiptStatusFailed {
			b.SyntheticReverted++
		}
	}
	shadowSynthRevertedMeter.Mark(int64(b.SyntheticReverted))
}
