package legacypool

import (
	"errors"
	"math/big"
	"slices"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/params"
)

func floorGwei(v int64) *big.Int { return new(big.Int).Mul(big.NewInt(v), big.NewInt(params.GWei)) }

// floorChain is a canonical header chain the tracker can walk.
type floorChain struct {
	headers []*types.Header
	byHash  map[common.Hash]*types.Header
	salt    byte // makes a fork's blocks differ from the chain it forks off
}

func newFloorChain() *floorChain {
	return &floorChain{byHash: make(map[common.Hash]*types.Header)}
}

func (c *floorChain) header(hash common.Hash, number uint64) *types.Header {
	if h := c.byHash[hash]; h != nil && h.Number.Uint64() == number {
		return h
	}
	return nil
}

func (c *floorChain) head() *types.Header { return c.headers[len(c.headers)-1] }

// extend appends one block with the given base fee. The gas used varies from
// block to block, like real blocks do, unless gasUsed is set.
func (c *floorChain) extend(baseFee *big.Int, gasUsed ...uint64) *types.Header {
	h := &types.Header{Number: new(big.Int), Difficulty: common.Big0, GasLimit: 160_000_000, BaseFee: baseFee, Extra: []byte{c.salt, byte(len(c.headers)), byte(len(c.headers) >> 8)}}
	if n := len(c.headers); n > 0 {
		h.ParentHash = c.headers[n-1].Hash()
		h.Number.SetUint64(uint64(n))
	}
	h.GasUsed = 20_000_000 + uint64(len(c.headers)%7)*1_000_000
	if len(gasUsed) > 0 {
		h.GasUsed = gasUsed[0]
	}
	c.headers = append(c.headers, h)
	c.byHash[h.Hash()] = h
	return h
}

func (c *floorChain) extendN(n int, baseFee *big.Int) {
	for i := 0; i < n; i++ {
		c.extend(baseFee)
	}
}

// extendDrift appends n blocks whose base fee changes every block, like the
// EIP-1559 formula without a floor.
func (c *floorChain) extendDrift(n int, from int64) {
	for i := 0; i < n; i++ {
		c.extend(new(big.Int).Add(floorGwei(from), big.NewInt(int64(i)*1_000_003)))
	}
}

// follow feeds every new head to the tracker, as pool resets do, and returns
// the heights where a floor was confirmed.
func (c *floorChain) follow(t *floorTracker, from int) []int {
	var confirmed []int
	for i := from; i < len(c.headers); i++ {
		if t.update(c.headers[i], c.header) {
			confirmed = append(confirmed, i)
		}
	}
	return confirmed
}

func TestFloorTrackerConfirmsFlatRun(t *testing.T) {
	t.Parallel()
	c := newFloorChain()
	c.extendDrift(10, 240)
	c.extendN(floorRunLength+5, floorGwei(250))

	var tr floorTracker
	confirmed := c.follow(&tr, 0)

	// The first block at 250 is not flat yet; the next 32 make the run.
	if len(confirmed) != 1 || confirmed[0] != 10+floorRunLength {
		t.Fatalf("confirmed at %v, want [%d]", confirmed, 10+floorRunLength)
	}
	if tr.floor.Cmp(floorGwei(250)) != 0 {
		t.Fatalf("floor %v, want 250 gwei", tr.floor)
	}
}

func TestFloorTrackerNeedsVaryingGas(t *testing.T) {
	t.Parallel()
	c := newFloorChain()
	c.extendDrift(3, 240)
	// Equal fees with equal gas used is the formula sitting exactly on its target.
	for i := 0; i < 2*floorRunLength; i++ {
		c.extend(floorGwei(250), 104_000_000)
	}
	var tr floorTracker
	if confirmed := c.follow(&tr, 0); len(confirmed) != 0 || tr.floor != nil {
		t.Fatalf("constant gas confirmed a floor: %v %v", confirmed, tr.floor)
	}
}

func TestFloorTrackerMountain(t *testing.T) {
	t.Parallel()
	c := newFloorChain()
	c.extendN(floorRunLength+1, floorGwei(250))
	var tr floorTracker
	c.follow(&tr, 0)
	start := len(c.headers)

	// Demand lifts the fee for a while, then it falls back to the floor.
	for _, fee := range []int64{252, 260, 280, 310, 290, 270, 255} {
		c.extend(floorGwei(fee))
		tr.update(c.head(), c.header)
		if got := tr.threshold(c.head(), nil); got.Cmp(floorGwei(250)) != 0 {
			t.Fatalf("threshold %v during the rise, want the 250 gwei floor", got)
		}
	}
	c.extendN(floorRunLength+1, floorGwei(250))
	if confirmed := c.follow(&tr, start+7); len(confirmed) != 1 {
		t.Fatalf("return to the floor confirmed %d times, want once (sweep after the rise)", len(confirmed))
	}
	if tr.floor.Cmp(floorGwei(250)) != 0 {
		t.Fatalf("floor %v, want 250 gwei", tr.floor)
	}
}

func TestFloorTrackerRaise(t *testing.T) {
	t.Parallel()
	c := newFloorChain()
	c.extendN(floorRunLength+1, floorGwei(250))
	var tr floorTracker
	c.follow(&tr, 0)
	start := len(c.headers)

	for _, fee := range []int64{262, 275, 289} {
		c.extend(floorGwei(fee))
	}
	c.extendN(floorRunLength, floorGwei(300))
	c.follow(&tr, start)
	if tr.floor.Cmp(floorGwei(250)) != 0 {
		t.Fatalf("floor moved to %v before the run was complete", tr.floor)
	}
	c.extend(floorGwei(300))
	if !tr.update(c.head(), c.header) || tr.floor.Cmp(floorGwei(300)) != 0 {
		t.Fatalf("floor %v after a full run at 300 gwei", tr.floor)
	}
}

func TestFloorTrackerFollowsDip(t *testing.T) {
	t.Parallel()
	c := newFloorChain()
	c.extendN(floorRunLength+1, floorGwei(250))
	var tr floorTracker
	c.follow(&tr, 0)

	c.extend(floorGwei(238))
	tr.update(c.head(), c.header)
	if got := tr.threshold(c.head(), nil); got.Cmp(floorGwei(238)) != 0 {
		t.Fatalf("threshold %v, want the 238 gwei head: the producer sets the price", got)
	}
}

func TestFloorTrackerFallback(t *testing.T) {
	t.Parallel()
	c := newFloorChain()
	c.extendDrift(50, 100)
	var tr floorTracker
	c.follow(&tr, 0)
	if tr.floor != nil {
		t.Fatalf("floor %v without any flat run", tr.floor)
	}
	if got := tr.threshold(c.head(), nil); got.Cmp(floorGwei(100)) != 0 {
		t.Fatalf("fallback %v, want the window low of 100 gwei", got)
	}
	var empty floorTracker
	if got := empty.threshold(c.head(), nil); got != nil {
		t.Fatalf("empty tracker threshold %v, want nil", got)
	}
}

func TestFloorTrackerReorg(t *testing.T) {
	t.Parallel()
	c := newFloorChain()
	c.extendN(floorRunLength+10, floorGwei(250))
	var tr floorTracker
	c.follow(&tr, 0)

	// Replace the last three blocks with a side chain that leaves the floor.
	fork := newFloorChain()
	fork.salt = 1
	for _, h := range c.headers[:len(c.headers)-3] {
		fork.headers = append(fork.headers, h)
		fork.byHash[h.Hash()] = h
	}
	fork.extend(floorGwei(251))
	fork.extend(floorGwei(252))
	tr.update(fork.head(), fork.header)

	if n := len(tr.recent); n != len(fork.headers) || tr.recent[n-1].hash != fork.head().Hash() {
		t.Fatalf("tracker did not follow the reorg: %d blocks", n)
	}
	if tr.run != 0 {
		t.Fatalf("run %d after leaving the floor, want 0", tr.run)
	}
	if tr.floor.Cmp(floorGwei(250)) != 0 {
		t.Fatalf("floor %v, want 250 gwei kept across the reorg", tr.floor)
	}
}

