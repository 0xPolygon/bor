package fetcher

import (
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
)

// silentWitnessFetcher sends a witness request that is never answered.
func silentWitnessFetcher(common.Hash, chan *eth.Response) (*eth.Request, error) {
	return &eth.Request{Peer: "other"}, nil
}

// heldAnnounce builds an announce of origin holding a header of size bytes,
// charged to the fetcher's counters. Caller runs on the loop goroutine.
func heldAnnounce(f *BlockFetcher, origin string, hash common.Hash, size uint64) *blockAnnounce {
	a := &blockAnnounce{origin: origin, hash: hash, countCharged: true}
	f.announces[origin]++
	f.chargeHeaderLocked(a, size)

	return a
}

// resetStates empties the announce and header state a test built by hand.
func resetStates(f *BlockFetcher) {
	f.announces = make(map[string]int)
	f.peerHeaderBytes = make(map[string]uint64)
	f.headerBytes = 0
	f.fetching = make(map[common.Hash]*blockAnnounce)
	f.fetched = make(map[common.Hash][]*blockAnnounce)
	f.completing = make(map[common.Hash]*blockAnnounce)
	f.queued = make(map[common.Hash]*blockOrHeaderInject)
}

// A header-only op is charged its header size, and an attached witness adds
// its own retained size.
func TestRetainedSizeHeaderAndWitness(t *testing.T) {
	header := &types.Header{Number: big.NewInt(1), Difficulty: big.NewInt(1), Extra: make([]byte, 500)}
	if have, want := retainedSize(&blockOrHeaderInject{header: header}), uint64(header.Size()); have != want {
		t.Fatalf("header-only op: have %d, want %d", have, want)
	}

	block := types.NewBlockWithHeader(header)
	witness := &stateless.Witness{
		Headers: []*types.Header{{Number: big.NewInt(0), Difficulty: big.NewInt(1)}},
		State:   map[string]struct{}{"node": {}},
		Codes:   map[string]struct{}{"code": {}},
	}
	bare := retainedSize(&blockOrHeaderInject{block: block})
	with := retainedSize(&blockOrHeaderInject{block: block, witness: witness})
	if want := bare + witnessRetainedSize(witness); with != want || with <= bare {
		t.Fatalf("op with witness: have %d, want %d (without witness %d)", with, want, bare)
	}
}

// Blocks ahead of the head are measured from head+1; blocks at or below the
// head rank with head+1, at distance 0.
func TestQueueRankLockedDistance(t *testing.T) {
	f := &BlockFetcher{queues: map[string]int{"p": 3}}
	block := func(n int64) *blockOrHeaderInject {
		return &blockOrHeaderInject{origin: "p", block: types.NewBlockWithHeader(&types.Header{Number: big.NewInt(n)}), retained: 7}
	}
	tests := []struct {
		number int64
		want   queueRank
	}{
		{100, queueRank{dist: 0, peerEntries: 3, size: 7}},
		{97, queueRank{dist: 0, peerEntries: 3, size: 7}},
		{101, queueRank{dist: 0, peerEntries: 3, size: 7}},
		{102, queueRank{dist: 1, peerEntries: 3, size: 7}},
		{104, queueRank{dist: 3, peerEntries: 3, size: 7}},
	}
	for _, tt := range tests {
		if have := f.queueRankLocked(block(tt.number), 100); have != tt.want {
			t.Errorf("number %d at head 100: have %+v, want %+v", tt.number, have, tt.want)
		}
	}
}

// When evicting one held header frees exactly the room needed, only that one
// is evicted.
func TestHeaderVictimsExactFit(t *testing.T) {
	tester := newConfiguredTester(false, func(f *BlockFetcher) { f.SetLimits(Limits{HeaderBytes: 200}) })
	defer tester.fetcher.Stop()

	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		defer resetStates(f)

		for i := byte(1); i <= 2; i++ {
			hash := common.Hash{i}
			f.fetched[hash] = []*blockAnnounce{heldAnnounce(f, "a", hash, 100)}
		}
		victims, fits := f.headerVictimsLocked("b", 100)
		if !fits || len(victims) != 1 || victims[0].headerBytes != 100 {
			t.Errorf("exact fit: fits=%v, %d victims, want one victim of 100 bytes", fits, len(victims))
		}
	})
}

