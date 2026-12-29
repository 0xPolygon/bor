package miner

import (
	"container/heap"
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	"github.com/holiman/uint256"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/lru"
	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
	"github.com/ethereum/go-ethereum/params"
)

// Heavy-tx warmer.
//
// A heavy transaction (gas limit >= HeavyWarmGas) whose state is cold can
// spend hundreds of milliseconds waiting on disk reads when the builder
// applies it, and run into the build deadline. The warmer executes each
// heavy pool transaction once, as soon as it reaches the pool, on a
// throwaway StateDB at the chain head. The run result is discarded; the
// point is that the node-wide caches (pathdb clean cache, code cache,
// pebble and OS page cache) now hold the state the transaction reads, so
// the builder's later apply is served from memory.
//
// The rule for the builder is strict: a heavy transaction runs only after a warm
// of it finished (or the block prefetcher ran it in full). Anything else is
// skipped, and queued if it is not queued yet, e.g. because there was no room when
// it arrived. A warm that was stopped at heavyWarmMaxRun is queued again. It is
// not lost: its reads are cached, so the next one gets further. Skipping a tx also
// skips its sender's later nonces for that pass, like any other Pop.
//
//	readyNot --warm finished--> readyYes --slow in the builder--> readyNot
//	   |                                                            |
//	   +--warmed or waited too long, warm error, slow again---------+--> readyLast
//
// A transaction that can't be made ready is not refused. It is readyLast: tried
// after everything else in the block, with the time that is left, so it can't
// keep others out. See fillHeavyLast.
//
// The queue serves transactions that were not warmed yet first, then the highest
// tip. An item that has waited longer than heavyWarmMaxQueueWait goes before
// both, oldest first, so neither can be passed over forever. Short runs and this
// order share the workers fairly between transactions.
//
// Warms only run while the worker is mining: when it stops, the workers drop
// the queue. Right before each run the fee cap and the effective tip are
// re-checked against the current base fee and the miner tip, the same rule as
// the builder's pending filter.

const (
	// heavyWarmMaxRun stops a warm run that takes longer than this, so that
	// others get their turn. It is not the limit for the transaction: the next
	// run continues from what this one cached.
	heavyWarmMaxRun = 2 * time.Second

	// heavyWarmMaxTotal is how long a transaction is warmed over all its runs.
	// Reading the state of the largest transaction from a slow disk fits in it.
	heavyWarmMaxTotal = 30 * time.Second

	// heavyWarmMaxWait is how long the builder skips a transaction, for
	// whatever reason, before it is tried last.
	heavyWarmMaxWait = 60 * time.Second

	// heavyWarmTTL is how long a finished warm counts. Its state may have been
	// evicted from the caches later.
	heavyWarmTTL = 2 * time.Minute

	// heavySlowRun is the time from which a run that the build deadline
	// stopped is held against the transaction. A warm one is far below it.
	heavySlowRun = 200 * time.Millisecond

	// heavyMaxSlowRuns is how many of those make a transaction readyLast.
	heavyMaxSlowRuns = 2

	// heavyWarmPoolCheck is how often a running warm checks that its
	// transaction is still in the pool.
	heavyWarmPoolCheck = 50 * time.Millisecond

	// heavyWarmRecords bounds the memory of the warmer. The transaction that was
	// used the longest time ago is forgotten first and starts over.
	heavyWarmRecords = 8192

	// heavyWarmMaxQueueWait is how long a queued warm can be passed over by
	// others. After it, the item is warmed before any newer one.
	heavyWarmMaxQueueWait = 2 * time.Second

	heavyWarmTxChanSize = 4096
)

