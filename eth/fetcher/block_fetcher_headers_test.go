package fetcher

import (
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
)

// checkHeaderCharges fails if the header byte charges differ from the header
// bytes the announces in the fetcher hold. Every announce is in exactly one
// state map, so summing them over all maps must give the counters.
func checkHeaderCharges(t *testing.T, f *BlockFetcher) {
	t.Helper()

	inspectFetcher(t, f, func() {
		var (
			total  uint64
			owners = make(map[string]uint64)
		)
		add := func(a *blockAnnounce) {
			if a.headerBytes > 0 {
				total += a.headerBytes
				owners[a.origin] += a.headerBytes
			}
		}
		for _, announces := range f.announced {
			for _, a := range announces {
				add(a)
			}
		}
		for _, a := range f.fetching {
			add(a)
		}
		for _, announces := range f.fetched {
			for _, a := range announces {
				add(a)
			}
		}
		for _, a := range f.completing {
			add(a)
		}
		if total != f.headerBytes {
			t.Errorf("header bytes: have %d, want %d", f.headerBytes, total)
		}
		if len(owners) != len(f.peerHeaderBytes) {
			t.Errorf("per-peer header bytes %v do not match held headers %v", f.peerHeaderBytes, owners)
		}
		for peer, bytes := range owners {
			if f.peerHeaderBytes[peer] != bytes {
				t.Errorf("per-peer header bytes %v do not match held headers %v", f.peerHeaderBytes, owners)
			}
		}
	})
}

// makeBigHeaderBlocks builds n header-only blocks at number whose headers
// commit to a non-empty body and carry extra bytes of Extra, so each header is
// large but still passes SanityCheck.
func makeBigHeaderBlocks(n int, number int64, salt byte, extra int) map[common.Hash]*types.Block {
	blocks := make(map[common.Hash]*types.Block, n)
	for i := 0; i < n; i++ {
		header := &types.Header{
			Number:    big.NewInt(number),
			TxHash:    common.BigToHash(big.NewInt(int64(i + 1))),
			UncleHash: common.Hash{0x42, salt},
			Extra:     make([]byte, extra),
		}
		block := types.NewBlockWithHeader(header)
		blocks[block.Hash()] = block
	}

	return blocks
}

func blockHashes(blocks map[common.Hash]*types.Block) []common.Hash {
	hashes := make([]common.Hash, 0, len(blocks))
	for hash := range blocks {
		hashes = append(hashes, hash)
	}

	return hashes
}

// heldBy counts the completing entries of origin.
func heldBy(f *BlockFetcher, origin string) int {
	var n int
	for _, a := range f.completing {
		if a.origin == origin {
			n++
		}
	}

	return n
}

// A peer answering header requests with large headers and withholding the
// bodies can hold at most its per-peer header bytes. Before the header budget
// the only bound was the 256 announces per peer: ~25 MiB per peer of 100 KiB
// headers, refilled as they expire.
func TestHeaderBytesPerPeerLimit(t *testing.T) {
	const peer = "attacker"

	tester := newTester(false)
	defer tester.fetcher.Stop()

	blocks := makeBigHeaderBlocks(24, 1, 0, 99*1024)
	size := uint64(blocks[blockHashes(blocks)[0]].Header().Size())
	notifyAndSettle(t, tester, peer, blockHashes(blocks), 1, tester.makeHeaderFetcher(peer, blocks, -gatherSlack), silentBodyFetcher(peer))

	limit := DefaultLimits().HeaderBytesPerPeer
	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		if want := int(limit / size); heldBy(f, peer) != want {
			t.Errorf("held headers: have %d, want %d (%d bytes each, %d per peer)", heldBy(f, peer), want, size, limit)
		}
		if f.peerHeaderBytes[peer] > limit {
			t.Errorf("peer holds %d header bytes, over its limit %d", f.peerHeaderBytes[peer], limit)
		}
	})
	checkHeaderCharges(t, tester.fetcher)
	checkAnnounceCharges(t, tester.fetcher)
}