// The heaviest origin loses its largest header first.
func TestHeaderVictimsLargestFirst(t *testing.T) {
	tester := newConfiguredTester(false, func(f *BlockFetcher) { f.SetLimits(Limits{HeaderBytes: 200}) })
	defer tester.fetcher.Stop()

	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		defer resetStates(f)

		small, large := common.Hash{1}, common.Hash{2}
		f.fetched[small] = []*blockAnnounce{heldAnnounce(f, "a", small, 50)}
		f.completing[large] = heldAnnounce(f, "a", large, 150)

		victims, fits := f.headerVictimsLocked("b", 100)
		if !fits || len(victims) != 1 || victims[0].hash != large {
			t.Errorf("fits=%v, %d victims, want only the 150-byte header", fits, len(victims))
		}
	})
}

// An origin whose charged headers can't be evicted (its block is already
// queued) is skipped, and the next heaviest origin gives up a header.
func TestHeaderVictimsSkipsOriginWithNothingToEvict(t *testing.T) {
	tester := newConfiguredTester(false, func(f *BlockFetcher) { f.SetLimits(Limits{HeaderBytes: 450}) })
	defer tester.fetcher.Stop()

	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		defer resetStates(f)

		queued, other := common.Hash{1}, common.Hash{2}
		f.completing[queued] = heldAnnounce(f, "q", queued, 300)
		f.queued[queued] = &blockOrHeaderInject{origin: "q"}
		f.completing[other] = heldAnnounce(f, "c", other, 150)

		victims, fits := f.headerVictimsLocked("b", 100)
		if !fits || len(victims) != 1 || victims[0].origin != "c" {
			t.Errorf("fits=%v, %d victims, want one header of c", fits, len(victims))
		}
	})
}

// Evicting a header drops only that announce, from whichever state holds it,
// and releases its charge. Other announces of the same hash stay.
func TestEvictHeaderLockedEachState(t *testing.T) {
	tester := newTester(false)
	defer tester.fetcher.Stop()

	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		defer resetStates(f)

		inFetching, inFetched, alone, inCompleting := common.Hash{1}, common.Hash{2}, common.Hash{3}, common.Hash{4}
		f.fetching[inFetching] = heldAnnounce(f, "a", inFetching, 10)
		kept := heldAnnounce(f, "b", inFetched, 10)
		f.fetched[inFetched] = []*blockAnnounce{heldAnnounce(f, "a", inFetched, 10), kept}
		f.fetched[alone] = []*blockAnnounce{heldAnnounce(f, "a", alone, 10)}
		f.completing[inCompleting] = heldAnnounce(f, "a", inCompleting, 10)

		f.evictHeaderLocked(f.fetching[inFetching])
		f.evictHeaderLocked(f.fetched[inFetched][0])
		f.evictHeaderLocked(f.fetched[alone][0])
		f.evictHeaderLocked(f.completing[inCompleting])

		if f.fetching[inFetching] != nil || f.fetched[alone] != nil || f.completing[inCompleting] != nil {
			t.Errorf("evicted announces still held")
		}
		if list := f.fetched[inFetched]; len(list) != 1 || list[0] != kept {
			t.Errorf("other announce of the hash not kept: %v", list)
		}
		if f.announces["a"] != 0 || f.peerHeaderBytes["a"] != 0 || f.headerBytes != 10 {
			t.Errorf("charges after eviction: count %d, bytes %d, total %d; want 0, 0, 10", f.announces["a"], f.peerHeaderBytes["a"], f.headerBytes)
		}
	})
}