var (
	heavyWarmSeenMeter       = metrics.NewRegisteredMeter("worker/heavywarm/seen", nil)
	heavyWarmQueuedMeter     = metrics.NewRegisteredMeter("worker/heavywarm/queued", nil)
	heavyWarmDropFeeMeter    = metrics.NewRegisteredMeter("worker/heavywarm/dropped/fee", nil)
	heavyWarmDropSenderMeter = metrics.NewRegisteredMeter("worker/heavywarm/dropped/sender", nil)
	heavyWarmDropFullMeter   = metrics.NewRegisteredMeter("worker/heavywarm/dropped/full", nil)
	heavyWarmEvictedMeter    = metrics.NewRegisteredMeter("worker/heavywarm/dropped/evicted", nil)
	heavyWarmDropIdleMeter   = metrics.NewRegisteredMeter("worker/heavywarm/dropped/idle", nil)
	heavyWarmAgedMeter       = metrics.NewRegisteredMeter("worker/heavywarm/aged", nil)
	heavyWarmGoneMeter       = metrics.NewRegisteredMeter("worker/heavywarm/skipped/gone", nil)
	heavyWarmErrorMeter      = metrics.NewRegisteredMeter("worker/heavywarm/error", nil)
	heavyWarmCancelledMeter  = metrics.NewRegisteredMeter("worker/heavywarm/cancelled", nil)
	heavyWarmRunTimer        = metrics.NewRegisteredTimer("worker/heavywarm/run", nil)
	heavyWarmQueueWaitTimer  = metrics.NewRegisteredTimer("worker/heavywarm/queuewait", nil)
	heavyWarmQueueGauge      = metrics.NewRegisteredGauge("worker/heavywarm/queue", nil)
	heavyWarmDeferredMeter   = metrics.NewRegisteredMeter("worker/heavywarm/deferred", nil)
	heavyWarmLastMeter       = metrics.NewRegisteredMeter("worker/heavywarm/last", nil)
)

// warmChain is the part of the blockchain the warmer reads.
type warmChain interface {
	core.ChainContext
	CurrentBlock() *types.Header
	StateAt(root common.Hash) (*state.StateDB, error)
}

// warmPool is the part of the txpool the warmer reads.
type warmPool interface {
	Has(hash common.Hash) bool
	SubscribeTransactions(ch chan<- core.NewTxsEvent, reorgs bool) event.Subscription
}

// heavyWarmConfig holds the sanitized warmer settings.
type heavyWarmConfig struct {
	gas       uint64        // minimum gas limit of a heavy tx
	workers   int           // concurrent warm runs
	queue     int           // max queued (not yet running) warms
	perSender int           // max queued + running warms per sender
	maxRun    time.Duration // a warm run is cancelled after this
	maxTotal  time.Duration // max warm time of a tx over all runs
	maxWait   time.Duration // max time the builder skips a tx
}

// readiness is what the builder does with a heavy transaction.
type readiness uint8

const (
	readyNot  readiness = iota // skip it, its warm did not finish yet
	readyYes                   // run it
	readyLast                  // run it after everything else in the block
)

// warmRecord is what is remembered about a heavy transaction.
type warmRecord struct {
	firstSkip time.Time     // when the builder skipped it first
	warmedAt  time.Time     // when its last warm finished, zero if it is not warm
	spent     time.Duration // warm time over all runs
	slowRuns  int           // runs in the builder that hit the deadline and were slow
	last      bool          // readyLast, for good
}

func heavyWarmConfigFrom(c *Config) heavyWarmConfig {
	hc := heavyWarmConfig{
		gas:       c.HeavyWarmGas,
		workers:   c.HeavyWarmWorkers,
		queue:     c.HeavyWarmQueue,
		perSender: c.HeavyWarmPerSender,
		maxRun:    heavyWarmMaxRun,
		maxTotal:  heavyWarmMaxTotal,
		maxWait:   heavyWarmMaxWait,
	}
	if hc.gas == 0 {
		hc.gas = DefaultConfig.HeavyWarmGas
	}
	if hc.workers <= 0 {
		hc.workers = DefaultConfig.HeavyWarmWorkers
	}
	if hc.queue <= 0 {
		hc.queue = DefaultConfig.HeavyWarmQueue
	}
	if hc.perSender <= 0 {
		hc.perSender = DefaultConfig.HeavyWarmPerSender
	}
	return hc
}