// TestFloorTrackerReorgRecountsRun checks a reorg inside a run recounts it from
// the kept blocks instead of adding to the old count.
func TestFloorTrackerReorgRecountsRun(t *testing.T) {
	t.Parallel()
	c := newFloorChain()
	c.extendN(21, floorGwei(250))
	var tr floorTracker
	c.follow(&tr, 0)

	fork := newFloorChain()
	fork.salt = 1
	for _, h := range c.headers[:18] {
		fork.headers = append(fork.headers, h)
		fork.byHash[h.Hash()] = h
	}
	fork.extendN(3, floorGwei(250))
	tr.update(fork.head(), fork.header)

	if tr.run != 20 || tr.floor != nil {
		t.Fatalf("run %d floor %v after the reorg, want 20 and none", tr.run, tr.floor)
	}
	fork.extendN(floorRunLength-20, floorGwei(250))
	if confirmed := fork.follow(&tr, 21); len(confirmed) != 1 || confirmed[0] != len(fork.headers)-1 {
		t.Fatalf("confirmed at %v, want only at the 32nd flat block %d", confirmed, len(fork.headers)-1)
	}
}

func TestFloorTrackerGap(t *testing.T) {
	t.Parallel()
	c := newFloorChain()
	c.extendN(floorRunLength+1, floorGwei(250))
	var tr floorTracker
	c.follow(&tr, 0)

	// The node jumps far ahead in one step, as during sync.
	c.extendDrift(floorWindow+500, 300)
	tr.update(c.head(), c.header)
	if len(tr.recent) != floorWindow || tr.recent[floorWindow-1].hash != c.head().Hash() {
		t.Fatalf("window not rebuilt after the gap: %d blocks", len(tr.recent))
	}
	if tr.floor.Cmp(floorGwei(250)) != 0 {
		t.Fatalf("floor %v, want 250 gwei kept across the gap", tr.floor)
	}
}

func TestFloorTrackerInitScansBack(t *testing.T) {
	t.Parallel()
	c := newFloorChain()
	c.extendN(floorRunLength+1, floorGwei(250))
	// A long rise: the window alone holds no flat run.
	c.extendDrift(floorWindow+100, 260)

	var tr floorTracker
	tr.init(c.head(), c.header, true)
	if tr.floor == nil || tr.floor.Cmp(floorGwei(250)) != 0 {
		t.Fatalf("startup scan found floor %v, want 250 gwei", tr.floor)
	}

	var none floorTracker
	drift := newFloorChain()
	drift.extendDrift(100, 200)
	none.init(drift.head(), drift.header, true)
	if none.floor != nil {
		t.Fatalf("startup scan invented floor %v", none.floor)
	}
}

// setupFloorPool returns an EIP-1559 pool with the mainnet minimum tip and the
// 250 gwei floor already learned, the head at the floor.
func setupFloorPool(t *testing.T, enforce bool) *LegacyPool {
	t.Helper()
	pool, _ := setupPoolWithConfig(eip1559Config, func(pool *LegacyPool) {
		pool.config.BaseFeeFloor = enforce
	})
	t.Cleanup(func() { pool.Close() })
	pool.gasTip.Store(uint256.NewInt(params.BorDefaultTxPoolPriceLimit))

	pool.mu.Lock()
	pool.floor.floor = floorGwei(250)
	pool.mu.Unlock()
	setStrandedBaseFee(pool, floorGwei(250))
	return pool
}

func TestBaseFeeFloorAdmission(t *testing.T) {
	t.Parallel()
	pool := setupFloorPool(t, true)
	key, _ := fundedKey(t, pool)
	tip := floorGwei(30)

	// Floor 250 + minimum tip 25: 274 cannot be mined, 275 can.
	err := pool.addRemoteSync(dynamicFeeTx(0, 100_000, floorGwei(274), tip, key))
	if !errors.Is(err, txpool.ErrUnderpriced) {
		t.Fatalf("fee cap 274 gwei: err %v, want ErrUnderpriced", err)
	}
	if err := pool.addRemoteSync(dynamicFeeTx(0, 100_000, floorGwei(275), tip, key)); err != nil {
		t.Fatalf("fee cap 275 gwei refused: %v", err)
	}
	// Legacy transactions pay their gas price as both cap and tip.
	if err := pool.addRemoteSync(pricedTransaction(1, 100_000, floorGwei(260), key)); !errors.Is(err, txpool.ErrUnderpriced) {
		t.Fatalf("legacy 260 gwei: err %v, want ErrUnderpriced", err)
	}
}

func TestBaseFeeFloorAdmissionFollowsDip(t *testing.T) {
	t.Parallel()
	pool := setupFloorPool(t, true)
	setStrandedBaseFee(pool, floorGwei(200))
	key, _ := fundedKey(t, pool)

	// A producer below the floor sets the price right now: 225 can be mined.
	if err := pool.addRemoteSync(dynamicFeeTx(0, 100_000, floorGwei(225), floorGwei(25), key)); err != nil {
		t.Fatalf("fee cap 225 gwei refused during a dip to 200: %v", err)
	}
}

func TestBaseFeeFloorShadowAdmission(t *testing.T) {
	t.Parallel()
	pool := setupFloorPool(t, false)
	key, _ := fundedKey(t, pool)

	if err := pool.addRemoteSync(dynamicFeeTx(0, 100_000, floorGwei(100), floorGwei(30), key)); err != nil {
		t.Fatalf("disabled floor refused a transaction: %v", err)
	}
}

// addBelowFloorChain adds nonces 0..2 from key, nonce 1 below the floor.
func addBelowFloorChain(t *testing.T, pool *LegacyPool) common.Address {
	t.Helper()
	key, addr := fundedKey(t, pool)

	// Add before the floor is known, as during a dip.
	pool.mu.Lock()
	learned := pool.floor.floor
	pool.floor.floor = nil
	pool.mu.Unlock()

	tip := floorGwei(30)
	txs := []*types.Transaction{
		dynamicFeeTx(0, 100_000, floorGwei(400), tip, key),
		dynamicFeeTx(1, 100_000, floorGwei(240), tip, key),
		dynamicFeeTx(2, 100_000, floorGwei(400), tip, key),
	}
	for _, err := range pool.addRemotesSync(txs) {
		if err != nil {
			t.Fatalf("failed to add chain: %v", err)
		}
	}
	pool.mu.Lock()
	pool.floor.floor = learned
	pool.mu.Unlock()
	return addr
}

func TestBaseFeeFloorSweep(t *testing.T) {
	t.Parallel()
	pool := setupFloorPool(t, true)
	addr := addBelowFloorChain(t, pool)

	// A confirmed floor sweeps on the next reorg run.
	pool.mu.Lock()
	pool.floorSweepDue = true
	pool.mu.Unlock()
	<-pool.requestReset(nil, nil)

	pending, queued := accountCounts(pool, addr)
	if pending != 1 || queued != 1 {
		t.Fatalf("pending %d queued %d, want 1 and 1: nonce 1 swept, nonce 2 waits for a replacement", pending, queued)
	}
	pool.mu.RLock()
	defer pool.mu.RUnlock()
	if pool.floorSweepDue {
		t.Fatal("sweep still due after the reorg run")
	}
}

func TestBaseFeeFloorShadowSweep(t *testing.T) {
	t.Parallel()
	pool := setupFloorPool(t, false)
	addr := addBelowFloorChain(t, pool)

	pool.mu.Lock()
	pool.sweepBelowFloor()
	pool.mu.Unlock()

	if pending, queued := accountCounts(pool, addr); pending != 3 || queued != 0 {
		t.Fatalf("disabled floor swept: pending %d queued %d", pending, queued)
	}
}