// When two peers announce a hash, the one not chosen for the header fetch is
// released at once.
func TestHeaderFetchReleasesOtherAnnouncers(t *testing.T) {
	tester := newTester(false)
	defer tester.fetcher.Stop()

	hash := common.Hash{0x55}
	for _, peer := range []string{"a", "b"} {
		if err := tester.fetcher.Notify(peer, hash, 1, time.Now().Add(-arriveTimeout), silentHeaderFetcher(peer), silentBodyFetcher(peer), nil); err != nil {
			t.Fatal(err)
		}
	}
	waitFetcher(t, tester.fetcher, 2*time.Second, "the header fetch to start", func() bool {
		return tester.fetcher.fetching[hash] != nil
	})
	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		if len(f.announces) != 1 || f.announces[f.fetching[hash].origin] != 1 {
			t.Errorf("announce counts %v, want only the chosen peer charged once", f.announces)
		}
	})
	checkAnnounceCharges(t, tester.fetcher)
}

// Dropping a peer releases its header fetches too, and reports the hashes it
// alone had announced as no longer announced.
func TestDropReleasesFetchingAndAnnounced(t *testing.T) {
	var (
		mu      sync.Mutex
		changes = make(map[common.Hash][]bool)
	)
	tester := newConfiguredTester(false, func(f *BlockFetcher) {
		f.announceChangeHook = func(hash common.Hash, added bool) {
			mu.Lock()
			changes[hash] = append(changes[hash], added)
			mu.Unlock()
		}
	})
	defer tester.fetcher.Stop()

	fetching, waiting := common.Hash{0x01}, common.Hash{0x02}
	if err := tester.fetcher.Notify("attacker", fetching, 1, time.Now().Add(-arriveTimeout), silentHeaderFetcher("attacker"), silentBodyFetcher("attacker"), nil); err != nil {
		t.Fatal(err)
	}
	if err := tester.fetcher.Notify("attacker", waiting, 1, time.Now().Add(time.Hour), silentHeaderFetcher("attacker"), silentBodyFetcher("attacker"), nil); err != nil {
		t.Fatal(err)
	}
	waitFetcher(t, tester.fetcher, 2*time.Second, "the header fetch to start", func() bool {
		f := tester.fetcher
		return f.fetching[fetching] != nil && f.announced[waiting] != nil
	})

	tester.fetcher.Drop("attacker")
	waitFetcher(t, tester.fetcher, 2*time.Second, "the drop to apply", func() bool {
		return tester.fetcher.announces["attacker"] == 0
	})
	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		if f.fetching[fetching] != nil || f.announced[waiting] != nil {
			t.Errorf("dropped peer's fetch or announce still held")
		}
	})
	mu.Lock()
	last := changes[waiting]
	mu.Unlock()
	if len(last) != 2 || !last[0] || last[1] {
		t.Errorf("announce changes of the dropped hash: %v, want [true false]", last)
	}
	checkAnnounceCharges(t, tester.fetcher)
}

// A block whose body arrives on a stateless node goes to the witness manager,
// and the fetcher releases its completing entry and its charge.
func TestBodyHandOffToWitnessManager(t *testing.T) {
	const peer = "honest"

	tester := newConfiguredTester(false, func(f *BlockFetcher) { f.requireWitness = true })
	defer tester.fetcher.Stop()

	// A block with transactions, so its body is fetched.
	hashes, chain := makeChain(30, 0, genesis)
	var block *types.Block
	for _, hash := range hashes {
		if len(chain[hash].Transactions()) > 0 {
			block = chain[hash]
			break
		}
	}
	if block == nil {
		t.Fatal("no block with transactions in the test chain")
	}
	hash := block.Hash()
	blocks := map[common.Hash]*types.Block{hash: block}
	if err := tester.fetcher.Notify(peer, hash, block.NumberU64(), time.Now().Add(-arriveTimeout), tester.makeHeaderFetcher(peer, blocks, -gatherSlack), tester.makeBodyFetcher(peer, blocks, 0), silentWitnessFetcher); err != nil {
		t.Fatal(err)
	}
	waitFetcher(t, tester.fetcher, 3*time.Second, "the witness manager to take the block", func() bool {
		return tester.fetcher.wm.isPending(hash)
	})
	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		if f.completing[hash] != nil || f.announces[peer] != 0 {
			t.Errorf("block handed to the witness manager still held: completing=%v, count=%d", f.completing[hash] != nil, f.announces[peer])
		}
	})
	checkHeaderCharges(t, tester.fetcher)
	checkAnnounceCharges(t, tester.fetcher)
}