// warmItem is one queued warm.
type warmItem struct {
	tx       *types.Transaction
	from     common.Address
	tip      *uint256.Int // effective tip at the next base fee: queue priority
	seq      uint64       // arrival order, tie-break for equal tips
	queuedAt time.Time
	again    bool // it was warmed before, without finishing
	index    int  // position in warmHeap
}

// warmHeap is a max-heap on (!again, tip, -seq): first runs before further ones,
// then the highest tip, then the oldest.
type warmHeap []*warmItem

func (h warmHeap) Len() int { return len(h) }

func (h warmHeap) Less(i, j int) bool {
	if h[i].again != h[j].again {
		return h[j].again
	}
	if c := h[i].tip.Cmp(h[j].tip); c != 0 {
		return c > 0
	}
	return h[i].seq < h[j].seq
}

func (h warmHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}

func (h *warmHeap) Push(x any) {
	it := x.(*warmItem)
	it.index = len(*h)
	*h = append(*h, it)
}

func (h *warmHeap) Pop() any {
	old := *h
	n := len(old)
	it := old[n-1]
	old[n-1] = nil
	it.index = -1
	*h = old[:n-1]
	return it
}

// heavyWarmer warms heavy pool transactions on arrival. A nil *heavyWarmer is
// valid and disabled: every transaction is ready.
type heavyWarmer struct {
	cfg         heavyWarmConfig
	chainConfig *params.ChainConfig
	chain       warmChain
	pool        warmPool
	minTip      func() *uint256.Int
	active      func() bool // warm only while true (the worker is mining); nil = always

	mu      sync.Mutex
	cond    *sync.Cond
	closed  bool
	queue   warmHeap
	queued  map[common.Hash]*warmItem
	running map[common.Hash]time.Time
	senders map[common.Address]int // queued + running per sender
	records lru.BasicLRU[common.Hash, *warmRecord]
	seq     uint64

	txsCh chan core.NewTxsEvent
	sub   event.Subscription
	quit  chan struct{}
	wg    sync.WaitGroup

	onWarmed func(common.Hash) // test hook, called after each warm attempt
}

func newHeavyWarmer(cfg heavyWarmConfig, chainConfig *params.ChainConfig, chain warmChain, pool warmPool, minTip func() *uint256.Int, active func() bool) *heavyWarmer {
	w := &heavyWarmer{
		cfg:         cfg,
		chainConfig: chainConfig,
		chain:       chain,
		pool:        pool,
		minTip:      minTip,
		active:      active,
		queued:      make(map[common.Hash]*warmItem),
		running:     make(map[common.Hash]time.Time),
		senders:     make(map[common.Address]int),
		records:     lru.NewBasicLRU[common.Hash, *warmRecord](heavyWarmRecords),
		quit:        make(chan struct{}),
	}
	w.cond = sync.NewCond(&w.mu)
	return w
}

// start subscribes to new pool transactions and starts the workers.
func (w *heavyWarmer) start() {
	w.txsCh = make(chan core.NewTxsEvent, heavyWarmTxChanSize)
	w.sub = w.pool.SubscribeTransactions(w.txsCh, false)

	w.wg.Add(1 + w.cfg.workers)
	go w.eventLoop()
	for i := 0; i < w.cfg.workers; i++ {
		go w.workLoop()
	}
	log.Info("Heavy-tx warmer started", "gas", w.cfg.gas, "workers", w.cfg.workers,
		"queue", w.cfg.queue, "perSender", w.cfg.perSender, "maxRun", w.cfg.maxRun)
}

// stop ends the subscription and the workers. Running warms finish (each is
// bounded by maxRun).
func (w *heavyWarmer) stop() {
	if w == nil {
		return
	}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	w.cond.Broadcast()
	w.mu.Unlock()

	close(w.quit)
	w.wg.Wait()
}

func (w *heavyWarmer) eventLoop() {
	defer w.wg.Done()
	defer w.sub.Unsubscribe()

	for {
		select {
		case ev := <-w.txsCh:
			w.offerAll(ev.Txs)
		case <-w.sub.Err():
			return
		case <-w.quit:
			return
		}
	}
}

