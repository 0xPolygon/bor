package eth

import (
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/miner"
)

// ShadowImportMeasure is the importer's block-owned breakdown (lab-only).
type ShadowImportMeasure struct {
	ValidateBodyMs  float64 `json:"validateBodyMs"`
	ExecMs          float64 `json:"execMs"`          // winner execution
	StateValidateMs float64 `json:"stateValidateMs"` // winner state validation (incl. root hashing)
	RaceMs          float64 `json:"raceMs"`          // exec start to loser drained
	AccountReadsMs  float64 `json:"accountReadsMs"`  // winner statedb (0 for parallel: timers skipped)
	StorageReadsMs  float64 `json:"storageReadsMs"`
	AccountHashesMs float64 `json:"accountHashesMs"`
	StorageHashesMs float64 `json:"storageHashesMs"`

	core.ShadowProcStats
	VM vm.ShadowCountersSnapshot `json:"vm"`
}

func newShadowImportMeasure(st core.ShadowImportStats) *ShadowImportMeasure {
	p := st.Proc

	return &ShadowImportMeasure{
		ValidateBodyMs: ms(st.Validate), ExecMs: ms(p.Exec), StateValidateMs: ms(p.StateValidate), RaceMs: ms(p.Race),
		AccountReadsMs: ms(p.AccountReads), StorageReadsMs: ms(p.StorageReads),
		AccountHashesMs: ms(p.AccountHashes), StorageHashesMs: ms(p.StorageHashes),
		ShadowProcStats: p, VM: st.VM,
	}
}

func pct(hit, miss int64) float64 {
	if hit+miss == 0 {
		return 0
	}

	return float64(hit*1000/(hit+miss)) / 10
}

// The measure log lines are grep targets ("Shadow build measure" /
// "Shadow import measure"); noisy on purpose, lab-only.
func logShadowBuildMeasure(number uint64, m *miner.ShadowBuildMeasure) {
	if m == nil {
		return
	}

	log.Info("Shadow build measure", "number", number,
		"slotHitPct", pct(m.Process.StorageHit, m.Process.StorageMiss), "slotMiss", m.Process.StorageMiss,
		"acctHitPct", pct(m.Process.AccountHit, m.Process.AccountMiss), "acctMiss", m.Process.AccountMiss,
		"storageReadsMs", m.StorageReadsMs, "accountReadsMs", m.AccountReadsMs,
		"readyTxs", m.Apply.ReadyTxs, "notReadyTxs", m.Apply.NotReadyTxs,
		"readySlotMiss", m.Apply.ReadySlotMiss, "notReadySlotMiss", m.Apply.NotReadySlotMiss,
		"readyMs", m.Apply.ReadyMs, "notReadyMs", m.Apply.NotReadyMs,
		"pfTxs", m.PrefetchVM.PrefetchTxs, "pfInterrupted", m.PrefetchVM.PrefetchInterrupted, "pfReverted", m.PrefetchVM.PrefetchReverted,
		"ecrecover", m.SealVM.EcrecoverCalls, "ecrecoverMs", m.SealVM.EcrecoverMs,
		"ecCacheHit", m.SealVM.EcrecoverCacheHit, "ecCacheMiss", m.SealVM.EcrecoverCacheMiss,
		"mulmodHit", m.SealVM.MulmodHit, "mulmodMiss", m.SealVM.MulmodMiss, "mulmodNarrow", m.SealVM.MulmodNarrow, "mulmodOff", m.SealVM.MulmodOff)
}

func logShadowImportMeasure(number uint64, m *ShadowImportMeasure) {
	if m == nil {
		return
	}

	w := m.Serial
	if m.Winner == "parallel" {
		w = m.Parallel
	}

	log.Info("Shadow import measure", "number", number, "winner", m.Winner,
		"execMs", m.ExecMs, "stateValidateMs", m.StateValidateMs, "raceMs", m.RaceMs,
		"slotHitPct", pct(w.StorageHit, w.StorageMiss), "slotMiss", w.StorageMiss,
		"acctHitPct", pct(w.AccountHit, w.AccountMiss), "acctMiss", w.AccountMiss,
		"storageReadsMs", m.StorageReadsMs, "accountReadsMs", m.AccountReadsMs,
		"pfTxs", m.VM.PrefetchTxs, "pfInterrupted", m.VM.PrefetchInterrupted,
		"ecrecover", m.VM.EcrecoverCalls, "ecrecoverMs", m.VM.EcrecoverMs,
		"ecCacheHit", m.VM.EcrecoverCacheHit, "ecCacheMiss", m.VM.EcrecoverCacheMiss,
		"mulmodHit", m.VM.MulmodHit, "mulmodMiss", m.VM.MulmodMiss, "mulmodOff", m.VM.MulmodOff)
}