// When the global header budget is full, a header from a lighter origin
// evicts the largest header of the heaviest origin, so attackers filling the
// budget can't block honest headers. A header from the heaviest origin itself
// is rejected and nothing is evicted.
func TestHeaderBudgetEvictsHeaviestOrigin(t *testing.T) {
	large := makeBigHeaderBlocks(6, 1, 1, 99*1024)
	size := uint64(large[blockHashes(large)[0]].Header().Size())

	tester := newConfiguredTester(false, func(f *BlockFetcher) {
		f.SetLimits(Limits{HeaderBytes: 5 * size})
	})
	defer tester.fetcher.Stop()

	// The attacker fills the global budget with 5 headers.
	hashes := blockHashes(large)
	notifyAndSettle(t, tester, "attacker", hashes[:5], 1, tester.makeHeaderFetcher("attacker", large, -gatherSlack), silentBodyFetcher("attacker"))
	inspectFetcher(t, tester.fetcher, func() {
		if n := heldBy(tester.fetcher, "attacker"); n != 5 {
			t.Fatalf("attacker holds %d headers, want 5", n)
		}
	})
	// Its 6th header makes it the heaviest origin: rejected, no eviction.
	notifyAndSettle(t, tester, "attacker", hashes[5:], 1, tester.makeHeaderFetcher("attacker", large, -gatherSlack), silentBodyFetcher("attacker"))
	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		if n := heldBy(f, "attacker"); n != 5 || f.completing[hashes[5]] != nil {
			t.Errorf("attacker holds %d headers (6th held: %v), want the first 5", n, f.completing[hashes[5]] != nil)
		}
	})
	checkHeaderCharges(t, tester.fetcher)

	// An honest header evicts one attacker header and is held.
	honest := makeCandidateBlocks(1, 1)
	notifyAndSettle(t, tester, "honest", blockHashes(honest), 1, tester.makeHeaderFetcher("honest", honest, -gatherSlack), silentBodyFetcher("honest"))
	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		if heldBy(f, "honest") != 1 {
			t.Errorf("honest header was not held")
		}
		if n := heldBy(f, "attacker"); n != 4 {
			t.Errorf("attacker holds %d headers, want 4 after one eviction", n)
		}
		if f.headerBytes > f.limits.HeaderBytes {
			t.Errorf("header bytes %d over the budget %d", f.headerBytes, f.limits.HeaderBytes)
		}
	})
	checkHeaderCharges(t, tester.fetcher)
	checkAnnounceCharges(t, tester.fetcher)
}

// A response repeating the requested header is charged once. The dispatcher
// does not enforce the requested count, so a peer can repeat a header.
func TestHeaderRepeatedInResponseChargedOnce(t *testing.T) {
	const peer = "attacker"

	tester := newTester(false)
	defer tester.fetcher.Stop()

	blocks := makeBigHeaderBlocks(1, 1, 2, 50*1024)
	hash := blockHashes(blocks)[0]
	header := blocks[hash].Header()
	repeating := func(h common.Hash, sink chan *eth.Response) (*eth.Request, error) {
		headers := []*types.Header{header, header, header}
		req := &eth.Request{Peer: peer}
		res := &eth.Response{Req: req, Res: (*eth.BlockHeadersRequest)(&headers), Time: -gatherSlack, Done: make(chan error, 1)}
		go func() { sink <- res }()
		return req, nil
	}
	notifyAndSettle(t, tester, peer, []common.Hash{hash}, 1, repeating, silentBodyFetcher(peer))

	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		if want := uint64(header.Size()); f.headerBytes != want || f.peerHeaderBytes[peer] != want {
			t.Errorf("header bytes: global %d, peer %d, want %d", f.headerBytes, f.peerHeaderBytes[peer], want)
		}
	})
	checkHeaderCharges(t, tester.fetcher)

	tester.fetcher.Drop(peer)
	waitFetcher(t, tester.fetcher, 2*time.Second, "the drop to apply", func() bool {
		return tester.fetcher.headerBytes == 0 && len(tester.fetcher.peerHeaderBytes) == 0
	})
	checkHeaderCharges(t, tester.fetcher)
	checkAnnounceCharges(t, tester.fetcher)
}

