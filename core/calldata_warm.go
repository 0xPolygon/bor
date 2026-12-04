package core

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
)

// Calldata warm-up (experimental, lab only; off unless switched on).
//
// The EVM prefetcher runs a tx to learn which state it reads, which costs a
// full execution (~250-700 us for a Polymarket match). Most storage keys of a
// tx are a function of its calldata: mapping keys are keccak(word . slot),
// order hashes are keccak of order fields, and so on. This warmer learns, per
// (to, selector, calldata length), how each loaded key is computed:
//
//   - learn: trace one successful EVM run (KECCAK256 inputs/outputs, SLOAD
//     keys) and describe every keccak input as segments that are calldata
//     words, the sender, earlier hashes or constants. A loaded key is a hash
//     (+ a small struct offset) or a constant slot.
//   - validate: apply the recipe to a second tx with the same shape and keep
//     only the keys that this second tx really loaded.
//   - warm: for new txs, compute the keys from calldata only (no EVM) and read
//     them, so the later EVM prefetch and the builder find them warm.
//
// Keys that depend on state (an address read from storage) are not learned:
// validation drops them.

const (
	cwMaxKeys     = 4096 // learned shapes
	cwMaxHashIn   = 1024 // longest keccak input traced
	cwMaxStructAt = 8    // struct field offset searched above a hash
	cwWorkers     = 8
	cwQueue       = 8192
)

type cwShape struct {
	to  common.Address
	sel [4]byte
	n   int
}

const (
	cwConst = iota
	cwCalldata
	cwHashRef
	cwFrom
)

type cwSeg struct {
	kind uint8
	off  int // calldata byte offset or hash index
	val  common.Hash
}

type cwHash struct {
	prefix []byte // len(input) % 32 leading bytes, constant
	segs   []cwSeg
}

type cwSlot struct {
	addr common.Address
	hash int // -1: constant slot
	add  uint64
	slot common.Hash
}

type cwRecipe struct {
	hashes []cwHash
	need   []bool
	slots  []cwSlot
	accts  []common.Address
}

type cwKecc struct {
	in  []byte
	out common.Hash
}

type cwLoad struct {
	addr common.Address
	key  common.Hash
}

type cwTrace struct {
	input   []byte
	from    common.Address
	hashes  []cwKecc
	loads   []cwLoad
	pending []byte
	waiting bool
}

type cwEntry struct {
	sample   *cwTrace
	recipe   *cwRecipe
	inflight bool
	recall   float64
}

// CalldataWarmStats is the shadow_calldataWarm answer.
type CalldataWarmStats struct {
	Learn       bool    `json:"learn"`
	Warm        bool    `json:"warm"`
	Shapes      int     `json:"shapes"`
	Ready       int     `json:"ready"`
	AvgRecall   float64 `json:"avgRecallPct"`
	AvgKeys     float64 `json:"avgKeysPerShape"`
	WarmedTxs   int64   `json:"warmedTxs"`
	NoRecipeTxs int64   `json:"noRecipeTxs"`
	Dropped     int64   `json:"droppedTxs"`
	KeysRead    int64   `json:"keysRead"`
	ReadMs      float64 `json:"readMs"`
	DeriveMs    float64 `json:"deriveMs"`
}

type cwJob struct {
	tx     *types.Transaction
	from   common.Address
	reader state.Reader
}

// CalldataWarmer is the process-wide warmer (see CalldataWarm).
type CalldataWarmer struct {
	learn atomic.Bool
	warm  atomic.Bool

	mu     sync.Mutex
	shapes map[cwShape]*cwEntry

	once sync.Once
	jobs chan cwJob

	warmedTxs, noRecipe, dropped, keysRead atomic.Int64
	readNs, deriveNs                       atomic.Int64
}

// CalldataWarm is the lab warmer, switched by shadow_setCalldataWarm.
var CalldataWarm = &CalldataWarmer{shapes: make(map[cwShape]*cwEntry)}

// Enabled reports whether warming is on.
func (w *CalldataWarmer) Enabled() bool { return w.warm.Load() }

// SetMode switches learning and warming.
func (w *CalldataWarmer) SetMode(learn, warm bool) {
	w.learn.Store(learn)
	w.warm.Store(warm)
}

func shapeOf(tx *types.Transaction) (cwShape, bool) {
	to := tx.To()
	data := tx.Data()
	if to == nil || len(data) < 4 {
		return cwShape{}, false
	}
	s := cwShape{to: *to, n: len(data)}
	copy(s.sel[:], data[:4])
	return s, true
}

