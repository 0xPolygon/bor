package miner

import (
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/log"

	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
)

// Lab-only live shadow: per-build measurements of the producer (P). All of it
// is block-owned (this build's readers, counters and environment), so it does
// not mix with P's real-chain imports. Nothing here runs when shadow is off.

// shadowApplyStats splits the builder's applied txs by whether their prefetch
// had finished BEFORE the tx started (worker/txApplyDuration_* classifies
// after the tx ran), with the process-reader misses each group caused.
type shadowApplyStats struct {
	ReadyTxs         int     `json:"readyTxs"`      // prefetch done before apply
	NotReadyTxs      int     `json:"notReadyTxs"`   // prefetch not done (running, queued or never)
	ReadyMs          float64 `json:"readyMs"`       // apply time of ready txs
	NotReadyMs       float64 `json:"notReadyMs"`    // apply time of not-ready txs
	ReadyAcctMiss    int64   `json:"readyAcctMiss"` // process-reader misses during ready txs
	ReadySlotMiss    int64   `json:"readySlotMiss"`
	NotReadyAcctMiss int64   `json:"notReadyAcctMiss"`
	NotReadySlotMiss int64   `json:"notReadySlotMiss"`
	Failed           int     `json:"failed"`                 // applies that returned an error (not included)
	GateDeferred     int     `json:"gateDeferred,omitempty"` // txs the prefetch gate left for a later pass
	NotReadySent     int     `json:"notReadySent"`           // not ready: handed to the prefetcher, not done in time
	NotReadyNever    int     `json:"notReadyNever"`          // not ready: never handed to the prefetcher
	PlanDropped      int64   `json:"planDropped"`            // plan txs dropped, plan channel full
	ForwardDropped   int64   `json:"forwardDropped"`         // builder-phase txs dropped, prefetch channel full
	// Per tx class (synthetic / real Polymarket / other), included txs only.
	Synth  shadowClassStats `json:"synth"`
	RealPM shadowClassStats `json:"realPM"`
	Other  shadowClassStats `json:"other"`
	// Reverted synthetic txs by the first 4 bytes of their revert data.
	SynthRevertSel map[string]int `json:"synthRevertSel,omitempty"`
	// Lab deep stats: why the builder missed its cache (only when switched on).
	Deep shadowDeepStats `json:"deep"`

	revertLogs int

	readyDur    time.Duration
	notReadyDur time.Duration
}

// shadowClassStats is the apply cost of one tx class in one build.
type shadowClassStats struct {
	Txs      int     `json:"txs"`
	Ready    int     `json:"ready"` // prefetch done before apply
	AcctMiss int64   `json:"acctMiss"`
	SlotMiss int64   `json:"slotMiss"`
	Ms       float64 `json:"ms"`
}

// shadowTxProbe is taken right before one commitTransaction.
type shadowTxProbe struct {
	class int
	ready bool
	sent  bool
	start time.Time
	stats state.ReaderStats
	deep  shadowDeepProbe
}

func shadowProbe(env *environment, tx *types.Transaction, class int) shadowTxProbe {
	p := shadowTxProbe{start: time.Now(), class: class}
	if env.prefetchedTxHashes != nil {
		_, p.ready = env.prefetchedTxHashes.Load(tx.Hash())
	}
	if !p.ready && env.prefetchSent != nil {
		_, p.sent = env.prefetchSent.Load(tx.Hash())
	}
	if env.shadowApply != nil {
		p.deep = env.shadowApply.deepProbe(env, tx.Hash())
	}
	if env.processReader != nil {
		p.stats = env.processReader.GetStats()
	}

	return p
}

func (a *shadowApplyStats) record(env *environment, p shadowTxProbe, err error) {
	a.deepRecord(env, p, err)
	if err != nil {
		a.Failed++
		return
	}

	d := time.Since(p.start)

	var acct, slot int64
	if env.processReader != nil {
		now := env.processReader.GetStats()
		acct, slot = now.AccountMiss-p.stats.AccountMiss, now.StorageMiss-p.stats.StorageMiss
	}

	cs := &a.Other
	switch p.class {
	case shadowClassSynth:
		cs = &a.Synth
	case shadowClassRealPM:
		cs = &a.RealPM
	}
	cs.Txs++
	cs.AcctMiss += acct
	cs.SlotMiss += slot
	cs.Ms += ms(d)
	if p.ready {
		cs.Ready++
	}

	if p.ready {
		a.ReadyTxs++
		a.readyDur += d
		a.ReadyAcctMiss += acct
		a.ReadySlotMiss += slot
	} else {
		a.NotReadyTxs++
		if p.sent {
			a.NotReadySent++
		} else {
			a.NotReadyNever++
		}
		a.notReadyDur += d
		a.NotReadyAcctMiss += acct
		a.NotReadySlotMiss += slot
	}
}