// nextHeader returns the chain head and a header for the block after it,
// used for the admission fee check and the warm run's block context.
func (w *heavyWarmer) nextHeader() (*types.Header, *types.Header) {
	head := w.chain.CurrentBlock()
	header := &types.Header{
		ParentHash: head.Hash(),
		Number:     new(big.Int).Add(head.Number, common.Big1),
		Time:       head.Time + 1,
		GasLimit:   head.GasLimit,
		Difficulty: head.Difficulty,
		Coinbase:   head.Coinbase,
	}
	if w.chainConfig.IsLondon(header.Number) {
		header.BaseFee = eip1559.CalcBaseFee(w.chainConfig, head)
	}
	return head, header
}

// offerAll queues the heavy transactions of one pool event.
func (w *heavyWarmer) offerAll(txs []*types.Transaction) {
	var (
		baseFee *big.Int
		signer  types.Signer
		minTip  *uint256.Int
		ready   bool
	)
	if w.active != nil && !w.active() {
		return
	}
	for _, tx := range txs {
		if tx.Gas() < w.cfg.gas {
			continue
		}
		if !ready {
			_, header := w.nextHeader()
			baseFee = header.BaseFee
			signer = types.MakeSigner(w.chainConfig, header.Number, header.Time)
			minTip = w.minTip()
			ready = true
		}
		w.offer(tx, baseFee, signer, minTip)
	}
}

// offer applies admission and queues tx for a warm.
func (w *heavyWarmer) offer(tx *types.Transaction, baseFee *big.Int, signer types.Signer, minTip *uint256.Int) {
	heavyWarmSeenMeter.Mark(1)

	// Admission: the next block could take the tx (same fee rule as the
	// builder's pending filter). Anything else is not worth a warm now.
	// EffectiveGasTip fails when the fee cap is below the base fee.
	tipBig, err := tx.EffectiveGasTip(baseFee)
	if err != nil {
		heavyWarmDropFeeMeter.Mark(1)
		return
	}
	tip, overflow := uint256.FromBig(tipBig)
	if overflow || (minTip != nil && tip.Lt(minTip)) {
		heavyWarmDropFeeMeter.Mark(1)
		return
	}
	from, err := types.Sender(signer, tx)
	if err != nil {
		heavyWarmDropFeeMeter.Mark(1)
		return
	}

	hash := tx.Hash()

	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return
	}
	if _, ok := w.queued[hash]; ok {
		return
	}
	if _, ok := w.running[hash]; ok {
		return
	}
	if w.senders[from] >= w.cfg.perSender {
		heavyWarmDropSenderMeter.Mark(1)
		return
	}
	record, known := w.records.Peek(hash)
	again := known && record.spent > 0
	if len(w.queue) >= w.cfg.queue {
		// Full: evict the lowest-priority item only if tx goes before it.
		low := w.lowest()
		if low == nil || (again && !low.again) || (again == low.again && low.tip.Cmp(tip) >= 0) {
			heavyWarmDropFullMeter.Mark(1)
			return
		}
		heap.Remove(&w.queue, low.index)
		delete(w.queued, low.tx.Hash())
		w.releaseSender(low.from)
		heavyWarmEvictedMeter.Mark(1)
	}

	w.seq++
	it := &warmItem{tx: tx, from: from, tip: tip, seq: w.seq, queuedAt: time.Now(), again: again}
	heap.Push(&w.queue, it)
	w.queued[hash] = it
	w.senders[from]++
	heavyWarmQueuedMeter.Mark(1)
	heavyWarmQueueGauge.Update(int64(len(w.queue)))
	w.cond.Signal()
}

// requeueLocked queues it again after its warm was stopped, and reports whether it
// did. The item keeps its sender slot then. If the queue is full, the builder
// offers the transaction again when it gets to it. Caller holds mu.
func (w *heavyWarmer) requeueLocked(it *warmItem) bool {
	hash := it.tx.Hash()
	if w.closed || w.recordLocked(hash).last || len(w.queue) >= w.cfg.queue {
		return false
	}
	w.seq++
	it.seq, it.queuedAt, it.again = w.seq, time.Now(), true
	heap.Push(&w.queue, it)
	w.queued[hash] = it
	heavyWarmQueueGauge.Update(int64(len(w.queue)))
	w.cond.Signal()

	return true
}