// startLearn returns a trace to attach to this tx's prefetch run, or nil.
func (w *CalldataWarmer) startLearn(tx *types.Transaction, from common.Address) *cwTrace {
	if !w.learn.Load() {
		return nil
	}
	s, ok := shapeOf(tx)
	if !ok {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	e := w.shapes[s]
	if e == nil {
		if len(w.shapes) >= cwMaxKeys {
			return nil
		}
		e = &cwEntry{}
		w.shapes[s] = e
	}
	if e.recipe != nil || e.inflight {
		return nil
	}
	e.inflight = true
	return &cwTrace{input: common.CopyBytes(tx.Data()), from: from}
}

// finishLearn takes the trace of a finished run. ok=false (error or revert)
// discards it.
func (w *CalldataWarmer) finishLearn(tx *types.Transaction, t *cwTrace, ok bool) {
	s, _ := shapeOf(tx)
	w.mu.Lock()
	defer w.mu.Unlock()
	e := w.shapes[s]
	if e == nil {
		return
	}
	e.inflight = false
	if !ok || len(t.loads) == 0 {
		return
	}
	if e.sample == nil {
		e.sample = t
		return
	}
	r := buildRecipe(e.sample)
	e.recall = r.validate(t)
	e.recipe = r
	e.sample = nil
}

func (t *cwTrace) hooks() *tracing.Hooks {
	return &tracing.Hooks{OnOpcode: t.onOpcode}
}

func (t *cwTrace) onOpcode(_ uint64, op byte, _, _ uint64, scope tracing.OpContext, _ []byte, _ int, _ error) {
	st := scope.StackData()
	if t.waiting {
		// KECCAK256 never calls out: the next opcode runs in the same frame
		// with the hash on top of the stack.
		if len(st) > 0 {
			t.hashes = append(t.hashes, cwKecc{in: t.pending, out: st[len(st)-1].Bytes32()})
		}
		t.waiting = false
	}
	switch op {
	case 0x20: // KECCAK256
		if len(st) < 2 {
			return
		}
		off, size := st[len(st)-1], st[len(st)-2]
		if !off.IsUint64() || !size.IsUint64() || size.Uint64() > cwMaxHashIn || off.Uint64() > 1<<24 {
			return
		}
		o, n := off.Uint64(), size.Uint64()
		in := make([]byte, n) // memory beyond its current size reads as zero
		if mem := scope.MemoryData(); o < uint64(len(mem)) {
			copy(in, mem[o:])
		}
		t.pending, t.waiting = in, true
	case 0x54: // SLOAD
		if len(st) > 0 {
			t.loads = append(t.loads, cwLoad{addr: scope.Address(), key: st[len(st)-1].Bytes32()})
		}
	}
}

func padAddr(a common.Address) common.Hash { return common.BytesToHash(a.Bytes()) }

func buildRecipe(t *cwTrace) *cwRecipe {
	// First byte offset at which each calldata word appears (zero words skipped).
	cd := make(map[common.Hash]int)
	for off := len(t.input) - 32; off >= 4; off-- {
		w := common.BytesToHash(t.input[off : off+32])
		if w != (common.Hash{}) {
			cd[w] = off
		}
	}
	from := padAddr(t.from)

	r := &cwRecipe{}
	idx := make(map[common.Hash]int)
	for _, h := range t.hashes {
		if _, dup := idx[h.out]; dup {
			continue
		}
		p := len(h.in) % 32
		d := cwHash{prefix: common.CopyBytes(h.in[:p])}
		for o := p; o < len(h.in); o += 32 {
			w := common.BytesToHash(h.in[o : o+32])
			if i, ok := idx[w]; ok {
				d.segs = append(d.segs, cwSeg{kind: cwHashRef, off: i})
			} else if w == from {
				d.segs = append(d.segs, cwSeg{kind: cwFrom})
			} else if c, ok := cd[w]; ok {
				d.segs = append(d.segs, cwSeg{kind: cwCalldata, off: c})
			} else {
				d.segs = append(d.segs, cwSeg{kind: cwConst, val: w})
			}
		}
		r.hashes = append(r.hashes, d)
		idx[h.out] = len(r.hashes) - 1
	}

	seen := make(map[cwSlot]bool)
	accts := make(map[common.Address]bool)
	for _, l := range t.loads {
		accts[l.addr] = true
		s := cwSlot{addr: l.addr, hash: -1, slot: l.key}
		k := new(uint256.Int).SetBytes32(l.key[:])
		for add := uint64(0); add <= cwMaxStructAt; add++ {
			base := new(uint256.Int).SubUint64(k, add)
			if i, ok := idx[base.Bytes32()]; ok {
				s = cwSlot{addr: l.addr, hash: i, add: add}
				break
			}
		}
		if !seen[s] {
			seen[s] = true
			r.slots = append(r.slots, s)
		}
	}
	for a := range accts {
		r.accts = append(r.accts, a)
	}
	r.markNeed()
	return r
}

func (r *cwRecipe) markNeed() {
	r.need = make([]bool, len(r.hashes))
	var mark func(i int)
	mark = func(i int) {
		if r.need[i] {
			return
		}
		r.need[i] = true
		for _, s := range r.hashes[i].segs {
			if s.kind == cwHashRef {
				mark(s.off)
			}
		}
	}
	for _, s := range r.slots {
		if s.hash >= 0 {
			mark(s.hash)
		}
	}
}

// derive computes the recipe's storage keys for a tx (calldata + sender only).
func (r *cwRecipe) derive(input []byte, from common.Address, fn func(addr common.Address, slot common.Hash)) {
	outs := make([]common.Hash, len(r.hashes))
	buf := make([]byte, 0, 256)
	fromW := padAddr(from)
	for i, h := range r.hashes {
		if !r.need[i] {
			continue
		}
		buf = append(buf[:0], h.prefix...)
		for _, s := range h.segs {
			switch s.kind {
			case cwConst:
				buf = append(buf, s.val[:]...)
			case cwCalldata:
				if s.off+32 <= len(input) {
					buf = append(buf, input[s.off:s.off+32]...)
				} else {
					buf = append(buf, make([]byte, 32)...)
				}
			case cwHashRef:
				buf = append(buf, outs[s.off][:]...)
			case cwFrom:
				buf = append(buf, fromW[:]...)
			}
		}
		outs[i] = crypto.Keccak256Hash(buf)
	}
	for _, s := range r.slots {
		if s.hash < 0 {
			fn(s.addr, s.slot)
			continue
		}
		k := new(uint256.Int).SetBytes32(outs[s.hash][:])
		fn(s.addr, k.AddUint64(k, s.add).Bytes32())
	}
}

// validate keeps the slots that the second sample really loaded and returns
// the recall: share of the sample's distinct loads that the kept recipe derives.
func (r *cwRecipe) validate(t *cwTrace) float64 {
	actual := make(map[cwLoad]bool, len(t.loads))
	for _, l := range t.loads {
		actual[l] = true
	}
	var kept []cwSlot
	hit := 0
	i := 0
	r.derive(t.input, t.from, func(a common.Address, s common.Hash) {
		if actual[cwLoad{addr: a, key: s}] {
			kept = append(kept, r.slots[i])
			hit++
		}
		i++
	})
	r.slots = kept
	r.markNeed()
	if len(actual) == 0 {
		return 0
	}
	return 100 * float64(hit) / float64(len(actual))
}

func (w *CalldataWarmer) start() {
	w.once.Do(func() {
		w.jobs = make(chan cwJob, cwQueue)
		for i := 0; i < cwWorkers; i++ {
			go w.worker()
		}
	})
}

func (w *CalldataWarmer) worker() {
	for j := range w.jobs {
		s, ok := shapeOf(j.tx)
		if !ok {
			continue
		}
		w.mu.Lock()
		var r *cwRecipe
		if e := w.shapes[s]; e != nil {
			r = e.recipe
		}
		w.mu.Unlock()
		if r == nil {
			w.noRecipe.Add(1)
			continue
		}
		t0 := time.Now()
		type as struct {
			a common.Address
			s common.Hash
		}
		keys := make([]as, 0, len(r.slots))
		r.derive(j.tx.Data(), j.from, func(a common.Address, sl common.Hash) { keys = append(keys, as{a, sl}) })
		t1 := time.Now()
		for _, a := range r.accts {
			_, _ = j.reader.Account(a)
		}
		for _, k := range keys {
			_, _ = j.reader.Storage(k.a, k.s)
		}
		w.deriveNs.Add(int64(t1.Sub(t0)))
		w.readNs.Add(int64(time.Since(t1)))
		w.keysRead.Add(int64(len(keys)))
		w.warmedTxs.Add(1)
	}
}

// Warm queues txs for warming against reader. It never blocks: when the
// queue is full the tx is dropped.
func (w *CalldataWarmer) Warm(txs []*types.Transaction, signer types.Signer, reader state.Reader) {
	if !w.warm.Load() || reader == nil {
		return
	}
	w.start()
	for _, tx := range txs {
		from, err := types.Sender(signer, tx)
		if err != nil {
			continue
		}
		select {
		case w.jobs <- cwJob{tx: tx, from: from, reader: reader}:
		default:
			w.dropped.Add(1)
		}
	}
}

// Stats returns learned-shape and warming counters.
func (w *CalldataWarmer) Stats() CalldataWarmStats {
	st := CalldataWarmStats{
		Learn: w.learn.Load(), Warm: w.warm.Load(),
		WarmedTxs: w.warmedTxs.Load(), NoRecipeTxs: w.noRecipe.Load(), Dropped: w.dropped.Load(),
		KeysRead: w.keysRead.Load(),
		ReadMs:   float64(w.readNs.Load()) / 1e6, DeriveMs: float64(w.deriveNs.Load()) / 1e6,
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	st.Shapes = len(w.shapes)
	var rec, keys float64
	for _, e := range w.shapes {
		if e.recipe != nil {
			st.Ready++
			rec += e.recall
			keys += float64(len(e.recipe.slots))
		}
	}
	if st.Ready > 0 {
		st.AvgRecall = rec / float64(st.Ready)
		st.AvgKeys = keys / float64(st.Ready)
	}
	return st
}
