package legacypool

import (
	"fmt"
	"math/big"
	"slices"
	"time"

	"github.com/holiman/uint256"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
)

// The base fee floor is producer policy, not consensus: block producers hold
// the base fee at a floor and let it rise above it with demand. At the floor
// the base fee repeats exactly block after block. The EIP-1559 formula only
// does that when gas used equals the target, or when the base fee is so low
// that the decrease rounds to zero (below the change denominator, in wei). So
// every node can learn the floor from its own headers without being told, as
// long as it ignores base fees below floorMinBaseFee.
const (
	// floorRunLength is how many consecutive equal base fees confirm a floor.
	floorRunLength = 32

	// floorWindow is how many recent canonical blocks are tracked. It bounds the
	// work on reorgs and gaps, and it is the fallback window when no floor is
	// known: the lowest base fee in it is used instead.
	floorWindow = 1200

	// floorLookback is how far back the startup scan looks for a floor, so a
	// restart during a long fee rise still finds it.
	floorLookback = 57_600

	// floorMinBaseFee is the lowest base fee that can confirm a floor. Below the
	// change denominator (in wei) the formula's decrease rounds to zero, so a
	// quiet chain without a producer floor also settles on a flat fee. 1 gwei is
	// far above any denominator.
	floorMinBaseFee = 1_000_000_000
)

// ErrBelowBaseFeeFloor is returned when a transaction's fee cap cannot pay the
// producers' confirmed base fee floor plus the minimum tip. It wraps
// txpool.ErrUnderpriced, so the tx fetcher still caches the hash and does not
// penalize the peer, but it is not a temporary reject: an RPC caller sees it,
// and the local tracker does not resubmit the transaction. A refusal against a
// lower threshold (no floor known, or a producer below it) is a plain
// txpool.ErrUnderpriced instead, since the fee may still fall.
var ErrBelowBaseFeeFloor = fmt.Errorf("%w: below the producers' base fee floor", txpool.ErrUnderpriced)

// floorMin is floorMinBaseFee as a big.Int.
var floorMin = big.NewInt(floorMinBaseFee)

var (
	floorGauge          = metrics.NewRegisteredGauge("txpool/floor/basefee", nil)
	floorKnownGauge     = metrics.NewRegisteredGauge("txpool/floor/known", nil)
	floorConfirmMeter   = metrics.NewRegisteredMeter("txpool/floor/confirm", nil)
	floorBelowMeter     = metrics.NewRegisteredMeter("txpool/floor/below", nil)
	floorSweptMeter     = metrics.NewRegisteredMeter("txpool/floor/swept", nil)
	floorSweepableGauge = metrics.NewRegisteredGauge("txpool/floor/sweepable", nil)
)

// floorBlock is the part of a canonical header the floor tracker needs.
type floorBlock struct {
	number  uint64
	hash    common.Hash
	baseFee *big.Int
	gasUsed uint64
}

func newFloorBlock(h *types.Header) floorBlock {
	return floorBlock{number: h.Number.Uint64(), hash: h.Hash(), baseFee: h.BaseFee, gasUsed: h.GasUsed}
}

// headerFn returns the canonical header with the given hash and number, or nil.
type headerFn func(hash common.Hash, number uint64) *types.Header

// floorTracker learns the producers' base fee floor from canonical headers.
type floorTracker struct {
	recent  []floorBlock // tracked canonical blocks, oldest first, at most floorWindow
	floor   *big.Int     // last confirmed floor, nil when none was seen
	floorAt uint64       // number of the block that confirmed floor
	lowest  *big.Int     // lowest base fee in recent, the fallback without a floor

	run          int    // equal base fees in a row ending at the newest block
	runGasUsed   uint64 // gas used by the parent of the first block of the run
	runVaried    bool   // whether gas used changed inside the run
	runConfirmed bool   // whether the run already confirmed the floor
}

// push appends b, a child of the newest tracked block, and reports whether it
// confirmed a floor. A run only counts once gas used varies inside it: equal
// base fees with equal gas used can be the formula hitting its target exactly.
func (t *floorTracker) push(b floorBlock) bool {
	if n := len(t.recent); n > 0 {
		parent := t.recent[n-1]
		switch {
		case b.baseFee.Cmp(parent.baseFee) != 0:
			t.run = 0
		case t.run == 0:
			t.run, t.runGasUsed, t.runVaried, t.runConfirmed = 1, parent.gasUsed, false, false
		default:
			t.run++
			t.runVaried = t.runVaried || parent.gasUsed != t.runGasUsed
		}
	}
	t.recent = append(t.recent, b)
	t.recent = t.recent[max(0, len(t.recent)-floorWindow):]
	if t.run < floorRunLength || !t.runVaried || t.runConfirmed || b.baseFee.Cmp(floorMin) < 0 {
		return false
	}
	t.runConfirmed = true
	t.floor, t.floorAt = new(big.Int).Set(b.baseFee), b.number
	return true
}