// lowest returns the queued item with the lowest priority. Linear scan over
// a small bounded queue; called only when the queue is full. Caller holds mu.
func (w *heavyWarmer) lowest() *warmItem {
	var low *warmItem
	for _, it := range w.queue {
		if low == nil || w.queue.Less(low.index, it.index) {
			low = it
		}
	}
	return low
}

// popLocked removes and returns the next item to warm: the oldest item that
// has waited longer than heavyWarmMaxQueueWait, else the highest tip. Linear
// scan over a small bounded queue. Caller holds mu; the queue is not empty.
func (w *heavyWarmer) popLocked() *warmItem {
	var aged *warmItem
	cutoff := time.Now().Add(-heavyWarmMaxQueueWait)
	for _, it := range w.queue {
		if it.queuedAt.Before(cutoff) && (aged == nil || it.seq < aged.seq) {
			aged = it
		}
	}
	if aged != nil {
		heavyWarmAgedMeter.Mark(1)
		return heap.Remove(&w.queue, aged.index).(*warmItem)
	}
	return heap.Pop(&w.queue).(*warmItem)
}

// dropQueueLocked empties the queue and releases its sender slots. Caller
// holds mu.
func (w *heavyWarmer) dropQueueLocked() {
	heavyWarmDropIdleMeter.Mark(int64(len(w.queue)))
	for _, it := range w.queue {
		delete(w.queued, it.tx.Hash())
		w.releaseSender(it.from)
	}
	clear(w.queue)
	w.queue = w.queue[:0]
	heavyWarmQueueGauge.Update(0)
}

// releaseSender drops one queued/running slot of from. Caller holds mu.
func (w *heavyWarmer) releaseSender(from common.Address) {
	if n := w.senders[from]; n <= 1 {
		delete(w.senders, from)
	} else {
		w.senders[from] = n - 1
	}
}

func (w *heavyWarmer) workLoop() {
	defer w.wg.Done()

	for {
		w.mu.Lock()
		for len(w.queue) == 0 && !w.closed {
			w.cond.Wait()
		}
		if w.closed {
			w.mu.Unlock()
			return
		}
		// Mining stopped: drop the backlog instead of warming it. Dropped
		// items no longer defer, and offerAll queues nothing until mining
		// resumes.
		if w.active != nil && !w.active() {
			w.dropQueueLocked()
			w.mu.Unlock()
			continue
		}
		it := w.popLocked()
		hash := it.tx.Hash()
		delete(w.queued, hash)
		w.running[hash] = time.Now()
		heavyWarmQueueGauge.Update(int64(len(w.queue)))
		w.mu.Unlock()

		heavyWarmQueueWaitTimer.UpdateSince(it.queuedAt)
		start := time.Now()
		outcome := w.warm(it.tx)

		w.mu.Lock()
		w.recordWarmLocked(hash, outcome, time.Since(start))
		delete(w.running, hash)
		if outcome != warmCancelled || !w.requeueLocked(it) {
			w.releaseSender(it.from)
		}
		w.mu.Unlock()

		if w.onWarmed != nil {
			w.onWarmed(hash)
		}
	}
}

// warmOutcome is how a warm run ended.
type warmOutcome int

const (
	warmDone      warmOutcome = iota // ran to the end (a consensus error still warmed what it read)
	warmGone                         // tx left the pool before its turn
	warmDropFee                      // the next block could no longer take tx
	warmError                        // no state, no message, or a panic
	warmCancelled                    // stopped at maxRun
)