// An empty block that needs a witness goes to the witness manager, and the
// fetcher drops its header fetch and releases its charge.
func TestEmptyBlockHandOffToWitnessManager(t *testing.T) {
	const peer = "honest"

	tester := newConfiguredTester(false, func(f *BlockFetcher) { f.requireWitness = true })
	defer tester.fetcher.Stop()

	block := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(1), ParentHash: genesis.Hash(), TxHash: types.EmptyTxsHash, UncleHash: types.EmptyUncleHash})
	hash := block.Hash()
	blocks := map[common.Hash]*types.Block{hash: block}
	if err := tester.fetcher.Notify(peer, hash, 1, time.Now().Add(-arriveTimeout), tester.makeHeaderFetcher(peer, blocks, -gatherSlack), silentBodyFetcher(peer), silentWitnessFetcher); err != nil {
		t.Fatal(err)
	}
	waitFetcher(t, tester.fetcher, 3*time.Second, "the witness manager to take the block", func() bool {
		return tester.fetcher.wm.isPending(hash)
	})
	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		if f.fetching[hash] != nil || f.announces[peer] != 0 {
			t.Errorf("empty block handed to the witness manager still held: fetching=%v, count=%d", f.fetching[hash] != nil, f.announces[peer])
		}
	})
	checkAnnounceCharges(t, tester.fetcher)
}

// A peer at its queue limit gives up its farthest block for one that ranks
// above it, so far-ahead junk can't keep the peer's real next block out. A
// block ranking below all of them is still dropped.
func TestQueuePeerLimitReplacesLowerRanked(t *testing.T) {
	const peer = "attacker"

	tester := newConfiguredTester(false, func(f *BlockFetcher) { f.SetLimits(Limits{QueuedBlocksPerPeer: 3}) })
	defer tester.fetcher.Stop()

	// Numbers count up from the unknown parent: hashes[i] has number 10-i.
	hashes, blocks := makeChain(10, 0, unknownBlock)
	for _, hash := range hashes[:3] { // 10, 9, 8
		if err := tester.fetcher.Enqueue(peer, blocks[hash]); err != nil {
			t.Fatal(err)
		}
	}
	waitFetcher(t, tester.fetcher, 2*time.Second, "the peer to reach its limit", func() bool {
		return tester.fetcher.queues[peer] == 3
	})

	limited := blockQueuePeerLimitMeter.Snapshot().Count()
	if err := tester.fetcher.Enqueue(peer, blocks[hashes[5]]); err != nil { // 5
		t.Fatal(err)
	}
	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		if f.queued[hashes[5]] == nil || f.queued[hashes[0]] != nil {
			t.Errorf("block 5 queued=%v, block 10 queued=%v; want 5 to replace 10", f.queued[hashes[5]] != nil, f.queued[hashes[0]] != nil)
		}
		if f.queues[peer] != 3 {
			t.Errorf("peer holds %d queued blocks, want 3", f.queues[peer])
		}
	})
	if got := blockQueuePeerLimitMeter.Snapshot().Count() - limited; got != 0 {
		t.Errorf("peer limit meter marked %d times for a replacement, want 0", got)
	}

	// Block 10 of another chain ranks below every queued block (9, 8, 5).
	far, farBlocks := makeChain(10, 1, unknownBlock)
	if err := tester.fetcher.Enqueue(peer, farBlocks[far[0]]); err != nil {
		t.Fatal(err)
	}
	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		if f.queued[far[0]] != nil || f.queues[peer] != 3 || f.queued[hashes[1]] == nil {
			t.Errorf("lower-ranked block admitted or a queued block lost")
		}
	})
	if got := blockQueuePeerLimitMeter.Snapshot().Count() - limited; got != 1 {
		t.Errorf("peer limit meter marked %d times, want 1", got)
	}
	checkQueueCharges(t, tester.fetcher)
}