// TestBaseFeeFloorStrandedDuringRise checks the stranded eviction does not
// drop transactions that pay the floor while demand lifts the fee above it.
func TestBaseFeeFloorStrandedDuringRise(t *testing.T) {
	t.Parallel()
	pool := setupFloorPool(t, true)
	pool.config.StrandedLifetime = time.Millisecond
	key, addr := fundedKey(t, pool)
	if err := pool.addRemoteSync(dynamicFeeTx(0, 100_000, floorGwei(300), floorGwei(30), key)); err != nil {
		t.Fatalf("failed to add: %v", err)
	}
	setStrandedBaseFee(pool, floorGwei(400))

	pool.mu.Lock()
	now := time.Now()
	pool.evictStranded(now)
	pool.evictStranded(now.Add(time.Hour))
	pool.mu.Unlock()

	if pending, _ := accountCounts(pool, addr); pending != 1 {
		t.Fatalf("pending %d, want 1: a 300 gwei cap pays the 250 floor once the rise ends", pending)
	}
}

// floorTestChain serves real headers to the pool, like core.BlockChain does.
type floorTestChain struct {
	*testBlockChain
	headers *floorChain
}

func (c *floorTestChain) GetHeader(hash common.Hash, number uint64) *types.Header {
	return c.headers.header(hash, number)
}

// TestBaseFeeFloorPoolLearnsFromHeaders drives the pool's own header reads:
// the floor is learned and a sweep is scheduled.
func TestBaseFeeFloorPoolLearnsFromHeaders(t *testing.T) {
	t.Parallel()
	pool, _ := setupPoolWithConfig(eip1559Config)
	t.Cleanup(func() { pool.Close() })

	c := newFloorChain()
	c.extendDrift(5, 240)
	c.extendN(floorRunLength+1, floorGwei(250))

	pool.mu.Lock()
	defer pool.mu.Unlock()
	pool.chain = &floorTestChain{testBlockChain: pool.chain.(*testBlockChain), headers: c}
	pool.updateFloor(c.headers[3])
	if pool.floor.floor != nil || pool.floorSweepDue {
		t.Fatalf("floor %v sweep %v before any flat run", pool.floor.floor, pool.floorSweepDue)
	}
	pool.updateFloor(c.head())
	if pool.floor.floor == nil || pool.floor.floor.Cmp(floorGwei(250)) != 0 || !pool.floorSweepDue {
		t.Fatalf("floor %v sweep %v, want 250 gwei and a sweep", pool.floor.floor, pool.floorSweepDue)
	}
}

// TestBaseFeeFloorHeaderFallsBackToBlocks checks chains without GetHeader.
func TestBaseFeeFloorHeaderFallsBackToBlocks(t *testing.T) {
	t.Parallel()
	pool, _ := setupPoolWithConfig(eip1559Config)
	t.Cleanup(func() { pool.Close() })
	if h := pool.floorHeader(common.Hash{}, 0); h == nil {
		t.Fatal("no header from GetBlock")
	}
}

// countingHeaders wraps a chain's header reads with a counter.
func countingHeaders(c *floorChain, reads *int) headerFn {
	return func(hash common.Hash, number uint64) *types.Header {
		*reads++
		return c.header(hash, number)
	}
}

// TestFloorTrackerWindowSlides checks the window keeps the newest blocks when
// heads arrive one by one.
func TestFloorTrackerWindowSlides(t *testing.T) {
	t.Parallel()
	c := newFloorChain()
	c.extendDrift(floorWindow+3, 200)
	var tr floorTracker
	c.follow(&tr, 0)
	if len(tr.recent) != floorWindow || tr.recent[0].number != 3 || tr.recent[floorWindow-1].hash != c.head().Hash() {
		t.Fatalf("window holds %d blocks from %d, want %d from 3", len(tr.recent), tr.recent[0].number, floorWindow)
	}
}

// TestFloorTrackerHeaderReads checks the header reads stay bounded: one per
// new head, and one window after a gap.
func TestFloorTrackerHeaderReads(t *testing.T) {
	t.Parallel()
	c := newFloorChain()
	c.extendDrift(floorWindow+10, 200)
	var tr floorTracker
	c.follow(&tr, 0)

	reads := 0
	c.extend(floorGwei(250))
	tr.update(c.head(), countingHeaders(c, &reads))
	if reads != 1 {
		t.Fatalf("%d header reads for one new head, want 1", reads)
	}

	reads = 0
	c.extendDrift(2*floorWindow, 300)
	tr.update(c.head(), countingHeaders(c, &reads))
	if reads != floorWindow || len(tr.recent) != floorWindow {
		t.Fatalf("%d header reads and %d blocks after a gap, want %d and %d", reads, len(tr.recent), floorWindow, floorWindow)
	}
}

// TestScanFloorEdges checks the startup scan stops at genesis and at a
// missing parent without inventing a floor.
func TestScanFloorEdges(t *testing.T) {
	t.Parallel()
	c := newFloorChain()
	c.extendDrift(10, 200)
	// 9 parents, then the parent of genesis, which does not exist.
	reads := 0
	if floor, _ := scanFloor(countingHeaders(c, &reads), c.head(), floorLookback); floor != nil || reads != 10 {
		t.Fatalf("scan to genesis: floor %v after %d reads, want none after 10", floor, reads)
	}

	gap := newFloorChain()
	gap.extendN(5, floorGwei(250))
	missing := func(hash common.Hash, number uint64) *types.Header {
		if number < 3 {
			return nil
		}
		return gap.header(hash, number)
	}
	if floor, _ := scanFloor(missing, gap.head(), floorLookback); floor != nil {
		t.Fatalf("scan past a missing parent found floor %v", floor)
	}
}

// TestBaseFeeFloorSweepReleasesAccounts checks a sweep releases the account
// reservation and counts the swept transactions. It must not run in parallel:
// it reads deltas of process-global meters that other sweep tests also mark.
func TestBaseFeeFloorSweepReleasesAccounts(t *testing.T) {
	pool := setupFloorPool(t, true)
	key, addr := fundedKey(t, pool)

	pool.mu.Lock()
	learned := pool.floor.floor
	pool.floor.floor = nil
	pool.mu.Unlock()
	if err := pool.addRemoteSync(dynamicFeeTx(0, 100_000, floorGwei(240), floorGwei(30), key)); err != nil {
		t.Fatalf("failed to add: %v", err)
	}
	// Healthy transactions keep the priced list from reheaping on one removal.
	otherKey, _ := fundedKey(t, pool)
	for nonce := uint64(0); nonce < 8; nonce++ {
		if err := pool.addRemoteSync(dynamicFeeTx(nonce, 100_000, floorGwei(400), floorGwei(30), otherKey)); err != nil {
			t.Fatalf("failed to add healthy tx: %v", err)
		}
	}

	sweptBefore := floorSweptMeter.Snapshot().Count()
	pool.mu.Lock()
	pool.floor.floor = learned
	stalesBefore := pool.priced.stales.Load()
	pool.sweepBelowFloor()
	stales := pool.priced.stales.Load() - stalesBefore
	pool.mu.Unlock()

	if got := floorSweptMeter.Snapshot().Count() - sweptBefore; got != 1 {
		t.Fatalf("swept meter %d, want 1", got)
	}
	if stales != 1 {
		t.Fatalf("priced list stales grew by %d, want 1 for the swept transaction", stales)
	}
	// The account was released: holding it again for a new transaction works.
	if err := pool.addRemoteSync(dynamicFeeTx(0, 100_000, floorGwei(300), floorGwei(30), key)); err != nil {
		t.Fatalf("swept account refused a new transaction: %v", err)
	}
	if pending, _ := accountCounts(pool, addr); pending != 1 {
		t.Fatalf("pending %d after re-adding to the swept account, want 1", pending)
	}
}