// warm executes tx once on a fresh StateDB at the head and discards the
// result. Only the caches it fills matter.
func (w *heavyWarmer) warm(tx *types.Transaction) (outcome warmOutcome) {
	defer func() {
		if r := recover(); r != nil {
			heavyWarmErrorMeter.Mark(1)
			log.Error("Heavy-tx warm panicked", "hash", tx.Hash(), "err", r)
			outcome = warmError
		}
	}()

	// Already included or evicted: nothing left to warm for.
	if !w.pool.Has(tx.Hash()) {
		heavyWarmGoneMeter.Mark(1)
		return warmGone
	}

	start := time.Now()
	head, header := w.nextHeader()

	// The base fee may have risen since admission: a tx the next block
	// cannot take is not worth the disk reads now.
	if !w.includable(tx, header) {
		heavyWarmDropFeeMeter.Mark(1)
		return warmDropFee
	}

	st, err := w.chain.StateAt(head.Root)
	if err != nil {
		heavyWarmErrorMeter.Mark(1)
		return warmError
	}
	signer := types.MakeSigner(w.chainConfig, header.Number, header.Time)
	msg, err := core.TransactionToMessage(tx, signer, header.BaseFee)
	if err != nil {
		heavyWarmErrorMeter.Mark(1)
		return warmError
	}
	// A warm must touch the state the tx reads, never fail on fee or nonce
	// checks (the pool may hold earlier nonces of the same sender).
	msg.SkipNonceChecks = true
	msg.SkipTransactionChecks = true

	st.SetTxContext(tx.Hash(), 0)
	evm := vm.NewEVM(core.NewEVMBlockContext(header, w.chain, &header.Coinbase), st, w.chainConfig, vm.Config{NoBaseFee: true})
	timer, stopped := cancelAfter(evm, w.cfg.maxRun)
	defer timer.Stop()
	gone := w.cancelWhenGone(evm, stopped, tx.Hash())
	defer gone() // a panic must not leave the checks running

	_, err = core.ApplyMessage(evm, msg, new(core.GasPool).AddGas(header.GasLimit))
	heavyWarmRunTimer.UpdateSince(start)

	switch {
	case gone():
		heavyWarmGoneMeter.Mark(1)
		return warmGone
	case stopped.Load():
		heavyWarmCancelledMeter.Mark(1)
		return warmCancelled
	case err != nil:
		// Consensus-level failure (e.g. balance too low for the gas). The
		// reads done before it still warmed the caches.
		heavyWarmErrorMeter.Mark(1)
	}
	return warmDone
}

// cancelAfter stops any run of evm once d has passed. It sets the per-opcode
// interrupt flag (checked before every opcode at every call depth, so code
// without loops stops too) and the abort flag (checked at JUMP/JUMPI). The
// returned flag reports whether the timer fired.
func cancelAfter(evm *vm.EVM, d time.Duration) (*time.Timer, *atomic.Bool) {
	stopped := new(atomic.Bool)
	evm.SetInterrupt(stopped)
	timer := time.AfterFunc(d, func() {
		stopped.Store(true)
		evm.Cancel()
	})

	return timer, stopped
}

// cancelWhenGone stops the run of evm, through the flag that cancelAfter
// returned, once the transaction is not in the pool anymore, because it was
// included or replaced. The returned function ends the checks and reports whether
// that happened. It has to be called, and can be called again.
func (w *heavyWarmer) cancelWhenGone(evm *vm.EVM, stopped *atomic.Bool, hash common.Hash) func() bool {
	quit, done := make(chan struct{}), make(chan struct{})
	stop := sync.OnceFunc(func() { close(quit) })
	gone := false

	go func() {
		defer close(done)

		ticker := time.NewTicker(heavyWarmPoolCheck)
		defer ticker.Stop()

		for {
			select {
			case <-quit:
				return
			case <-ticker.C:
				if !w.pool.Has(hash) {
					gone = true
					stopped.Store(true)
					evm.Cancel()

					return
				}
			}
		}
	}()

	return func() bool {
		stop()
		<-done

		return gone
	}
}