// update moves the tracker to head, following reorgs and gaps through
// getHeader, and reports whether a floor was confirmed on the way.
func (t *floorTracker) update(head *types.Header, getHeader headerFn) bool {
	if head == nil || head.BaseFee == nil {
		return false
	}
	fresh, ancestor := t.collect(head, getHeader)
	if ancestor != len(t.recent)-1 {
		t.rewind(ancestor)
	}
	confirmed := false
	for i := len(fresh) - 1; i >= 0; i-- {
		confirmed = t.push(newFloorBlock(fresh[i])) || confirmed
	}
	t.lowest = lowestBaseFee(t.recent)
	t.forgetStale()
	return confirmed
}

// forgetStale drops a floor the producers no longer hold: a full window with no
// block at the floor and blocks below it. A short dip keeps the floor, since
// the window still holds blocks at it, and so does a long fee rise, which has
// no block below it. Without the floor the threshold falls back to the window
// low, and a new run at a floor confirms it again.
func (t *floorTracker) forgetStale() {
	if t.floor == nil || len(t.recent) < floorWindow {
		return
	}
	for _, b := range t.recent {
		if b.baseFee.Cmp(t.floor) == 0 {
			return
		}
	}
	// No block is at the floor, so the window low is either below it or above.
	if t.lowest.Cmp(t.floor) == -1 {
		t.floor = nil
	}
}

// collect returns the blocks from head back to the newest tracked ancestor,
// newest first and at most one window, and the ancestor's position in recent
// (-1 when none was reached).
func (t *floorTracker) collect(head *types.Header, getHeader headerFn) ([]*types.Header, int) {
	var fresh []*types.Header
	for h := head; h != nil && h.BaseFee != nil && len(fresh) < floorWindow; {
		if ancestor := t.indexOf(h); ancestor >= 0 {
			return fresh, ancestor
		}
		fresh = append(fresh, h)
		h = getHeader(h.ParentHash, h.Number.Uint64()-1) // nil past genesis
	}
	return fresh, -1
}

// rewind drops the tracked blocks after ancestor, after a reorg or a gap, and
// recounts the run from the blocks kept. A floor confirmed by a dropped block
// is forgotten, and comes back if the kept blocks still confirm it. After a gap
// (no ancestor) the floor is kept: its blocks were not replaced, only skipped.
func (t *floorTracker) rewind(ancestor int) {
	kept := t.recent[:ancestor+1]
	if ancestor >= 0 && t.floor != nil && t.floorAt > kept[ancestor].number {
		t.floor = nil
	}
	t.recent, t.run = nil, 0
	for _, b := range kept {
		t.push(b)
	}
}

// lowestBaseFee returns the lowest base fee among blocks, or nil if empty.
func lowestBaseFee(blocks []floorBlock) *big.Int {
	if len(blocks) == 0 {
		return nil
	}
	return slices.MinFunc(blocks, func(a, b floorBlock) int { return a.baseFee.Cmp(b.baseFee) }).baseFee
}

// indexOf returns the position of h in recent, or -1 when it is not tracked.
func (t *floorTracker) indexOf(h *types.Header) int {
	if len(t.recent) == 0 {
		return -1
	}
	first := t.recent[0].number
	number := h.Number.Uint64()
	if number < first || number-first >= uint64(len(t.recent)) {
		return -1
	}
	if idx := int(number - first); t.recent[idx].hash == h.Hash() {
		return idx
	}
	return -1
}

// init loads the recent window ending at head and, when it holds no floor and
// scanBack is set, scans further back for the latest one. The scan starts at
// head, not at the oldest tracked block, so it also finds a run that crosses
// the window edge. On a chain without a floor it reads floorLookback headers,
// so it only runs when the floor is enforced.
func (t *floorTracker) init(head *types.Header, getHeader headerFn, scanBack bool) {
	start := time.Now()
	t.update(head, getHeader)
	if scanBack && t.floor == nil {
		t.floor, t.floorAt = scanFloor(getHeader, head, floorLookback)
	}
	log.Debug("Initialized base fee floor tracker", "floor", t.floor, "blocks", len(t.recent), "elapsed", time.Since(start))
}