// Header charges are released on every way out: empty body answers, expiry,
// a block imported by other means before its body is requested, and import.
func TestHeaderChargesReleasedOnExits(t *testing.T) {
	t.Run("empty body answer", func(t *testing.T) {
		tester := newTester(false)
		defer tester.fetcher.Stop()

		blocks := makeCandidateBlocks(8, 1)
		notifyAndSettle(t, tester, "peer", blockHashes(blocks), 1, tester.makeHeaderFetcher("peer", blocks, -gatherSlack), tester.makeBodyFetcher("peer", nil, 0))
		waitFetcher(t, tester.fetcher, 5*time.Second, "header bytes to drain", func() bool {
			return len(tester.fetcher.completing) == 0 && tester.fetcher.headerBytes == 0
		})
		checkHeaderCharges(t, tester.fetcher)
	})
	t.Run("expiry", func(t *testing.T) {
		tester := newConfiguredTester(false, func(f *BlockFetcher) {
			f.completeExpiry = 200 * time.Millisecond
			f.expiryTick = 20 * time.Millisecond
		})
		defer tester.fetcher.Stop()

		blocks := makeCandidateBlocks(4, 1)
		notifyAndSettle(t, tester, "peer", blockHashes(blocks), 1, tester.makeHeaderFetcher("peer", blocks, -gatherSlack), silentBodyFetcher("peer"))
		waitFetcher(t, tester.fetcher, 5*time.Second, "header bytes to expire", func() bool {
			return len(tester.fetcher.completing) == 0 && tester.fetcher.headerBytes == 0
		})
		checkHeaderCharges(t, tester.fetcher)
	})
	t.Run("imported by other means", func(t *testing.T) {
		tester := newConfiguredTester(false, func(f *BlockFetcher) {
			f.completeExpiry = 500 * time.Millisecond
			f.expiryTick = 20 * time.Millisecond
		})
		defer tester.fetcher.Stop()

		blocks := makeCandidateBlocks(1, 1)
		hash := blockHashes(blocks)[0]
		if err := tester.fetcher.Notify("peer", hash, 1, time.Now().Add(-arriveTimeout), tester.makeHeaderFetcher("peer", blocks, -gatherSlack), silentBodyFetcher("peer"), nil); err != nil {
			t.Fatal(err)
		}
		// Once the header is held, the block shows up in the chain (the
		// downloader got it) before the body is requested.
		waitFetcher(t, tester.fetcher, 2*time.Second, "the header to be held", func() bool {
			return tester.fetcher.headerBytes > 0
		})
		tester.lock.Lock()
		tester.blocks[hash] = blocks[hash]
		tester.lock.Unlock()

		waitFetcher(t, tester.fetcher, 5*time.Second, "header bytes to drain", func() bool {
			f := tester.fetcher
			return f.fetched[hash] == nil && f.completing[hash] == nil && f.headerBytes == 0
		})
		checkHeaderCharges(t, tester.fetcher)
		checkAnnounceCharges(t, tester.fetcher)
	})
	t.Run("import", func(t *testing.T) {
		hashes, blocks := makeChain(8, 0, genesis)

		tester := newTester(false)
		defer tester.fetcher.Stop()

		headerFetcher := tester.makeHeaderFetcher("valid", blocks, -gatherSlack)
		bodyFetcher := tester.makeBodyFetcher("valid", blocks, 0)
		for i := len(hashes) - 2; i >= 0; i-- {
			if err := tester.fetcher.Notify("valid", hashes[i], uint64(len(hashes)-i-1), time.Now().Add(-arriveTimeout), headerFetcher, bodyFetcher, nil); err != nil {
				t.Fatal(err)
			}
		}
		waitFetcher(t, tester.fetcher, 5*time.Second, "the chain to import", func() bool {
			return tester.getBlock(hashes[0]) != nil
		})
		waitFetcher(t, tester.fetcher, 5*time.Second, "header bytes to drain", func() bool {
			return tester.fetcher.headerBytes == 0 && len(tester.fetcher.completing) == 0
		})
		checkHeaderCharges(t, tester.fetcher)
		checkAnnounceCharges(t, tester.fetcher)
	})
}