// A replacement that still doesn't fit the byte budget leaves the queue
// untouched: nothing is evicted.
func TestQueuePeerLimitReplacementOverBudget(t *testing.T) {
	const peer = "attacker"

	hashes, blocks := makeChain(10, 0, unknownBlock)
	budget := retainedSize(&blockOrHeaderInject{block: blocks[hashes[0]]}) + retainedSize(&blockOrHeaderInject{block: blocks[hashes[1]]})

	tester := newConfiguredTester(false, func(f *BlockFetcher) {
		f.SetLimits(Limits{QueuedBlocksPerPeer: 2, QueuedBytes: budget})
	})
	defer tester.fetcher.Stop()

	for _, hash := range hashes[:2] { // 10, 9
		if err := tester.fetcher.Enqueue(peer, blocks[hash]); err != nil {
			t.Fatal(err)
		}
	}
	waitFetcher(t, tester.fetcher, 2*time.Second, "the peer to reach its limit", func() bool {
		return tester.fetcher.queues[peer] == 2
	})

	// Closer to the head than both, and just larger than the whole budget.
	var large *types.Block
	for extra := 0; large == nil || retainedSize(&blockOrHeaderInject{block: large}) <= budget; extra++ {
		large = types.NewBlockWithHeader(&types.Header{Number: big.NewInt(3), ParentHash: common.Hash{0x77}, Difficulty: big.NewInt(1), Extra: make([]byte, extra)})
	}
	if err := tester.fetcher.Enqueue(peer, large); err != nil {
		t.Fatal(err)
	}
	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		if f.queued[large.Hash()] != nil || f.queued[hashes[0]] == nil || f.queued[hashes[1]] == nil {
			t.Errorf("over-budget replacement changed the queue: large=%v, 10=%v, 9=%v", f.queued[large.Hash()] != nil, f.queued[hashes[0]] != nil, f.queued[hashes[1]] != nil)
		}
	})
	checkQueueCharges(t, tester.fetcher)
}

// The replaced block's bytes count as freed: with a full byte budget, the
// replacement evicts only that block, not the peer's other ones.
func TestQueuePeerLimitReplacementFreesItsBytes(t *testing.T) {
	const peer = "attacker"

	hashes, blocks := makeChain(10, 0, unknownBlock)
	budget := retainedSize(&blockOrHeaderInject{block: blocks[hashes[0]]}) + retainedSize(&blockOrHeaderInject{block: blocks[hashes[1]]})
	if retainedSize(&blockOrHeaderInject{block: blocks[hashes[5]]}) > retainedSize(&blockOrHeaderInject{block: blocks[hashes[0]]}) {
		t.Fatal("test needs block 5 no larger than block 10")
	}

	tester := newConfiguredTester(false, func(f *BlockFetcher) {
		f.SetLimits(Limits{QueuedBlocksPerPeer: 2, QueuedBytes: budget})
	})
	defer tester.fetcher.Stop()

	for _, hash := range hashes[:2] { // 10, 9: the budget is full
		if err := tester.fetcher.Enqueue(peer, blocks[hash]); err != nil {
			t.Fatal(err)
		}
	}
	waitFetcher(t, tester.fetcher, 2*time.Second, "the peer to reach its limit", func() bool {
		return tester.fetcher.queues[peer] == 2
	})
	if err := tester.fetcher.Enqueue(peer, blocks[hashes[5]]); err != nil { // 5
		t.Fatal(err)
	}
	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		if f.queued[hashes[5]] == nil || f.queued[hashes[0]] != nil || f.queued[hashes[1]] == nil {
			t.Errorf("want 5 to replace only 10: 5=%v, 10=%v, 9=%v", f.queued[hashes[5]] != nil, f.queued[hashes[0]] != nil, f.queued[hashes[1]] != nil)
		}
	})
	checkQueueCharges(t, tester.fetcher)
}