// TestBaseFeeFloorStrandedBelowFloor checks the stranded eviction still drops
// a head that cannot pay the floor when the floor is enabled.
func TestBaseFeeFloorStrandedBelowFloor(t *testing.T) {
	t.Parallel()
	pool := setupFloorPool(t, true)
	pool.config.StrandedLifetime = time.Millisecond
	key, addr := fundedKey(t, pool)

	pool.mu.Lock()
	pool.floor.floor = nil
	pool.mu.Unlock()
	if err := pool.addRemoteSync(dynamicFeeTx(0, 100_000, floorGwei(240), floorGwei(30), key)); err != nil {
		t.Fatalf("failed to add: %v", err)
	}
	pool.mu.Lock()
	pool.floor.floor = floorGwei(250)
	now := time.Now()
	pool.evictStranded(now)
	pool.evictStranded(now.Add(time.Hour))
	pool.mu.Unlock()

	if pending, _ := accountCounts(pool, addr); pending != 0 {
		t.Fatalf("pending %d, want the 240 gwei head evicted below the 250 floor", pending)
	}
}

// TestFloorTrackerThresholdUsesNextFee checks a fee that falls further next
// block lowers the threshold below the floor and without one, but never at or
// above the floor, where producers hold it and the plain formula on a node that
// does not produce predicts below it.
func TestFloorTrackerThresholdUsesNextFee(t *testing.T) {
	t.Parallel()
	c := newFloorChain()
	c.extendN(floorRunLength+1, floorGwei(250))
	var tr floorTracker
	c.follow(&tr, 0)

	if got := tr.threshold(c.head(), floorGwei(246)); got.Cmp(floorGwei(250)) != 0 {
		t.Fatalf("threshold %v at the floor, want 250 gwei: the next fee must be ignored", got)
	}
	c.extend(floorGwei(238))
	tr.update(c.head(), c.header)
	if got := tr.threshold(c.head(), floorGwei(234)); got.Cmp(floorGwei(234)) != 0 {
		t.Fatalf("threshold %v during a falling dip, want the 234 gwei next fee", got)
	}
	if got := tr.threshold(c.head(), floorGwei(240)); got.Cmp(floorGwei(238)) != 0 {
		t.Fatalf("threshold %v during a dip that rises next, want the 238 gwei head", got)
	}

	drift := newFloorChain()
	drift.extendDrift(50, 100)
	var none floorTracker
	drift.follow(&none, 0)
	if got := none.threshold(drift.head(), floorGwei(98)); got.Cmp(floorGwei(98)) != 0 {
		t.Fatalf("fallback %v with a falling fee, want the 98 gwei next fee", got)
	}
	if got := none.threshold(drift.head(), floorGwei(150)); got.Cmp(floorGwei(100)) != 0 {
		t.Fatalf("fallback %v with a rising fee, want the window low of 100 gwei", got)
	}
}

// TestFloorTrackerReorgDropsOrphanedFloor checks a floor whose confirming
// block was reorged out is forgotten when the kept blocks do not confirm it.
func TestFloorTrackerReorgDropsOrphanedFloor(t *testing.T) {
	t.Parallel()
	c := newFloorChain()
	c.extendDrift(10, 200)
	c.extendN(floorRunLength+1, floorGwei(300))
	var tr floorTracker
	if confirmed := c.follow(&tr, 0); len(confirmed) != 1 || tr.floor.Cmp(floorGwei(300)) != 0 {
		t.Fatalf("setup: confirmed at %v floor %v, want one 300 gwei confirmation", confirmed, tr.floor)
	}

	fork := newFloorChain()
	fork.salt = 1
	for _, h := range c.headers[:len(c.headers)-2] {
		fork.headers = append(fork.headers, h)
		fork.byHash[h.Hash()] = h
	}
	fork.extend(floorGwei(301))
	tr.update(fork.head(), fork.header)
	if tr.floor != nil {
		t.Fatalf("floor %v kept after its confirming block was reorged out", tr.floor)
	}

	// A reorg that keeps a full run confirms the floor again at once.
	long := newFloorChain()
	long.extendN(floorRunLength+5, floorGwei(250))
	var kept floorTracker
	long.follow(&kept, 0)
	side := newFloorChain()
	side.salt = 1
	for _, h := range long.headers[:len(long.headers)-1] {
		side.headers = append(side.headers, h)
		side.byHash[h.Hash()] = h
	}
	side.extend(floorGwei(251))
	kept.update(side.head(), side.header)
	if kept.floor == nil || kept.floor.Cmp(floorGwei(250)) != 0 {
		t.Fatalf("floor %v after a reorg that keeps the run, want 250 gwei", kept.floor)
	}
}

// TestFloorTrackerInitFindsRunAcrossWindowEdge checks the startup scan finds a
// run that starts before the window and ends inside it, instead of an older
// floor further back.
func TestFloorTrackerInitFindsRunAcrossWindowEdge(t *testing.T) {
	t.Parallel()
	c := newFloorChain()
	c.extendN(floorRunLength+5, floorGwei(300))
	c.extendDrift(20, 400)
	c.extendN(floorRunLength+8, floorGwei(250))
	c.extendDrift(floorWindow-10, 260) // the window holds only the last 10 blocks of the 250 run

	var tr floorTracker
	tr.init(c.head(), c.header, true)
	if tr.floor == nil || tr.floor.Cmp(floorGwei(250)) != 0 {
		t.Fatalf("startup floor %v, want the 250 gwei run across the window edge", tr.floor)
	}
}

// TestBaseFeeFloorErrorIsFinal checks a floor refusal still counts as
// underpriced for the tx fetcher, and carries its own error for RPC callers.
func TestBaseFeeFloorErrorIsFinal(t *testing.T) {
	t.Parallel()
	pool := setupFloorPool(t, true)
	key, _ := fundedKey(t, pool)
	err := pool.addRemoteSync(dynamicFeeTx(0, 100_000, floorGwei(274), floorGwei(30), key))
	if !errors.Is(err, ErrBelowBaseFeeFloor) || !errors.Is(err, txpool.ErrUnderpriced) {
		t.Fatalf("err %v, want ErrBelowBaseFeeFloor wrapping ErrUnderpriced", err)
	}
}