// includable reports whether the block after the head could take tx: fee cap
// at least the base fee and effective tip at least the miner tip (the
// builder's pending filter).
func (w *heavyWarmer) includable(tx *types.Transaction, header *types.Header) bool {
	// Fails when the fee cap is below the base fee.
	tip, err := tx.EffectiveGasTip(header.BaseFee)
	if err != nil {
		return false
	}
	if w.minTip == nil {
		return true
	}
	minTip := w.minTip()
	if minTip == nil {
		return true
	}
	t, overflow := uint256.FromBig(tip)
	return overflow || !t.Lt(minTip)
}

// recordLocked returns the record of hash and creates it if there is none.
// Caller holds mu.
func (w *heavyWarmer) recordLocked(hash common.Hash) *warmRecord {
	record, ok := w.records.Get(hash)
	if !ok {
		record = new(warmRecord)
		w.records.Add(hash, record)
	}

	return record
}

// makeLastLocked makes the transaction of record readyLast. Caller holds mu.
func (w *heavyWarmer) makeLastLocked(record *warmRecord) {
	if !record.last {
		record.last = true
		heavyWarmLastMeter.Mark(1)
	}
}

// recordWarmLocked notes how a warm of hash ended. Caller holds mu.
func (w *heavyWarmer) recordWarmLocked(hash common.Hash, outcome warmOutcome, elapsed time.Duration) {
	if outcome == warmGone {
		w.records.Remove(hash)
		return
	}
	record := w.recordLocked(hash)

	switch outcome {
	case warmDone:
		record.warmedAt = time.Now()
	case warmCancelled:
		record.spent += elapsed
		if record.spent >= w.cfg.maxTotal {
			w.makeLastLocked(record)
		}
	case warmError:
		// It would fail again.
		w.makeLastLocked(record)
	}
}

// pendingLocked reports whether hash has a warm queued or running now. Caller
// holds mu.
func (w *heavyWarmer) pendingLocked(hash common.Hash) bool {
	if _, ok := w.queued[hash]; ok {
		return true
	}
	_, ok := w.running[hash]

	return ok
}

// pending is pendingLocked for callers that don't hold mu.
func (w *heavyWarmer) pending(hash common.Hash) bool {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.pendingLocked(hash)
}

// readiness reports what the builder should do with tx in the block with the
// given header. prefetched tells that the block prefetcher ran it in full. If tx
// is not ready and no warm is pending, it is queued for one.
func (w *heavyWarmer) readiness(tx *types.Transaction, header *types.Header, signer types.Signer, prefetched bool) readiness {
	if w == nil || tx.Gas() < w.cfg.gas {
		return readyYes
	}
	ready, pending := w.lookup(tx.Hash(), prefetched)
	if ready == readyNot {
		heavyWarmDeferredMeter.Mark(1)

		if !pending {
			w.offer(tx, header.BaseFee, signer, w.minTip())
		}
	}

	return ready
}

// lookup returns the readiness of hash and whether a warm of it is pending.
func (w *heavyWarmer) lookup(hash common.Hash, prefetched bool) (ready readiness, pending bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	record := w.recordLocked(hash)

	switch {
	case record.last:
		return readyLast, false
	case prefetched, !record.warmedAt.IsZero() && time.Since(record.warmedAt) < heavyWarmTTL:
		return readyYes, false
	case record.firstSkip.IsZero():
		record.firstSkip = time.Now()
	case time.Since(record.firstSkip) >= w.cfg.maxWait:
		w.makeLastLocked(record)
		return readyLast, false
	}

	return readyNot, w.pendingLocked(hash)
}

// interrupted notes that the build deadline stopped tx after it ran for the
// given time. It has to be warmed again: either the warm read other state than
// the builder, or that state was evicted. If it keeps being slow, a warm does
// not help.
func (w *heavyWarmer) interrupted(tx *types.Transaction, elapsed time.Duration) {
	if w == nil || tx.Gas() < w.cfg.gas {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	record := w.recordLocked(tx.Hash())
	record.warmedAt = time.Time{}

	if elapsed >= heavySlowRun {
		record.slowRuns++
		if record.slowRuns >= heavyMaxSlowRuns {
			w.makeLastLocked(record)
		}
	}
}