// scanFloor walks back from h for at most limit blocks and returns the base
// fee of the newest confirmed run and the number of its newest block, or nil
// when there is none.
func scanFloor(getHeader headerFn, h *types.Header, limit int) (*big.Int, uint64) {
	var newest uint64
	var (
		run     int
		gasUsed uint64
		varied  bool
	)
	for i := 0; i < limit && h != nil && h.BaseFee != nil; i++ {
		parent := getHeader(h.ParentHash, h.Number.Uint64()-1) // nil past genesis
		if parent == nil || parent.BaseFee == nil {
			return nil, 0
		}
		switch {
		case h.BaseFee.Cmp(parent.BaseFee) != 0:
			run = 0
		case run == 0:
			run, gasUsed, varied, newest = 1, parent.GasUsed, false, h.Number.Uint64()
		default:
			run++
			varied = varied || parent.GasUsed != gasUsed
		}
		if run >= floorRunLength && varied && h.BaseFee.Cmp(floorMin) >= 0 {
			return new(big.Int).Set(h.BaseFee), newest
		}
		h = parent
	}
	return nil, 0
}

// threshold returns the lowest base fee a transaction must pay to be kept: the
// floor, or the price right now when a producer goes below it. Without a known
// floor it is the lowest base fee of the window. next is the plain EIP-1559 fee
// of the block after head, the lowest fee any producer can set there: below
// the floor and without one, a fee that falls further next block must not
// refuse transactions that block can include. At or above the floor next is
// ignored, since producers hold the floor and the plain formula on a node that
// does not produce predicts below it. next may be nil.
func (t *floorTracker) threshold(head *types.Header, next *big.Int) *big.Int {
	if t.floor != nil {
		if head != nil && head.BaseFee != nil && head.BaseFee.Cmp(t.floor) < 0 {
			return minBig(head.BaseFee, next)
		}
		return t.floor
	}
	if t.lowest == nil {
		return nil
	}
	return minBig(t.lowest, next)
}

// minBig returns the smaller of a and b, ignoring b when it is nil.
func minBig(a, b *big.Int) *big.Int {
	if b != nil && b.Cmp(a) < 0 {
		return b
	}
	return a
}

// nextBaseFee returns the plain EIP-1559 base fee of the block after head, or
// nil before London.
func (pool *LegacyPool) nextBaseFee(head *types.Header) *big.Int {
	if head == nil || head.BaseFee == nil || !pool.chainconfig.IsLondon(head.Number) {
		return nil
	}
	return eip1559.CalcBaseFee(pool.chainconfig, head)
}

// floorHeader reads a canonical header for the floor tracker.
func (pool *LegacyPool) floorHeader(hash common.Hash, number uint64) *types.Header {
	if hr, ok := pool.chain.(interface {
		GetHeader(common.Hash, uint64) *types.Header
	}); ok {
		return hr.GetHeader(hash, number)
	}
	if block := pool.chain.GetBlock(hash, number); block != nil {
		return block.Header()
	}
	return nil
}

// updateFloor moves the floor tracker to head and marks a sweep when a floor
// is confirmed.
//
// Must be called with pool.mu held.
func (pool *LegacyPool) updateFloor(head *types.Header) {
	if pool.floor.update(head, pool.floorHeader) {
		floorConfirmMeter.Mark(1)
		pool.floorSweepDue = true
	}
	pool.updateFloorGauges()
}

// updateFloorGauges reports the current floor, or 0 when none is known.
func (pool *LegacyPool) updateFloorGauges() {
	if pool.floor.floor != nil {
		floorGauge.Update(pool.floor.floor.Int64())
		floorKnownGauge.Update(1)
	} else {
		floorGauge.Update(0)
		floorKnownGauge.Update(0)
	}
}

// floorLimitCache keeps what floorLimit computes for every incoming transaction:
// the next base fee changes only with the head, and the limit only with the
// threshold or the minimum tip.
type floorLimitCache struct {
	head      *types.Header
	next      *big.Int
	threshold *big.Int
	tip       uint256.Int
	limit     *big.Int
}