// The header limits take their defaults when unset, and the per-peer default
// times the default peer count fits the global default, so live peers alone
// can't fill the budget.
func TestHeaderLimitsDefaults(t *testing.T) {
	l := Limits{}.withDefaults()
	if l.HeaderBytesPerPeer != DefaultHeaderBytesPerPeer || l.HeaderBytes != DefaultHeaderBytes {
		t.Fatalf("header limits %d/%d, want defaults %d/%d", l.HeaderBytesPerPeer, l.HeaderBytes, DefaultHeaderBytesPerPeer, DefaultHeaderBytes)
	}
	const maxPeers = 50
	if maxPeers*DefaultHeaderBytesPerPeer > DefaultHeaderBytes {
		t.Fatalf("%d peers x %d per peer > global %d", maxPeers, DefaultHeaderBytesPerPeer, DefaultHeaderBytes)
	}
}

// Releasing an announce twice releases its count and header bytes once, and
// an announce without a header still releases its count.
func TestReleaseAnnounceOnce(t *testing.T) {
	f := &BlockFetcher{announces: make(map[string]int), peerHeaderBytes: make(map[string]uint64)}

	withHeader := &blockAnnounce{origin: "peer", countCharged: true}
	headerless := &blockAnnounce{origin: "peer", countCharged: true}
	f.announces["peer"] = 2
	f.chargeHeaderLocked(withHeader, 1000)

	f.releaseAnnounceLocked(withHeader)
	f.releaseAnnounceLocked(withHeader)
	if f.announces["peer"] != 1 || f.headerBytes != 0 || f.peerHeaderBytes["peer"] != 0 {
		t.Fatalf("after double release: announces=%d headerBytes=%d peer=%d, want 1/0/0", f.announces["peer"], f.headerBytes, f.peerHeaderBytes["peer"])
	}
	f.releaseAnnounceLocked(headerless)
	f.releaseAnnounceLocked(headerless)
	if len(f.announces) != 0 || len(f.peerHeaderBytes) != 0 {
		t.Fatalf("after releasing both: announces=%v peerHeaderBytes=%v, want empty", f.announces, f.peerHeaderBytes)
	}
}

// The fetcher loop calls handleFilterResult itself, and the only reader of
// the enqueue channel is that loop. On a cached witness hit, handleFilterResult
// used to send the completed op on that channel, so with the channel full the
// loop blocked on itself forever. It must hand the op back instead, with the
// same WIT2 quarantine bookkeeping safeEnqueue does.
func TestHandleFilterResultCachedWitnessDoesNotSend(t *testing.T) {
	quit := make(chan struct{})
	defer close(quit)

	enqueueCh := make(chan *enqueueRequest) // nobody reads: any send blocks
	m := newWitnessManager(quit, func(string) {}, enqueueCh,
		func(common.Hash) *types.Block { return nil },
		func(common.Hash) *types.Header { return nil },
		func() uint64 { return 100 }, nil, nil, nil, 0)

	block := createTestBlock(101)
	hash := block.Hash()
	m.witnessCache.Set(hash, &cachedWitness{witness: &stateless.Witness{}, peer: "pusher", timestamp: time.Now()}, 0)
	m.quarantineSignedHash(hash)

	fetchWitness := func(common.Hash, chan *eth.Response) (*eth.Request, error) { return nil, nil }
	announce := createTestBlockAnnounce("peer", block, fetchWitness)

	result := make(chan *blockOrHeaderInject, 1)
	go func() { result <- m.handleFilterResult(announce, block) }()

	var op *blockOrHeaderInject
	select {
	case op = <-result:
	case <-time.After(2 * time.Second):
		t.Fatal("handleFilterResult blocked sending to the enqueue channel")
	}
	if op == nil || op.witness == nil || op.block != block || op.origin != "peer" {
		t.Fatalf("cached witness hit returned %+v, want the completed op", op)
	}
	if !op.witnessQuarantined {
		t.Errorf("signed-hash quarantine was not carried on the op")
	}
	if m.isSignedHashQuarantined(hash) {
		t.Errorf("signed-hash quarantine was not cleared")
	}
	if m.isPending(hash) {
		t.Errorf("block is pending after its witness was found in the cache")
	}
}