// TestBaseFeeFloorSweepNotAnnounced checks a transaction promoted and swept in
// the same reorg run is not announced to peers.
func TestBaseFeeFloorSweepNotAnnounced(t *testing.T) {
	t.Parallel()
	pool := setupFloorPool(t, true)
	key, _ := fundedKey(t, pool)
	tip := floorGwei(30)

	// Nonce 1 is below the floor and waits for nonce 0, added before the
	// floor is known.
	pool.mu.Lock()
	learned := pool.floor.floor
	pool.floor.floor = nil
	pool.mu.Unlock()
	below := dynamicFeeTx(1, 100_000, floorGwei(240), tip, key)
	if err := pool.addRemoteSync(below); err != nil {
		t.Fatalf("failed to add nonce 1: %v", err)
	}

	// Nonce 0 arrives and the floor is confirmed before the same reorg run.
	events := make(chan core.NewTxsEvent, 4)
	sub := pool.SubscribeTransactions(events, false)
	defer sub.Unsubscribe()
	above := dynamicFeeTx(0, 100_000, floorGwei(400), tip, key)
	pool.mu.Lock()
	if _, err := pool.enqueueTx(above.Hash(), above, true); err != nil {
		pool.mu.Unlock()
		t.Fatalf("failed to queue nonce 0: %v", err)
	}
	pool.floor.floor = learned
	pool.floorSweepDue = true
	pool.mu.Unlock()
	<-pool.requestReset(nil, nil)

	select {
	case ev := <-events:
		if len(ev.Txs) != 1 || ev.Txs[0].Hash() != above.Hash() {
			t.Fatalf("announced %d txs, want only nonce 0", len(ev.Txs))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no announcement for nonce 0")
	}
	if pool.Get(below.Hash()) != nil {
		t.Fatal("nonce 1 below the floor was not swept")
	}
}

// TestFloorTrackerInitSkipsScanWhenNotEnforced checks the long startup scan
// only runs when the floor is enforced: shadow mode learns from the window.
func TestFloorTrackerInitSkipsScanWhenNotEnforced(t *testing.T) {
	t.Parallel()
	c := newFloorChain()
	c.extendN(floorRunLength+1, floorGwei(250))
	c.extendDrift(floorWindow+100, 260)

	reads := 0
	var tr floorTracker
	tr.init(c.head(), countingHeaders(c, &reads), false)
	if tr.floor != nil || reads > floorWindow {
		t.Fatalf("floor %v after %d header reads, want none within %d reads", tr.floor, reads, floorWindow)
	}
}

// TestBaseFeeFloorInitScanFollowsFlag checks the pool runs the startup scan
// back past the window only when the floor is enforced.
func TestBaseFeeFloorInitScanFollowsFlag(t *testing.T) {
	t.Parallel()
	c := newFloorChain()
	c.extendN(floorRunLength+1, floorGwei(250))
	c.extendDrift(floorWindow+100, 260)

	for _, enforce := range []bool{false, true} {
		statedb, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
		chain := &floorTestChain{testBlockChain: newTestBlockChain(eip1559Config, 10000000, statedb, new(event.Feed)), headers: c}
		config := testTxPoolConfig
		config.BaseFeeFloor = enforce
		pool := New(config, chain)
		if err := pool.Init(config.PriceLimit, c.head(), newReserver()); err != nil {
			t.Fatalf("init: %v", err)
		}
		<-pool.initDoneCh
		pool.mu.RLock()
		floor := pool.floor.floor
		pool.mu.RUnlock()
		pool.Close()

		if enforce && (floor == nil || floor.Cmp(floorGwei(250)) != 0) {
			t.Fatalf("enforced: startup floor %v, want 250 gwei from the scan", floor)
		}
		if !enforce && floor != nil {
			t.Fatalf("shadow: startup floor %v, want none without the scan", floor)
		}
	}
}

// TestBaseFeeFloorSweepQueuedEventNotAnnounced checks a transaction added since
// the last reorg run, waiting in the queued events, is not announced once the
// run sweeps it.
func TestBaseFeeFloorSweepQueuedEventNotAnnounced(t *testing.T) {
	t.Parallel()
	pool := setupFloorPool(t, true)
	key, _ := fundedKey(t, pool)
	tip := floorGwei(30)

	pool.mu.Lock()
	learned := pool.floor.floor
	pool.floor.floor = nil
	pool.mu.Unlock()
	if err := pool.addRemoteSync(dynamicFeeTx(0, 100_000, floorGwei(200), tip, key)); err != nil {
		t.Fatalf("failed to add nonce 0: %v", err)
	}

	// A pending replacement queues its event without a reorg run. The floor is
	// confirmed before the next run.
	events := make(chan core.NewTxsEvent, 4)
	sub := pool.SubscribeTransactions(events, false)
	defer sub.Unsubscribe()
	replacement := dynamicFeeTx(0, 100_000, floorGwei(240), floorGwei(40), key)
	pool.mu.Lock()
	if replaced, err := pool.add(replacement, false); err != nil || !replaced {
		pool.mu.Unlock()
		t.Fatalf("replacement: replaced %v err %v", replaced, err)
	}
	pool.floor.floor = learned
	pool.floorSweepDue = true
	pool.mu.Unlock()
	<-pool.requestReset(nil, nil)

	select {
	case ev := <-events:
		t.Fatalf("announced %d swept txs", len(ev.Txs))
	case <-time.After(200 * time.Millisecond):
	}
	if pool.Get(replacement.Hash()) != nil {
		t.Fatal("replacement below the floor was not swept")
	}
}

// TestFloorTrackerIgnoresHeadWithoutBaseFee checks a head before London is not
// tracked and confirms nothing.
func TestFloorTrackerIgnoresHeadWithoutBaseFee(t *testing.T) {
	t.Parallel()
	c := newFloorChain()
	c.extendN(floorRunLength+1, floorGwei(250))
	var tr floorTracker
	c.follow(&tr, 0)
	if tr.update(&types.Header{Number: big.NewInt(1), Difficulty: common.Big0}, c.header) || len(tr.recent) != len(c.headers) {
		t.Fatalf("head without base fee changed the window: %d blocks, want %d", len(tr.recent), len(c.headers))
	}
}

// TestScanFloorNeedsVaryingGas checks the startup scan, like the tracker, does
// not take a flat run with constant gas used for a floor.
func TestScanFloorNeedsVaryingGas(t *testing.T) {
	t.Parallel()
	c := newFloorChain()
	c.extendDrift(3, 200)
	for i := 0; i < floorRunLength+5; i++ {
		c.extend(floorGwei(250), 80_000_000)
	}
	if floor, _ := scanFloor(c.header, c.head(), floorLookback); floor != nil {
		t.Fatalf("startup scan found floor %v in a constant gas run", floor)
	}
}

// TestBaseFeeFloorAdmissionFollowsFallingDip checks a pool below the floor
// admits what the next block can include while the fee keeps falling.
func TestBaseFeeFloorAdmissionFollowsFallingDip(t *testing.T) {
	t.Parallel()
	pool := setupFloorPool(t, true)
	setStrandedBaseFee(pool, floorGwei(200))
	next := eip1559.CalcBaseFee(pool.chainconfig, pool.currentHead.Load())
	if next.Cmp(floorGwei(200)) >= 0 {
		t.Fatalf("setup: next base fee %v not below the 200 gwei head", next)
	}
	key, _ := fundedKey(t, pool)
	limit := new(big.Int).Add(next, floorGwei(25))

	// Below the floor the fee may still fall: the refusal is temporary.
	below := new(big.Int).Sub(limit, common.Big1)
	if err := pool.addRemoteSync(dynamicFeeTx(0, 100_000, below, floorGwei(25), key)); !errors.Is(err, txpool.ErrUnderpriced) || errors.Is(err, ErrBelowBaseFeeFloor) {
		t.Fatalf("fee cap one wei below next fee + tip: err %v, want a temporary ErrUnderpriced", err)
	}
	if err := pool.addRemoteSync(dynamicFeeTx(0, 100_000, limit, floorGwei(25), key)); err != nil {
		t.Fatalf("fee cap of next fee + tip refused during a falling dip: %v", err)
	}
}

// TestBaseFeeFloorShadowCountsBelow checks shadow mode counts a transaction it
// would refuse. It must not run in parallel: the meter is process-global.
func TestBaseFeeFloorShadowCountsBelow(t *testing.T) {
	pool := setupFloorPool(t, false)
	key, _ := fundedKey(t, pool)
	before := floorBelowMeter.Snapshot().Count()
	if err := pool.addRemoteSync(dynamicFeeTx(0, 100_000, floorGwei(260), floorGwei(30), key)); err != nil {
		t.Fatalf("shadow mode refused: %v", err)
	}
	if got := floorBelowMeter.Snapshot().Count() - before; got != 1 {
		t.Fatalf("below meter moved by %d, want 1", got)
	}
}

// TestBaseFeeFloorSweepWithoutThreshold checks a sweep with no known base fee
// drops nothing.
func TestBaseFeeFloorSweepWithoutThreshold(t *testing.T) {
	t.Parallel()
	pool, _ := setupPoolWithConfig(eip1559Config, func(pool *LegacyPool) { pool.config.BaseFeeFloor = true })
	t.Cleanup(func() { pool.Close() })
	key, _ := fundedKey(t, pool)
	tx := dynamicFeeTx(0, 100_000, floorGwei(1), floorGwei(1), key)
	if err := pool.addRemoteSync(tx); err != nil {
		t.Fatalf("failed to add: %v", err)
	}
	pool.mu.Lock()
	swept := pool.sweepBelowFloor()
	pool.mu.Unlock()
	if swept != 0 || pool.Get(tx.Hash()) == nil {
		t.Fatalf("swept %d without a threshold", swept)
	}
}

// TestBaseFeeFloorSweepKeepsLimit checks a transaction paying exactly the floor
// plus the minimum tip is kept.
func TestBaseFeeFloorSweepKeepsLimit(t *testing.T) {
	t.Parallel()
	pool := setupFloorPool(t, true)
	key, _ := fundedKey(t, pool)
	tx := dynamicFeeTx(0, 100_000, floorGwei(275), floorGwei(30), key)
	if err := pool.addRemoteSync(tx); err != nil {
		t.Fatalf("failed to add: %v", err)
	}
	pool.mu.Lock()
	swept := pool.sweepBelowFloor()
	pool.mu.Unlock()
	if swept != 0 || pool.Get(tx.Hash()) == nil {
		t.Fatalf("swept %d, want the 275 gwei tx kept", swept)
	}
}

// TestBaseFeeFloorResetLearnsFloor checks a pool reset feeds the new head to
// the floor tracker.
func TestBaseFeeFloorResetLearnsFloor(t *testing.T) {
	t.Parallel()
	pool, _ := setupPoolWithConfig(eip1559Config)
	t.Cleanup(func() { pool.Close() })
	c := newFloorChain()
	c.extendDrift(5, 240)
	c.extendN(floorRunLength+1, floorGwei(250))

	pool.mu.Lock()
	pool.chain = &floorTestChain{testBlockChain: pool.chain.(*testBlockChain), headers: c}
	pool.mu.Unlock()
	<-pool.requestReset(nil, c.head())

	pool.mu.RLock()
	defer pool.mu.RUnlock()
	if pool.floor.floor == nil || pool.floor.floor.Cmp(floorGwei(250)) != 0 {
		t.Fatalf("floor %v after a reset to a flat head, want 250 gwei", pool.floor.floor)
	}
}

// TestFloorTrackerConfirmsInsideBatch checks an update over several new blocks
// reports a floor confirmed before its last block, as after a short gap.
func TestFloorTrackerConfirmsInsideBatch(t *testing.T) {
	t.Parallel()
	c := newFloorChain()
	c.extendDrift(3, 200)
	var tr floorTracker
	c.follow(&tr, 0)
	c.extendN(floorRunLength+6, floorGwei(250))
	if !tr.update(c.head(), c.header) || tr.floor == nil || tr.floor.Cmp(floorGwei(250)) != 0 {
		t.Fatalf("batch update did not report the floor confirmed inside it: floor %v", tr.floor)
	}
}

// TestBaseFeeFloorFallbackRefusalIsTemporary checks a refusal while no floor is
// known is a temporary ErrUnderpriced, not the final floor error.
func TestBaseFeeFloorFallbackRefusalIsTemporary(t *testing.T) {
	t.Parallel()
	pool := setupFloorPool(t, true)
	pool.mu.Lock()
	pool.floor.floor = nil
	pool.floor.lowest = floorGwei(250)
	pool.mu.Unlock()
	key, _ := fundedKey(t, pool)
	err := pool.addRemoteSync(dynamicFeeTx(0, 100_000, floorGwei(200), floorGwei(30), key))
	if !errors.Is(err, txpool.ErrUnderpriced) || errors.Is(err, ErrBelowBaseFeeFloor) {
		t.Fatalf("err %v, want a temporary ErrUnderpriced without a confirmed floor", err)
	}
}

// TestBaseFeeFloorMetrics checks the confirm meter and the known gauge follow
// the tracker. It must not run in parallel: the metrics are process-global.
func TestBaseFeeFloorMetrics(t *testing.T) {
	pool, _ := setupPoolWithConfig(eip1559Config)
	t.Cleanup(func() { pool.Close() })
	c := newFloorChain()
	c.extendDrift(5, 240)
	c.extendN(floorRunLength+1, floorGwei(250))

	pool.mu.Lock()
	defer pool.mu.Unlock()
	pool.chain = &floorTestChain{testBlockChain: pool.chain.(*testBlockChain), headers: c}
	floorKnownGauge.Update(1)
	pool.updateFloor(c.headers[3])
	if got := floorKnownGauge.Snapshot().Value(); got != 0 {
		t.Fatalf("known gauge %d before any floor, want 0", got)
	}
	before := floorConfirmMeter.Snapshot().Count()
	pool.updateFloor(c.head())
	if got := floorConfirmMeter.Snapshot().Count() - before; got != 1 {
		t.Fatalf("confirm meter moved by %d, want 1", got)
	}
	if known, floor := floorKnownGauge.Snapshot().Value(), floorGauge.Snapshot().Value(); known != 1 || floor != floorGwei(250).Int64() {
		t.Fatalf("known %d floor %d after a confirmation, want 1 and 250 gwei", known, floor)
	}
}

// TestLowestBaseFee checks the window low, and nil for an empty window.
func TestLowestBaseFee(t *testing.T) {
	t.Parallel()
	if got := lowestBaseFee(nil); got != nil {
		t.Fatalf("lowest of no blocks %v, want nil", got)
	}
	blocks := []floorBlock{{baseFee: floorGwei(3)}, {baseFee: floorGwei(1)}, {baseFee: floorGwei(2)}}
	if got := lowestBaseFee(blocks); got.Cmp(floorGwei(1)) != 0 {
		t.Fatalf("lowest %v, want 1 gwei", got)
	}
}

// TestBaseFeeFloorRevalidateAfterRelock checks the full-pool async path checks
// the floor again after re-taking the lock: a floor confirmed meanwhile refuses
// the tx instead of letting it in after the sweep.
func TestBaseFeeFloorRevalidateAfterRelock(t *testing.T) {
	t.Parallel()
	pool := setupFloorPool(t, true)
	key, _ := fundedKey(t, pool)
	tx := dynamicFeeTx(0, 100_000, floorGwei(260), floorGwei(30), key)

	pool.mu.Lock()
	defer pool.mu.Unlock()
	if err := pool.revalidateAfterRelock(tx, nil, 0); !errors.Is(err, ErrBelowBaseFeeFloor) {
		t.Fatalf("err %v after relock below the floor, want ErrBelowBaseFeeFloor", err)
	}
	above := dynamicFeeTx(0, 100_000, floorGwei(300), floorGwei(30), key)
	if err := pool.revalidateAfterRelock(above, nil, 0); err != nil {
		t.Fatalf("err %v after relock above the floor", err)
	}
	// Paying the floor does not hide a failed validation.
	broke, _ := crypto.GenerateKey()
	unfunded := dynamicFeeTx(0, 100_000, floorGwei(300), floorGwei(30), broke)
	if err := pool.revalidateAfterRelock(unfunded, nil, 0); !errors.Is(err, core.ErrInsufficientFunds) {
		t.Fatalf("err %v for an unfunded sender above the floor, want ErrInsufficientFunds", err)
	}
}

// TestBaseFeeFloorShadowRelockCountsOnce checks shadow mode does not count a tx
// a second time after the relock. It must not run in parallel: the meter is
// process-global.
func TestBaseFeeFloorShadowRelockCountsOnce(t *testing.T) {
	pool := setupFloorPool(t, false)
	key, _ := fundedKey(t, pool)
	tx := dynamicFeeTx(0, 100_000, floorGwei(260), floorGwei(30), key)

	pool.mu.Lock()
	defer pool.mu.Unlock()
	before := floorBelowMeter.Snapshot().Count()
	if err := pool.revalidateAfterRelock(tx, nil, 0); err != nil {
		t.Fatalf("shadow relock refused: %v", err)
	}
	if got := floorBelowMeter.Snapshot().Count() - before; got != 0 {
		t.Fatalf("below meter moved by %d on relock, want 0", got)
	}
}

// TestBaseFeeFloorCheckDoesNotAllocate checks the per-transaction floor check
// reuses the cached next base fee and limit while nothing changes.
func TestBaseFeeFloorCheckDoesNotAllocate(t *testing.T) {
	pool := setupFloorPool(t, true)
	key, _ := fundedKey(t, pool)
	tx := dynamicFeeTx(0, 100_000, floorGwei(300), floorGwei(30), key)

	pool.mu.Lock()
	defer pool.mu.Unlock()
	if err := pool.checkBaseFeeFloor(tx); err != nil {
		t.Fatalf("warm-up: %v", err)
	}
	if allocs := testing.AllocsPerRun(100, func() { _ = pool.checkBaseFeeFloor(tx) }); allocs != 0 {
		t.Fatalf("%v allocations per floor check, want 0", allocs)
	}
}

// TestBaseFeeFloorLimitFollowsTipAndHead checks the cached limit follows a new
// minimum tip and a new head.
func TestBaseFeeFloorLimitFollowsTipAndHead(t *testing.T) {
	t.Parallel()
	pool := setupFloorPool(t, true)

	pool.mu.Lock()
	_, limit := pool.floorLimit()
	if limit.Cmp(floorGwei(275)) != 0 {
		pool.mu.Unlock()
		t.Fatalf("limit %v, want 275 gwei", limit)
	}
	pool.gasTip.Store(uint256.NewInt(30 * params.GWei))
	_, limit = pool.floorLimit()
	pool.mu.Unlock()
	if limit.Cmp(floorGwei(280)) != 0 {
		t.Fatalf("limit %v after a 30 gwei tip, want 280 gwei", limit)
	}

	// A head below the floor: the threshold follows its next base fee.
	setStrandedBaseFee(pool, floorGwei(200))
	pool.mu.Lock()
	defer pool.mu.Unlock()
	next := eip1559.CalcBaseFee(pool.chainconfig, pool.currentHead.Load())
	if threshold, limit := pool.floorLimit(); threshold.Cmp(next) != 0 || limit.Cmp(new(big.Int).Add(next, floorGwei(30))) != 0 {
		t.Fatalf("threshold %v limit %v after a new head, want %v and %v plus 30 gwei", threshold, limit, next, next)
	}
}

// TestFloorTrackerForgetsFloorTurnedOff checks a floor is forgotten once a full
// window runs below it with no block at it, as after producers turn it off,
// and kept while the window still holds blocks at it.
func TestFloorTrackerForgetsFloorTurnedOff(t *testing.T) {
	t.Parallel()
	c := newFloorChain()
	c.extendN(floorRunLength+1, floorGwei(250))
	var tr floorTracker
	c.follow(&tr, 0)

	c.extendDrift(floorWindow-floorRunLength, 200)
	c.follow(&tr, floorRunLength+1)
	if tr.floor == nil {
		t.Fatal("floor forgotten while the window still holds blocks at it")
	}
	c.extendDrift(floorRunLength+1, 210)
	c.follow(&tr, len(c.headers)-floorRunLength-1)
	if tr.floor != nil {
		t.Fatalf("floor %v kept after a full window below it", tr.floor)
	}
	if got := tr.threshold(c.head(), nil); got.Cmp(tr.lowest) != 0 || got.Cmp(floorGwei(250)) >= 0 {
		t.Fatalf("threshold %v without the floor, want the window low %v below 250 gwei", got, tr.lowest)
	}
}

// TestFloorTrackerReorgToFirstBlock checks a reorg back to the oldest tracked
// block also forgets a floor confirmed after it.
func TestFloorTrackerReorgToFirstBlock(t *testing.T) {
	t.Parallel()
	c := newFloorChain()
	c.extendN(floorRunLength+1, floorGwei(250))
	var tr floorTracker
	c.follow(&tr, 0)
	if tr.floor == nil {
		t.Fatal("setup: no floor confirmed")
	}
	fork := newFloorChain()
	fork.salt = 1
	fork.headers = append(fork.headers, c.headers[0])
	fork.byHash[c.headers[0].Hash()] = c.headers[0]
	fork.extendDrift(3, 300)
	tr.update(fork.head(), fork.header)
	if tr.floor != nil {
		t.Fatalf("floor %v kept after a reorg back to the first tracked block", tr.floor)
	}
}

// TestScanFloorRespectsLimit checks the startup scan reads at most limit
// blocks: a run it can only confirm one step later is not found.
func TestScanFloorRespectsLimit(t *testing.T) {
	t.Parallel()
	c := newFloorChain()
	c.extendDrift(3, 200)
	c.extendN(floorRunLength+1, floorGwei(250))
	if floor, _ := scanFloor(c.header, c.head(), floorRunLength-1); floor != nil {
		t.Fatalf("scan limited to %d blocks found floor %v", floorRunLength-1, floor)
	}
	if floor, _ := scanFloor(c.header, c.head(), floorRunLength); floor == nil || floor.Cmp(floorGwei(250)) != 0 {
		t.Fatalf("scan of %d blocks found %v, want 250 gwei", floorRunLength, floor)
	}
}

// TestBaseFeeFloorRefusalCountsUnderpriced checks a floor refusal is counted
// as underpriced. It must not run in parallel: the meter is process-global.
func TestBaseFeeFloorRefusalCountsUnderpriced(t *testing.T) {
	pool := setupFloorPool(t, true)
	key, _ := fundedKey(t, pool)
	before := underpricedTxMeter.Snapshot().Count()
	if err := pool.addRemoteSync(dynamicFeeTx(0, 100_000, floorGwei(260), floorGwei(30), key)); !errors.Is(err, ErrBelowBaseFeeFloor) {
		t.Fatalf("err %v, want ErrBelowBaseFeeFloor", err)
	}
	if got := underpricedTxMeter.Snapshot().Count() - before; got != 1 {
		t.Fatalf("underpriced meter moved by %d, want 1", got)
	}
}

// TestBaseFeeFloorNoSweepWhenNotDue checks a reorg run without a confirmed
// floor announces promoted txs and does not sweep. It must not run in
// parallel: the sweepable gauge is process-global.
func TestBaseFeeFloorNoSweepWhenNotDue(t *testing.T) {
	pool := setupFloorPool(t, false)
	addBelowFloorChain(t, pool)

	events := make(chan core.NewTxsEvent, 4)
	sub := pool.SubscribeTransactions(events, false)
	defer sub.Unsubscribe()
	key, _ := fundedKey(t, pool)
	tx := dynamicFeeTx(0, 100_000, floorGwei(300), floorGwei(30), key)
	floorSweepableGauge.Update(-1)
	// Queue it directly, so the reorg run itself promotes it.
	pool.mu.Lock()
	if _, err := pool.enqueueTx(tx.Hash(), tx, true); err != nil {
		pool.mu.Unlock()
		t.Fatalf("failed to queue: %v", err)
	}
	pool.mu.Unlock()
	<-pool.requestReset(nil, nil)

	select {
	case ev := <-events:
		if len(ev.Txs) != 1 || ev.Txs[0].Hash() != tx.Hash() {
			t.Fatalf("announced %d txs, want the new one", len(ev.Txs))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("promoted tx not announced")
	}
	if got := floorSweepableGauge.Snapshot().Value(); got != -1 {
		t.Fatalf("sweepable gauge set to %d without a confirmed floor", got)
	}
}

// TestFloorTrackerKeepsFloorOnPartialWindow checks a floor is not forgotten on
// a window that is not full yet, such as a short chain after startup.
func TestFloorTrackerKeepsFloorOnPartialWindow(t *testing.T) {
	t.Parallel()
	c := newFloorChain()
	c.extendDrift(10, 200)
	tr := floorTracker{floor: floorGwei(250)}
	c.follow(&tr, 0)
	if tr.floor == nil {
		t.Fatal("floor forgotten on a partial window")
	}
}

// TestFloorTrackerIgnoresFlatFeeBelowMin checks a flat fee below
// floorMinBaseFee does not confirm a floor: there the formula's decrease
// rounds to zero, so a quiet chain without a producer floor also goes flat.
func TestFloorTrackerIgnoresFlatFeeBelowMin(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		fee  int64
		want bool
	}{
		{7, false},
		{floorMinBaseFee - 1, false},
		{floorMinBaseFee, true},
	} {
		c := newFloorChain()
		c.extendDrift(3, 240)
		c.extendN(floorRunLength+2, big.NewInt(tc.fee))

		var tr floorTracker
		if got := len(c.follow(&tr, 0)) > 0; got != tc.want {
			t.Errorf("fee %d wei: tracker confirmed %v, want %v", tc.fee, got, tc.want)
		}
		if floor, _ := scanFloor(c.header, c.head(), floorLookback); (floor != nil) != tc.want {
			t.Errorf("fee %d wei: scan found %v, want found %v", tc.fee, floor, tc.want)
		}
	}
}

// TestBaseFeeFloorSweepDemotedNotAnnounced checks a transaction promoted in
// the same run as a sweep, and demoted again because the sweep removed a lower
// nonce, is not announced as pending.
func TestBaseFeeFloorSweepDemotedNotAnnounced(t *testing.T) {
	t.Parallel()
	pool := setupFloorPool(t, true)
	key, addr := fundedKey(t, pool)
	tip := floorGwei(30)

	// Nonce 0 is below the floor, added before the floor is known.
	pool.mu.Lock()
	learned := pool.floor.floor
	pool.floor.floor = nil
	pool.mu.Unlock()
	below := dynamicFeeTx(0, 100_000, floorGwei(240), tip, key)
	if err := pool.addRemoteSync(below); err != nil {
		t.Fatalf("failed to add nonce 0: %v", err)
	}

	events := make(chan core.NewTxsEvent, 4)
	sub := pool.SubscribeTransactions(events, false)
	defer sub.Unsubscribe()
	// Nonce 1 is queued and promoted by the run that also sweeps nonce 0.
	above := dynamicFeeTx(1, 100_000, floorGwei(400), tip, key)
	pool.mu.Lock()
	if _, err := pool.enqueueTx(above.Hash(), above, true); err != nil {
		pool.mu.Unlock()
		t.Fatalf("failed to queue nonce 1: %v", err)
	}
	pool.floor.floor = learned
	pool.floorSweepDue = true
	pool.mu.Unlock()
	<-pool.requestReset(nil, nil)

	select {
	case ev := <-events:
		t.Fatalf("announced %d txs, want none: nonce 1 went back to the queue", len(ev.Txs))
	case <-time.After(300 * time.Millisecond):
	}
	if pending, queued := accountCounts(pool, addr); pending != 0 || queued != 1 {
		t.Fatalf("pending %d queued %d, want 0 and 1", pending, queued)
	}
}

// TestBaseFeeFloorTipRaiseSweeps checks raising the minimum tip at runtime
// sweeps transactions below the new floor-plus-tip limit.
func TestBaseFeeFloorTipRaiseSweeps(t *testing.T) {
	t.Parallel()
	pool := setupFloorPool(t, true)
	key, _ := fundedKey(t, pool)
	low := dynamicFeeTx(0, 100_000, floorGwei(280), floorGwei(50), key)
	high := dynamicFeeTx(1, 100_000, floorGwei(300), floorGwei(50), key)
	if errs := pool.addRemotesSync([]*types.Transaction{low, high}); errs[0] != nil || errs[1] != nil {
		t.Fatalf("failed to add: %v", errs)
	}
	// Floor 250 + tip 40 = 290: fee cap 280 can no longer be mined.
	pool.SetGasTip(floorGwei(40))
	if pool.Get(low.Hash()) != nil {
		t.Fatal("fee cap 280 kept above the new limit")
	}
	if pool.Get(high.Hash()) == nil {
		t.Fatal("fee cap 300 swept")
	}
}

// TestBaseFeeFloorTipRaiseNeedsFloor checks a tip raise does not sweep against
// the fallback threshold: without a confirmed floor the fee may still fall.
func TestBaseFeeFloorTipRaiseNeedsFloor(t *testing.T) {
	t.Parallel()
	pool := setupFloorPool(t, true)
	pool.mu.Lock()
	pool.floor.floor, pool.floor.lowest = nil, floorGwei(250)
	_, limit := pool.floorLimit()
	pool.mu.Unlock()
	// Just above the fallback limit now, below it after the tip rises by 15.
	fee := new(big.Int).Add(limit, floorGwei(1))
	key, _ := fundedKey(t, pool)
	tx := dynamicFeeTx(0, 100_000, fee, floorGwei(50), key)
	if err := pool.addRemoteSync(tx); err != nil {
		t.Fatalf("failed to add fee cap %v: %v", fee, err)
	}
	pool.SetGasTip(floorGwei(40))
	if pool.Get(tx.Hash()) == nil {
		t.Fatal("tip raise swept without a confirmed floor")
	}
}

// TestBaseFeeFloorSweepMarksStaleOnce checks the sweep tells the priced list
// about all its removals at once.
func TestBaseFeeFloorSweepMarksStaleOnce(t *testing.T) {
	t.Parallel()
	pool := setupFloorPool(t, true)
	var txs []*types.Transaction
	for i := 0; i < 9; i++ {
		key, _ := fundedKey(t, pool)
		txs = append(txs, dynamicFeeTx(0, 100_000, floorGwei(400), floorGwei(30), key))
	}
	if errs := pool.addRemotesSync(txs); slices.ContainsFunc(errs, func(err error) bool { return err != nil }) {
		t.Fatalf("failed to add: %v", errs)
	}
	addBelowFloorChain(t, pool)

	pool.mu.Lock()
	defer pool.mu.Unlock()
	pool.priced.stales.Store(0)
	if n := pool.sweepBelowFloor(); n != 1 {
		t.Fatalf("swept %d, want 1", n)
	}
	// One stale entry among 11 left is below a quarter: no reheap yet.
	if got := pool.priced.stales.Load(); got != 1 {
		t.Fatalf("priced list has %d stale entries, want 1", got)
	}
}

// TestBaseFeeFloorGauges checks the gauges read 0 after startup and after the
// floor is forgotten. It must not run in parallel: the gauges are
// process-global.
func TestBaseFeeFloorGauges(t *testing.T) {
	floorGauge.Update(-1)
	floorKnownGauge.Update(-1)
	pool, _ := setupPoolWithConfig(eip1559Config)
	t.Cleanup(func() { pool.Close() })
	if known, floor := floorKnownGauge.Snapshot().Value(), floorGauge.Snapshot().Value(); known != 0 || floor != 0 {
		t.Fatalf("known %d floor %d after startup, want 0 and 0", known, floor)
	}

	pool.mu.Lock()
	defer pool.mu.Unlock()
	pool.floor.floor = floorGwei(250)
	pool.updateFloorGauges()
	pool.floor.floor = nil
	pool.updateFloorGauges()
	if known, floor := floorKnownGauge.Snapshot().Value(), floorGauge.Snapshot().Value(); known != 0 || floor != 0 {
		t.Fatalf("known %d floor %d after the floor was forgotten, want 0 and 0", known, floor)
	}
}

// TestBaseFeeFloorShadowSweepableIsCurrent checks shadow mode reports how many
// transactions a sweep would drop now, not a total that grows with every
// confirmation. It must not run in parallel: the gauge is process-global.
func TestBaseFeeFloorShadowSweepableIsCurrent(t *testing.T) {
	pool := setupFloorPool(t, false)
	addBelowFloorChain(t, pool)

	pool.mu.Lock()
	defer pool.mu.Unlock()
	for i := 0; i < 3; i++ {
		pool.sweepBelowFloor()
	}
	if got := floorSweepableGauge.Snapshot().Value(); got != 1 {
		t.Fatalf("sweepable %d after three confirmations, want 1", got)
	}
}

// TestBaseFeeFloorIsPending checks isPending matches the transaction itself,
// not another one with the same nonce.
func TestBaseFeeFloorIsPending(t *testing.T) {
	t.Parallel()
	pool := setupFloorPool(t, true)
	key, _ := fundedKey(t, pool)
	tx := dynamicFeeTx(0, 100_000, floorGwei(400), floorGwei(30), key)
	if err := pool.addRemoteSync(tx); err != nil {
		t.Fatalf("failed to add: %v", err)
	}
	other := dynamicFeeTx(0, 100_000, floorGwei(500), floorGwei(40), key)
	queued := dynamicFeeTx(5, 100_000, floorGwei(400), floorGwei(30), key)

	pool.mu.Lock()
	defer pool.mu.Unlock()
	if !pool.isPending(tx) {
		t.Fatal("pending tx not reported pending")
	}
	if pool.isPending(other) {
		t.Fatal("tx with the same nonce but another hash reported pending")
	}
	if pool.isPending(queued) {
		t.Fatal("tx not in the pool reported pending")
	}
}
