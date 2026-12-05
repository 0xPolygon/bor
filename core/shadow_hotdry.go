package core

// Lab-only "hot-dry" upper bound for import parallelism (live shadow).
//
// For a sampled block, after the real V2 import, re-run the block's V2
// execution three more times from a copy of its pre-state and discard the
// results (no settle, nothing committed):
//
//	stock   – real config (same-To chains + conflict-address chains)
//	nochain – no predicted chains (blockstm.ShadowToChain mode 2)
//	skip    – no chains AND reads of the listed hot keys are never validated
//	          (ideal "hot slots never conflict", e.g. perfect delta merging)
//
// The three runs share block, machine and warm caches; their order rotates
// per sampled block. Only one dry set runs at a time; a block sampled while
// one is running is skipped. Results go to a ring buffer read over RPC.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/blockstm"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
)

type shadowHotDryCfg struct {
	every int
	skip  map[blockstm.Key]struct{}
}

var (
	shadowHotDry     atomic.Pointer[shadowHotDryCfg]
	shadowHotDryBusy atomic.Bool
	shadowHotDryN    atomic.Uint64

	shadowHotDryMu  sync.Mutex
	shadowHotDryBuf []ShadowHotDryResult
)

const shadowHotDryCap = 4096

// ShadowHotDryVariant is one dry run of a block.
type ShadowHotDryVariant struct {
	Ms     float64 `json:"ms"`
	Execs  int     `json:"execs"`  // incarnations (1 per tx + re-executions)
	VFails int     `json:"vfails"` // validation failures
	Err    string  `json:"err,omitempty"`
}

// ShadowHotDryResult is one sampled block.
type ShadowHotDryResult struct {
	Block   uint64                         `json:"block"`
	Txs     int                            `json:"txs"`
	GasUsed uint64                         `json:"gasUsed"`
	Order   string                         `json:"order"`
	At      int64                          `json:"at"` // unix ms when the set finished
	Runs    map[string]ShadowHotDryVariant `json:"runs"`
}

// SetShadowHotDry enables (every > 0) or disables (every == 0) the hot-dry
// runs. keys: "0xADDR 0xSLOT" storage keys to skip in the "skip" variant.
func SetShadowHotDry(every int, keys []string) error {
	if every <= 0 {
		shadowHotDry.Store(nil)
		return nil
	}
	skip := make(map[blockstm.Key]struct{}, len(keys))
	for _, k := range keys {
		f := strings.Fields(k)
		if len(f) != 2 || !common.IsHexAddress(f[0]) {
			return errors.New("shadow hot-dry: key must be \"0xADDR 0xSLOT\"")
		}
		skip[blockstm.NewStateKey(common.HexToAddress(f[0]), common.HexToHash(f[1]))] = struct{}{}
	}
	shadowHotDry.Store(&shadowHotDryCfg{every: every, skip: skip})
	return nil
}

// ShadowHotDryResults returns up to the last n results (n <= 0: all).
func ShadowHotDryResults(n int) []ShadowHotDryResult {
	shadowHotDryMu.Lock()
	defer shadowHotDryMu.Unlock()
	if n <= 0 || n > len(shadowHotDryBuf) {
		n = len(shadowHotDryBuf)
	}
	out := make([]ShadowHotDryResult, n)
	copy(out, shadowHotDryBuf[len(shadowHotDryBuf)-n:])
	return out
}

// shadowHotDryPre returns a pre-state copy when this block is sampled, else nil.
func shadowHotDryPre(statedb *state.StateDB) *state.StateDB {
	c := shadowHotDry.Load()
	if c == nil || shadowHotDryBusy.Load() {
		return nil
	}
	if shadowHotDryN.Add(1)%uint64(c.every) != 0 {
		return nil
	}
	pre := statedb.Copy()
	pre.SetWitness(nil)
	return pre
}

// shadowHotDryLaunch runs the three variants in the background.
func (p *V2StateProcessor) shadowHotDryLaunch(block *types.Block, tasks []V2Task, pre *state.StateDB,
	blockCtx vm.BlockContext, cfg vm.Config, config *params.ChainConfig, conflictAddrs map[common.Address]bool) {
	c := shadowHotDry.Load()
	if c == nil || !shadowHotDryBusy.CompareAndSwap(false, true) {
		return
	}
	seq := shadowHotDryN.Load()
	go func() {
		defer shadowHotDryBusy.Store(false)
		names := []string{"stock", "nochain", "skip"}
		rot := int(seq/uint64(c.every)) % 3
		order := append(names[rot:], names[:rot]...)
		res := ShadowHotDryResult{
			Block: block.NumberU64(), Txs: len(tasks), GasUsed: block.GasUsed(),
			Order: strings.Join(order, ","), Runs: make(map[string]ShadowHotDryVariant, 3),
		}
		for _, name := range order {
			res.Runs[name] = p.shadowHotDryOne(name, block, tasks, pre, blockCtx, cfg, config, conflictAddrs, c.skip)
		}
		res.At = time.Now().UnixMilli()
		shadowHotDryMu.Lock()
		shadowHotDryBuf = append(shadowHotDryBuf, res)
		if len(shadowHotDryBuf) > shadowHotDryCap {
			shadowHotDryBuf = shadowHotDryBuf[len(shadowHotDryBuf)-shadowHotDryCap:]
		}
		shadowHotDryMu.Unlock()
	}()
}

func (p *V2StateProcessor) shadowHotDryOne(name string, block *types.Block, tasks []V2Task, pre *state.StateDB,
	blockCtx vm.BlockContext, cfg vm.Config, config *params.ChainConfig,
	conflictAddrs map[common.Address]bool, skip map[blockstm.Key]struct{}) (v ShadowHotDryVariant) {
	defer func() {
		if r := recover(); r != nil {
			v.Err = "panic"
		}
	}()
	base := pre.Copy()
	base.SetWitness(nil)
	base.EnableConcurrentReads()
	env := newV2Env(base, blockstm.NewMVStore(), blockstm.NewMVBalanceStore(), blockCtx, cfg, config, block.GasLimit(), p.numWorkers)
	ca := conflictAddrs
	if name != "stock" {
		ca = nil
	}
	if name == "skip" {
		env.shadowSkip = skip
	}
	itasks := make([]blockstm.V2Task, len(tasks))
	for i := range tasks {
		itasks[i] = &v2Task{index: tasks[i].Index, tx: tasks[i].Tx, msg: tasks[i].Msg}
	}
	// The to-chain override is a package global read once in computeToPrev at
	// executor start. Real imports never overlap a dry run's start (the
	// override is restored before return; dry runs start after the real
	// import of their block finished). Do not combine with the tochain A/B.
	prevMode := blockstm.ShadowToChain.Load()
	if name != "stock" {
		blockstm.ShadowToChain.Store(2)
	}
	start := time.Now()
	r := blockstm.ExecuteV2BlockSTM(context.Background(), itasks, env, blockCtx.Coinbase, p.numWorkers, ca, nil)
	v.Ms = float64(time.Since(start).Microseconds()) / 1000
	blockstm.ShadowToChain.Store(prevMode)
	if r != nil {
		v.Execs, v.VFails = r.ExecCount, r.VFailCount
		if r.ValidationPanic != nil {
			v.Err = "validation panic"
		}
	}
	return v
}