// A peer at its queue limit can only replace its own blocks: another peer's
// lower-ranked block is never the one given up for it.
func TestQueuePeerLimitNeverReplacesOtherPeers(t *testing.T) {
	tester := newConfiguredTester(false, func(f *BlockFetcher) { f.SetLimits(Limits{QueuedBlocksPerPeer: 2}) })
	defer tester.fetcher.Stop()

	// hashes[i] has number 10-i in both chains.
	own, ownBlocks := makeChain(10, 0, unknownBlock)
	other, otherBlocks := makeChain(10, 1, unknownBlock)
	for _, hash := range own[3:5] { // 7, 6
		if err := tester.fetcher.Enqueue("a", ownBlocks[hash]); err != nil {
			t.Fatal(err)
		}
	}
	if err := tester.fetcher.Enqueue("b", otherBlocks[other[0]]); err != nil { // 10
		t.Fatal(err)
	}
	waitFetcher(t, tester.fetcher, 2*time.Second, "both peers to queue", func() bool {
		f := tester.fetcher
		return f.queues["a"] == 2 && f.queues["b"] == 1
	})

	// Block 8 ranks above b's block 10 but below a's own 7 and 6.
	if err := tester.fetcher.Enqueue("a", ownBlocks[own[2]]); err != nil {
		t.Fatal(err)
	}
	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		if f.queued[own[2]] != nil || f.queued[other[0]] == nil || f.queues["a"] != 2 || f.queues["b"] != 1 {
			t.Errorf("peer at its limit displaced another peer's block")
		}
	})
	checkQueueCharges(t, tester.fetcher)
}

// The block at the top of the queue (index 0) can be evicted for a higher
// ranked one like any other.
func TestQueueBudgetEvictsQueueTop(t *testing.T) {
	hashes, blocks := makeChain(10, 0, unknownBlock)
	budget := retainedSize(&blockOrHeaderInject{block: blocks[hashes[0]]})
	if retainedSize(&blockOrHeaderInject{block: blocks[hashes[5]]}) > budget {
		t.Fatal("test needs block 5 no larger than block 10")
	}

	tester := newConfiguredTester(false, func(f *BlockFetcher) { f.SetLimits(Limits{QueuedBytes: budget}) })
	defer tester.fetcher.Stop()

	if err := tester.fetcher.Enqueue("b", blocks[hashes[0]]); err != nil { // 10, alone at index 0
		t.Fatal(err)
	}
	waitFetcher(t, tester.fetcher, 2*time.Second, "block 10 to queue", func() bool {
		return tester.fetcher.queued[hashes[0]] != nil
	})
	if err := tester.fetcher.Enqueue("a", blocks[hashes[5]]); err != nil { // 5
		t.Fatal(err)
	}
	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		if f.queued[hashes[5]] == nil || f.queued[hashes[0]] != nil {
			t.Errorf("want 5 to evict 10: 5=%v, 10=%v", f.queued[hashes[5]] != nil, f.queued[hashes[0]] != nil)
		}
	})
	checkQueueCharges(t, tester.fetcher)
}

// On equal weight the new header's own origin counts as the heaviest, so a
// held header is never evicted for an equal one.
func TestHeaviestOriginTie(t *testing.T) {
	weight := map[string]uint64{"a": 100, "b": 100, "c": 100}
	for i := 0; i < 100; i++ { // map order is random
		if have := heaviestOrigin(weight, "b"); have != "b" {
			t.Fatalf("tie: have %s, want the origin b", have)
		}
	}
	weight["c"] = 101
	if have := heaviestOrigin(weight, "b"); have != "c" {
		t.Fatalf("have %s, want c", have)
	}
}

// A header that brings its peer exactly to the per-peer limit is admitted.
func TestAdmitHeaderAtPeerLimit(t *testing.T) {
	header := &types.Header{Number: big.NewInt(1), Difficulty: big.NewInt(1), TxHash: common.Hash{1}}
	size := uint64(header.Size())

	tester := newConfiguredTester(false, func(f *BlockFetcher) { f.SetLimits(Limits{HeaderBytesPerPeer: size}) })
	defer tester.fetcher.Stop()

	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		defer resetStates(f)

		hash := header.Hash()
		announce := &blockAnnounce{origin: "a", hash: hash, countCharged: true}
		f.announces["a"] = 1
		f.fetching[hash] = announce
		if !f.admitHeader(hash, announce, header) || f.peerHeaderBytes["a"] != size {
			t.Errorf("header at exactly the per-peer limit rejected")
		}
	})
}