// floorLimit returns the lowest fee cap the pool keeps: the floor threshold
// plus the minimum tip, or nil when no base fee is known.
//
// Must be called with pool.mu held for writing: it updates the cache.
func (pool *LegacyPool) floorLimit() (threshold, limit *big.Int) {
	c := &pool.floorLimits
	if head := pool.currentHead.Load(); head != c.head {
		c.head, c.next = head, pool.nextBaseFee(head)
	}
	threshold = pool.floor.threshold(c.head, c.next)
	if threshold == nil {
		return nil, nil
	}
	if tip := pool.gasTip.Load(); threshold != c.threshold || !tip.Eq(&c.tip) {
		c.threshold, c.tip = threshold, *tip
		c.limit = new(big.Int).Add(threshold, tip.ToBig())
	}
	return threshold, c.limit
}

// checkBaseFeeFloor refuses a transaction whose fee cap cannot pay the floor
// plus the minimum tip. With the floor disabled it only counts it.
//
// Must be called with pool.mu held.
func (pool *LegacyPool) checkBaseFeeFloor(tx *types.Transaction) error {
	threshold, limit := pool.floorLimit()
	if limit == nil || tx.GasFeeCapIntCmp(limit) >= 0 {
		return nil
	}
	floorBelowMeter.Mark(1)
	if !pool.config.BaseFeeFloor {
		return nil
	}
	// Only a refusal against the confirmed floor is final. Below the floor, or
	// without one, the base fee may still fall and include the tx later.
	reason := txpool.ErrUnderpriced
	if pool.floor.floor != nil && threshold.Cmp(pool.floor.floor) == 0 {
		reason = ErrBelowBaseFeeFloor
	}
	return fmt.Errorf("%w: fee cap %v below base fee threshold %v plus minimum tip %v", reason, tx.GasFeeCap(), threshold, pool.gasTip.Load())
}

// sweepFloorIfDue sweeps the pool when a floor was confirmed since the last
// run, and removes the swept transactions from what the run announces: those
// promoted in it, and those added since the last run and waiting in events.
// It returns the promoted transactions left.
//
// Must be called with pool.mu held.
func (pool *LegacyPool) sweepFloorIfDue(promoted []*types.Transaction, events map[common.Address]*SortedMap) []*types.Transaction {
	if !pool.floorSweepDue {
		return promoted
	}
	pool.floorSweepDue = false
	if pool.sweepBelowFloor() == 0 {
		return promoted
	}
	// A swept lower nonce also demotes the transactions above it, so keep only
	// what is still pending.
	swept := func(tx *types.Transaction) bool { return !pool.isPending(tx) }
	for addr, txs := range events {
		txs.Filter(swept)
		if txs.Len() == 0 {
			delete(events, addr)
		}
	}
	return slices.DeleteFunc(promoted, swept)
}

// isPending reports whether tx itself is in the pending set.
func (pool *LegacyPool) isPending(tx *types.Transaction) bool {
	from, err := types.Sender(pool.signer, tx)
	if err != nil {
		return false
	}
	list := pool.pending[from]
	if list == nil {
		return false
	}
	cur := list.txs.Get(tx.Nonce())
	return cur != nil && cur.Hash() == tx.Hash()
}

// sweepBelowFloor drops every transaction that cannot pay a newly confirmed
// floor plus the minimum tip. Producers do not include them while they hold
// the floor, and the admission check keeps them out afterwards. With the floor
// disabled it only counts them. It returns how many transactions it dropped.
//
// Must be called with pool.mu held.
func (pool *LegacyPool) sweepBelowFloor() int {
	_, limit := pool.floorLimit()
	if limit == nil {
		return 0
	}
	var hashes []common.Hash
	pool.all.Range(func(hash common.Hash, tx *types.Transaction) bool {
		if tx.GasFeeCapIntCmp(limit) < 0 {
			hashes = append(hashes, hash)
		}
		return true
	})
	if !pool.config.BaseFeeFloor {
		floorSweepableGauge.Update(int64(len(hashes)))
		return 0
	}
	// Reheap the priced list once, not every time a quarter of it is stale.
	for _, hash := range hashes {
		pool.removeTx(hash, false, true)
	}
	pool.priced.Removed(len(hashes))
	floorSweptMeter.Mark(int64(len(hashes)))
	if len(hashes) > 0 {
		log.Info("Swept transactions below the base fee floor", "floor", pool.floor.floor, "limit", limit, "count", len(hashes))
	}
	return len(hashes)
}