// Queued blocks must not hold header budget: they are already counted in the
// queue budget, which can evict them, while the header budget can't (it only
// evicts headers still waiting for bodies). Otherwise far-ahead empty blocks
// with large headers, queued from many identities, fill the header budget
// for as long as they wait, and every honest header is rejected.
func TestQueuedBlocksReleaseHeaderBudget(t *testing.T) {
	// Far-ahead real blocks with bodies: fetched, completed and queued, but
	// never importable here (their parents are not announced).
	hashes, chain := makeChain(60, 0, genesis)
	far := make(map[common.Hash]*types.Block)
	for _, hash := range hashes[:3] { // the 3 highest blocks
		far[hash] = chain[hash]
	}
	var size uint64
	for _, block := range far {
		if s := uint64(block.Header().Size()); s > size {
			size = s
		}
	}

	tester := newConfiguredTester(false, func(f *BlockFetcher) {
		f.SetLimits(Limits{HeaderBytes: 3 * size})
	})
	defer tester.fetcher.Stop()

	for i, hash := range blockHashes(far) {
		peer := string(rune('a' + i)) // one block per identity
		number := far[hash].NumberU64()
		if err := tester.fetcher.Notify(peer, hash, number, time.Now().Add(-arriveTimeout), tester.makeHeaderFetcher(peer, far, -gatherSlack), tester.makeBodyFetcher(peer, far, 0), nil); err != nil {
			t.Fatal(err)
		}
	}
	waitFetcher(t, tester.fetcher, 5*time.Second, "the far blocks to queue", func() bool {
		return len(tester.fetcher.queued) == 3
	})
	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		if f.headerBytes != 0 {
			t.Errorf("queued blocks hold %d header bytes, want 0", f.headerBytes)
		}
		for hash := range far {
			if f.completing[hash] == nil {
				t.Errorf("queued block lost its completing entry (count must stay until import)")
			}
		}
	})
	checkHeaderCharges(t, tester.fetcher)

	// An honest header still gets in.
	honest := makeCandidateBlocks(1, 1)
	notifyAndSettle(t, tester, "honest", blockHashes(honest), 1, tester.makeHeaderFetcher("honest", honest, -gatherSlack), silentBodyFetcher("honest"))
	inspectFetcher(t, tester.fetcher, func() {
		if heldBy(tester.fetcher, "honest") != 1 {
			t.Errorf("honest header rejected while queued blocks hold the header budget")
		}
	})
	checkHeaderCharges(t, tester.fetcher)
	checkAnnounceCharges(t, tester.fetcher)
	checkQueueCharges(t, tester.fetcher)
}