// forgedAt returns a block at number with an unknown parent; extra sets its
// size and makes it distinct.
func forgedAt(number int64, extra int) *types.Block {
	return types.NewBlockWithHeader(&types.Header{Number: big.NewInt(number), ParentHash: common.Hash{0x77}, Difficulty: big.NewInt(1), Extra: make([]byte, extra)})
}

// A peer at its queue limit can't push out a block it relayed first with
// smaller blocks at the same height: only a block closer to the head
// replaces one.
func TestQueuePeerLimitSameHeightNotReplaced(t *testing.T) {
	const peer = "attacker"

	tester := newConfiguredTester(false, func(f *BlockFetcher) { f.SetLimits(Limits{QueuedBlocksPerPeer: 2}) })
	defer tester.fetcher.Stop()

	real, other := forgedAt(20, 200), forgedAt(20, 100)
	for _, block := range []*types.Block{real, other} {
		if err := tester.fetcher.Enqueue(peer, block); err != nil {
			t.Fatal(err)
		}
	}
	waitFetcher(t, tester.fetcher, 2*time.Second, "the peer to reach its limit", func() bool {
		return tester.fetcher.queues[peer] == 2
	})

	small := forgedAt(20, 0)
	if err := tester.fetcher.Enqueue(peer, small); err != nil {
		t.Fatal(err)
	}
	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		if f.queued[small.Hash()] != nil || f.queued[real.Hash()] == nil || f.queued[other.Hash()] == nil {
			t.Errorf("same-height block replaced a queued one: small=%v, real=%v", f.queued[small.Hash()] != nil, f.queued[real.Hash()] != nil)
		}
	})

	closer := forgedAt(19, 0)
	if err := tester.fetcher.Enqueue(peer, closer); err != nil {
		t.Fatal(err)
	}
	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		if f.queued[closer.Hash()] == nil || f.queues[peer] != 2 {
			t.Errorf("closer block did not replace a far one")
		}
	})
	checkQueueCharges(t, tester.fetcher)
}

// Blocks up to maxUncleDist ahead of head+1 are never replaced by their own
// peer; one step farther they are. The head is 0 here.
func TestQueuePeerLimitKeepsBlocksNearHead(t *testing.T) {
	for _, tt := range []struct {
		number   int64
		replaced bool
	}{
		{1 + maxUncleDist, false},
		{2 + maxUncleDist, true},
	} {
		tester := newConfiguredTester(false, func(f *BlockFetcher) { f.SetLimits(Limits{QueuedBlocksPerPeer: 1}) })

		queued := forgedAt(tt.number, 0)
		if err := tester.fetcher.Enqueue("p", queued); err != nil {
			t.Fatal(err)
		}
		waitFetcher(t, tester.fetcher, 2*time.Second, "the peer to reach its limit", func() bool {
			return tester.fetcher.queues["p"] == 1
		})
		incoming := forgedAt(2, 0)
		if err := tester.fetcher.Enqueue("p", incoming); err != nil {
			t.Fatal(err)
		}
		inspectFetcher(t, tester.fetcher, func() {
			f := tester.fetcher
			if have := f.queued[queued.Hash()] == nil; have != tt.replaced {
				t.Errorf("block %d: replaced=%v, want %v", tt.number, have, tt.replaced)
			}
			if have := f.queued[incoming.Hash()] != nil; have != tt.replaced {
				t.Errorf("block %d: incoming admitted=%v, want %v", tt.number, have, tt.replaced)
			}
		})
		tester.fetcher.Stop()
	}
}

// With the byte budget full of far-ahead blocks, a block at or below the head
// (a sibling that could win a reorg) still gets room by evicting them.
func TestQueueBudgetAdmitsBlockAtHead(t *testing.T) {
	far := forgedAt(150, 0)
	sibling := &blockOrHeaderInject{origin: "b", block: forgedAt(0, 0)}
	sibling.retained = retainedSize(sibling)

	tester := newConfiguredTester(false, func(f *BlockFetcher) {
		f.SetLimits(Limits{QueuedBytes: retainedSize(&blockOrHeaderInject{block: far})})
	})
	defer tester.fetcher.Stop()

	if err := tester.fetcher.Enqueue("a", far); err != nil {
		t.Fatal(err)
	}
	waitFetcher(t, tester.fetcher, 2*time.Second, "the far block to queue", func() bool {
		return tester.fetcher.queued[far.Hash()] != nil
	})
	inspectFetcher(t, tester.fetcher, func() {
		victims, fits := tester.fetcher.queueVictimsLocked(sibling, nil)
		if !fits || len(victims) != 1 || victims[0].hash() != far.Hash() {
			t.Errorf("block at the head: fits=%v, victims=%d; want the far block evicted", fits, len(victims))
		}
	})
}