// ShadowBuildMeasure is what one shadow build measured beyond wall times.
type ShadowBuildMeasure struct {
	Prefetch        state.ReaderStats   `json:"prefetch"`        // build prefetcher reader
	Process         state.ReaderStats   `json:"process"`         // sealing (builder) reader
	PrefetchInserts state.PrefetchStats `json:"prefetchInserts"` // unique keys the prefetcher inserted
	ProcessAttrib   state.PrefetchStats `json:"processAttrib"`   // builder hits that came from prefetch

	AccountReadsMs float64 `json:"accountReadsMs"` // builder statedb timers
	StorageReadsMs float64 `json:"storageReadsMs"`
	AccountLoaded  int     `json:"accountLoaded"`
	StorageLoaded  int     `json:"storageLoaded"`

	PrefetchedAtCommit int `json:"prefetchedAtCommit"` // block txs in the prefetched set when the build committed
	BuilderPrefetched  int `json:"builderPrefetched"`  // ...of which the builder phase prefetched

	Apply shadowApplyStats `json:"apply"`

	FillIdleMs   float64 `json:"fillIdleMs"`
	FillWindowMs float64 `json:"fillWindowMs"`
	FillSeedMs   float64 `json:"fillSeedMs"`

	SealVM     vm.ShadowCountersSnapshot `json:"sealVM"`     // sealing EVM
	PrefetchVM vm.ShadowCountersSnapshot `json:"prefetchVM"` // build prefetcher EVMs
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

// shadowEnableDeep turns on the builder miss log of one build (lab deep stats).
func shadowEnableDeep(r state.ReaderWithStats) {
	if !state.DeepStats.Load() {
		return
	}

	if d, ok := r.(state.DeepReader); ok {
		d.EnableDeep()
	}
}

// shadowMeasureBuild collects the build's numbers before the task is sent.
func shadowMeasureBuild(env *environment, genParams *generateParams) *ShadowBuildMeasure {
	m := &ShadowBuildMeasure{
		AccountReadsMs: ms(env.state.AccountReads),
		StorageReadsMs: ms(env.state.StorageReads),
		AccountLoaded:  env.state.AccountLoaded,
		StorageLoaded:  env.state.StorageLoaded,
		FillIdleMs:     ms(env.fill.idle),
		FillWindowMs:   ms(env.fill.window),
		FillSeedMs:     ms(env.fill.seed),
	}

	if env.prefetchReader != nil {
		m.Prefetch, m.PrefetchInserts = env.prefetchReader.GetStats(), env.prefetchReader.GetPrefetchStats()
	}

	if env.processReader != nil {
		m.Process, m.ProcessAttrib = env.processReader.GetStats(), env.processReader.GetPrefetchStats()
	}

	if a := env.shadowApply; a != nil {
		m.Apply = *a
		m.Apply.ReadyMs, m.Apply.NotReadyMs = ms(a.readyDur), ms(a.notReadyDur)
		m.Apply.Deep.D2.planFrom(env.deepMaps)
		m.Apply.Deep.finish()
	}

	if genParams != nil {
		m.SealVM = genParams.shadowSeal.Snapshot()
		m.Apply.PlanDropped, m.Apply.ForwardDropped = genParams.planDropped.Load(), genParams.forwardDropped.Load()
		m.PrefetchVM = genParams.shadowPrefetch.Snapshot()

		for _, tx := range env.txs {
			h := tx.Hash()
			if genParams.prefetchedTxHashes != nil {
				if _, ok := genParams.prefetchedTxHashes.Load(h); ok {
					m.PrefetchedAtCommit++
				}
			}

			if genParams.builderPrefetchedTxHashes != nil {
				if _, ok := genParams.builderPrefetchedTxHashes.Load(h); ok {
					m.BuilderPrefetched++
				}
			}
		}
	}

	return m
}

// noteRevert records why a synthetic tx reverted (lab-only). It always clears
// the sealing EVM's last revert so a later tx never reads a stale one.
func (a *shadowApplyStats) noteRevert(env *environment, p shadowTxProbe, tx *types.Transaction, err error) {
	if env.evm == nil {
		return
	}

	ret, verr := env.evm.Config.ShadowCounters.TakeLastRevert()
	if err != nil || p.class != shadowClassSynth || len(env.receipts) == 0 {
		return
	}

	if r := env.receipts[len(env.receipts)-1]; r.TxHash != tx.Hash() || r.Status != types.ReceiptStatusFailed {
		return
	}

	sel := "none"
	if len(ret) >= 4 {
		sel = hexutil.Encode(ret[:4])
	} else if verr != nil {
		sel = verr.Error()
	}

	if a.SynthRevertSel == nil {
		a.SynthRevertSel = map[string]int{}
	}
	a.SynthRevertSel[sel]++

	if a.revertLogs < 5 {
		a.revertLogs++
		data := ret
		if len(data) > 100 {
			data = data[:100]
		}
		log.Info("Shadow synthetic revert", "number", env.header.Number, "tx", tx.Hash(), "to", tx.To(),
			"gasUsed", env.receipts[len(env.receipts)-1].GasUsed, "gas", tx.Gas(), "err", fmt.Sprint(verr), "data", hexutil.Encode(data))
	}
}