// Evicting a held header drops only that announce. Other peers' announces of
// the same hash stay, so the block can still be fetched from them.
func TestHeaderEvictionKeepsOtherAnnounces(t *testing.T) {
	large := makeBigHeaderBlocks(5, 1, 3, 99*1024)
	size := uint64(large[blockHashes(large)[0]].Header().Size())

	tester := newConfiguredTester(false, func(f *BlockFetcher) {
		f.SetLimits(Limits{HeaderBytes: 5 * size})
	})
	defer tester.fetcher.Stop()

	hashes := blockHashes(large)
	notifyAndSettle(t, tester, "attacker", hashes, 1, tester.makeHeaderFetcher("attacker", large, -gatherSlack), silentBodyFetcher("attacker"))

	// The honest header request goes out first; its answer waits.
	honest := makeCandidateBlocks(1, 1)
	honestHash := blockHashes(honest)[0]
	release := make(chan struct{})
	serve := tester.makeHeaderFetcher("honest", honest, -gatherSlack)
	delayed := func(hash common.Hash, sink chan *eth.Response) (*eth.Request, error) {
		inner := make(chan *eth.Response)
		req, err := serve(hash, inner)
		go func() {
			res := <-inner
			<-release
			sink <- res
		}()
		return req, err
	}
	if err := tester.fetcher.Notify("honest", honestHash, 1, time.Now().Add(-arriveTimeout), delayed, silentBodyFetcher("honest"), nil); err != nil {
		t.Fatal(err)
	}
	waitFetcher(t, tester.fetcher, 2*time.Second, "the honest header request", func() bool {
		return tester.fetcher.fetching[honestHash] != nil
	})
	// Another peer also announced every attacker hash (its fetch is not due).
	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		for _, hash := range hashes {
			f.announced[hash] = append(f.announced[hash], &blockAnnounce{hash: hash, number: 1, origin: "other", time: time.Now().Add(time.Hour), countCharged: true})
			f.announces["other"]++
		}
	})
	checkAnnounceCharges(t, tester.fetcher)

	close(release)
	waitFetcher(t, tester.fetcher, 2*time.Second, "the honest header to be held", func() bool {
		return tester.fetcher.completing[honestHash] != nil
	})
	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		if heldBy(f, "honest") != 1 || heldBy(f, "attacker") != 4 {
			t.Errorf("held: honest %d, attacker %d, want 1 and 4", heldBy(f, "honest"), heldBy(f, "attacker"))
		}
		for _, hash := range hashes {
			if len(f.announced[hash]) != 1 {
				t.Errorf("other peer's announce of %x was dropped with the evicted header", hash[:4])
			}
		}
	})
	checkHeaderCharges(t, tester.fetcher)
	checkAnnounceCharges(t, tester.fetcher)
}

// The cached-witness hand-off through the fetcher loop: an empty block whose
// witness is already cached is enqueued by the loop itself, after it cleans up
// the fetching entry. Whether enqueueOp queues the op or rejects it (its
// forgetHash then finds nothing to release), the charges stay consistent.
func TestCachedWitnessHandOffThroughLoop(t *testing.T) {
	for _, tc := range []struct {
		name   string
		limits Limits
		queued bool
	}{
		{"queued", Limits{}, true},
		{"rejected by the queue budget", Limits{QueuedBytes: 1}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tester := newConfiguredTester(false, func(f *BlockFetcher) {
				f.requireWitness = true
				f.SetLimits(tc.limits)
			})
			defer tester.fetcher.Stop()

			header := &types.Header{Number: big.NewInt(1), ParentHash: genesis.Hash(), TxHash: types.EmptyTxsHash, UncleHash: types.EmptyUncleHash}
			block := types.NewBlockWithHeader(header)
			hash := block.Hash()
			blocks := map[common.Hash]*types.Block{hash: block}
			tester.fetcher.wm.witnessCache.Set(hash, &cachedWitness{witness: &stateless.Witness{}, peer: "pusher", timestamp: time.Now()}, 0)

			if err := tester.fetcher.Notify("peer", hash, 1, time.Now().Add(-arriveTimeout), tester.makeHeaderFetcher("peer", blocks, -gatherSlack), silentBodyFetcher("peer"), tester.makeWitnessFetcher("peer", blocks, 0)); err != nil {
				t.Fatal(err)
			}
			waitFetcher(t, tester.fetcher, 5*time.Second, "the hand-off", func() bool {
				f := tester.fetcher
				return f.fetching[hash] == nil && f.announced[hash] == nil && (f.queued[hash] != nil || tester.getBlock(hash) != nil || !tc.queued)
			})
			inspectFetcher(t, tester.fetcher, func() {
				f := tester.fetcher
				if f.wm.witnessCache.Get(hash) != nil {
					t.Fatalf("cached witness was not used: the hand-off path did not run")
				}
				if f.wm.isPending(hash) {
					t.Errorf("block pending in the witness manager after a cached witness hit")
				}
				if op := f.queued[hash]; tc.queued && op != nil && op.witness == nil {
					t.Errorf("queued op has no witness")
				}
				if !tc.queued && (f.queued[hash] != nil || len(f.announces) != 0) {
					t.Errorf("rejected op left state: queued %v, announces %v", f.queued[hash] != nil, f.announces)
				}
				if f.headerBytes != 0 {
					t.Errorf("header bytes %d after the hand-off, want 0", f.headerBytes)
				}
			})
			checkAnnounceCharges(t, tester.fetcher)
			checkHeaderCharges(t, tester.fetcher)
			checkQueueCharges(t, tester.fetcher)
		})
	}
}