// A peer at its queue limit has its copy of a block turned away, but another
// peer's in-flight fetch of the same block is left alone, so that peer can
// still deliver it.
func TestQueueRejectKeepsOtherPeersFetch(t *testing.T) {
	tester := newConfiguredTester(false, func(f *BlockFetcher) { f.SetLimits(Limits{QueuedBlocksPerPeer: 1}) })
	defer tester.fetcher.Stop()

	near := forgedAt(5, 0) // within maxUncleDist of head+1: never replaced
	if err := tester.fetcher.Enqueue("a", near); err != nil {
		t.Fatal(err)
	}
	waitFetcher(t, tester.fetcher, 2*time.Second, "peer a to reach its limit", func() bool {
		return tester.fetcher.queues["a"] == 1
	})

	block := forgedAt(20, 0)
	hash := block.Hash()
	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		f.announces["b"] = 1
		f.fetching[hash] = &blockAnnounce{origin: "b", hash: hash, number: 20, time: time.Now(), countCharged: true}
	})
	if err := tester.fetcher.Enqueue("a", block); err != nil {
		t.Fatal(err)
	}
	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		if f.queued[hash] != nil {
			t.Errorf("block queued past peer a's limit")
		}
		if announce := f.fetching[hash]; announce == nil || announce.origin != "b" || f.announces["b"] != 1 {
			t.Errorf("peer b's fetch of the rejected block was dropped")
		}
		delete(f.fetching, hash)
		f.announces["b"] = 0
	})
}

// A rejected copy releases the rejecting peer's own body fetch of the block.
func TestQueueRejectReleasesOwnFetch(t *testing.T) {
	tester := newConfiguredTester(false, func(f *BlockFetcher) { f.SetLimits(Limits{QueuedBlocksPerPeer: 1}) })
	defer tester.fetcher.Stop()

	if err := tester.fetcher.Enqueue("a", forgedAt(5, 0)); err != nil {
		t.Fatal(err)
	}
	waitFetcher(t, tester.fetcher, 2*time.Second, "peer a to reach its limit", func() bool {
		return tester.fetcher.queues["a"] == 1
	})

	block := forgedAt(20, 0)
	hash := block.Hash()
	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		f.announces["a"] = 1
		f.completing[hash] = &blockAnnounce{origin: "a", hash: hash, number: 20, time: time.Now(), countCharged: true}
	})
	if err := tester.fetcher.Enqueue("a", block); err != nil {
		t.Fatal(err)
	}
	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		if f.completing[hash] != nil || f.announces["a"] != 0 {
			t.Errorf("rejected peer's own body fetch kept: completing=%v, charge=%d", f.completing[hash] != nil, f.announces["a"])
		}
	})
}

// The body release meter counts only bodies a request left undelivered, not
// hashes that had no fetch waiting.
func TestReleaseUndeliveredMeter(t *testing.T) {
	tester := newTester(false)
	defer tester.fetcher.Stop()

	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		defer resetStates(f)

		waiting, other := common.Hash{1}, common.Hash{2}
		f.announces["p"] = 1
		f.completing[waiting] = &blockAnnounce{origin: "p", hash: waiting, countCharged: true}

		before := blockBodyReleaseMeter.Snapshot().Count()
		f.releaseUndelivered(&bodyRequestDone{peer: "p", hashes: []common.Hash{waiting, other}})
		if got := blockBodyReleaseMeter.Snapshot().Count() - before; got != 1 {
			t.Errorf("release meter marked %d times, want 1", got)
		}
	})
}