// A block can reach the queue by another way (NewBlock) while its fetched
// header still waits for its body request. Its header must leave the header
// budget then too, not move to completing still charged, where no exit
// releases it while the block is queued.
func TestQueuedWhileFetchedReleasesHeaderBudget(t *testing.T) {
	header := &types.Header{
		Number:    big.NewInt(30), // far ahead: stays queued
		Extra:     make([]byte, 99*1024),
		TxHash:    common.Hash{0x01},
		UncleHash: common.Hash{0x42},
	}
	block := types.NewBlockWithHeader(header)
	hash := block.Hash()
	blocks := map[common.Hash]*types.Block{hash: block}

	tester := newTester(false)
	defer tester.fetcher.Stop()

	if err := tester.fetcher.Notify("attacker", hash, 30, time.Now().Add(-arriveTimeout), tester.makeHeaderFetcher("attacker", blocks, -gatherSlack), silentBodyFetcher("attacker"), nil); err != nil {
		t.Fatal(err)
	}
	waitFetcher(t, tester.fetcher, 2*time.Second, "the header to be fetched", func() bool {
		return tester.fetcher.fetched[hash] != nil
	})
	// The same block arrives as a NewBlock before the body is requested.
	if err := tester.fetcher.Enqueue("attacker", block); err != nil {
		t.Fatal(err)
	}
	// Enqueue is handled before the complete timer fires (gatherSlack
	// later), so the header must already be released while still fetched.
	var stillFetched bool
	waitFetcher(t, tester.fetcher, 2*time.Second, "the block to queue", func() bool {
		f := tester.fetcher
		if f.queued[hash] == nil {
			return false
		}
		stillFetched = f.fetched[hash] != nil
		if stillFetched && f.headerBytes != 0 {
			t.Errorf("queued block's fetched header still holds %d header bytes", f.headerBytes)
		}
		return true
	})
	if !stillFetched {
		t.Fatalf("complete timer ran before the enqueue; test timing is off")
	}
	waitFetcher(t, tester.fetcher, 2*time.Second, "the complete timer to run", func() bool {
		return tester.fetcher.fetched[hash] == nil
	})
	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		if f.headerBytes != 0 {
			t.Errorf("queued block still holds %d header bytes", f.headerBytes)
		}
		if f.completing[hash] != nil {
			t.Errorf("queued block moved to completing: its body would be fetched again")
		}
	})
	checkHeaderCharges(t, tester.fetcher)
	checkAnnounceCharges(t, tester.fetcher)
	checkQueueCharges(t, tester.fetcher)
}

// When the witness manager takes over a block (a NewBlock for it arrived)
// while a peer's announce of it waits in completing, the fetcher's copy of
// the header is no longer needed: the witness manager holds the block. Its
// header bytes must be released at the next body answer or expiry, not stay
// charged to that peer for as long as the witness fetch runs.
func TestWitnessPendingReleasesHeaderBudget(t *testing.T) {
	tester := newConfiguredTester(false, func(f *BlockFetcher) {
		f.requireWitness = true
		f.completeExpiry = 200 * time.Millisecond
		f.expiryTick = 20 * time.Millisecond
	})
	defer tester.fetcher.Stop()

	// The witness manager refuses blocks with uncles, so use an empty uncle
	// hash; the transaction hash keeps the body fetch.
	block := types.NewBlockWithHeader(&types.Header{
		Number:    big.NewInt(1),
		TxHash:    common.Hash{0x01},
		UncleHash: types.EmptyUncleHash,
	})
	hash := block.Hash()
	blocks := map[common.Hash]*types.Block{hash: block}
	silentWitness := func(common.Hash, chan *eth.Response) (*eth.Request, error) {
		return &eth.Request{Peer: "other"}, nil
	}
	if err := tester.fetcher.Notify("honest", hash, 1, time.Now().Add(-arriveTimeout), tester.makeHeaderFetcher("honest", blocks, -gatherSlack), silentBodyFetcher("honest"), silentWitness); err != nil {
		t.Fatal(err)
	}
	waitFetcher(t, tester.fetcher, 2*time.Second, "the header to be held in completing", func() bool {
		f := tester.fetcher
		return f.completing[hash] != nil && f.headerBytes > 0
	})
	if err := tester.fetcher.InjectBlockWithWitnessRequirement("other", blocks[hash], silentWitness); err != nil {
		t.Fatal(err)
	}
	waitFetcher(t, tester.fetcher, 2*time.Second, "the witness manager to take the block", func() bool {
		return tester.fetcher.wm.isPending(hash)
	})
	waitFetcher(t, tester.fetcher, 3*time.Second, "the header bytes to be released", func() bool {
		return tester.fetcher.headerBytes == 0
	})
	inspectFetcher(t, tester.fetcher, func() {
		if !tester.fetcher.wm.isPending(hash) {
			t.Fatalf("witness manager no longer pending: test did not cover the pending state")
		}
	})
	checkHeaderCharges(t, tester.fetcher)
	checkAnnounceCharges(t, tester.fetcher)
}

// With several peers holding large headers, a new header from a lighter peer
// evicts from the heaviest one only, and the others keep theirs.
func TestHeaderEvictionPicksHeaviestOfManyOrigins(t *testing.T) {
	held := map[string]int{"a": 3, "b": 2, "c": 1}
	sets := make(map[string]map[common.Hash]*types.Block)
	var size uint64
	for i, peer := range []string{"a", "b", "c"} {
		sets[peer] = makeBigHeaderBlocks(held[peer], 1, byte(10+i), 99*1024)
		for _, block := range sets[peer] {
			if s := uint64(block.Header().Size()); s > size {
				size = s
			}
		}
	}
	tester := newConfiguredTester(false, func(f *BlockFetcher) {
		f.SetLimits(Limits{HeaderBytes: 6 * size})
	})
	defer tester.fetcher.Stop()

	for _, peer := range []string{"a", "b", "c"} {
		notifyAndSettle(t, tester, peer, blockHashes(sets[peer]), 1, tester.makeHeaderFetcher(peer, sets[peer], -gatherSlack), silentBodyFetcher(peer))
	}
	honest := makeCandidateBlocks(1, 1)
	notifyAndSettle(t, tester, "honest", blockHashes(honest), 1, tester.makeHeaderFetcher("honest", honest, -gatherSlack), silentBodyFetcher("honest"))

	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		want := map[string]int{"a": 2, "b": 2, "c": 1, "honest": 1}
		for peer, n := range want {
			if have := heldBy(f, peer); have != n {
				t.Errorf("%s holds %d headers, want %d", peer, have, n)
			}
		}
		if f.headerBytes > f.limits.HeaderBytes {
			t.Errorf("header bytes %d over the budget %d", f.headerBytes, f.limits.HeaderBytes)
		}
	})
	checkHeaderCharges(t, tester.fetcher)
	checkAnnounceCharges(t, tester.fetcher)
}
