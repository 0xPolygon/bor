package fetcher

import (
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/holiman/uint256"
)

// inspectFetcher runs fn on the fetcher loop goroutine, so it can read the
// fetcher's maps without racing the loop.
func inspectFetcher(t *testing.T, f *BlockFetcher, fn func()) {
	t.Helper()

	done := make(chan struct{})
	select {
	case f.inspect <- func() { fn(); close(done) }:
	case <-time.After(5 * time.Second):
		t.Fatal("fetcher loop did not accept the inspection")
	}
	<-done
}

// waitFetcher polls cond on the loop goroutine until it holds or the deadline
// passes.
func waitFetcher(t *testing.T, f *BlockFetcher, timeout time.Duration, what string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for {
		var ok bool
		inspectFetcher(t, f, func() { ok = cond() })
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// announceOwners counts, per origin, the entries in the announce states. Every
// entry is charged to its origin, so this must always equal f.announces.
// Caller must run on the loop goroutine.
func announceOwners(f *BlockFetcher) map[string]int {
	owners := make(map[string]int)
	for _, announces := range f.announced {
		for _, announce := range announces {
			owners[announce.origin]++
		}
	}
	for _, announce := range f.fetching {
		owners[announce.origin]++
	}
	for _, announces := range f.fetched {
		for _, announce := range announces {
			owners[announce.origin]++
		}
	}
	for _, announce := range f.completing {
		owners[announce.origin]++
	}

	return owners
}

// checkAnnounceCharges fails if the per-peer charges differ from the entries
// the peers own.
func checkAnnounceCharges(t *testing.T, f *BlockFetcher) {
	t.Helper()

	var owners, charged map[string]int
	inspectFetcher(t, f, func() {
		owners = announceOwners(f)
		charged = make(map[string]int, len(f.announces))
		for peer, count := range f.announces {
			charged[peer] = count
		}
	})
	if len(owners) != len(charged) {
		t.Fatalf("announce charges %v do not match owned entries %v", charged, owners)
	}
	for peer, count := range owners {
		if charged[peer] != count {
			t.Fatalf("announce charges %v do not match owned entries %v", charged, owners)
		}
	}
}

// checkQueueCharges fails if the queue bookkeeping does not match the queued
// operations: per-peer counts, retained bytes, and the queue holding exactly
// the queued operations still waiting.
func checkQueueCharges(t *testing.T, f *BlockFetcher) {
	t.Helper()

	inspectFetcher(t, f, func() {
		var (
			bytes   uint64
			waiting int
			owners  = make(map[string]int)
		)
		for _, op := range f.queued {
			bytes += op.retained
			owners[op.origin]++
			if op.queueIndex >= 0 {
				waiting++
			}
		}
		if bytes != f.queuedBytes {
			t.Errorf("queued bytes: have %d, want %d", f.queuedBytes, bytes)
		}
		if waiting != f.queue.Size() {
			t.Errorf("queue size: have %d, want %d waiting operations", f.queue.Size(), waiting)
		}
		if len(owners) != len(f.queues) {
			t.Errorf("queue charges %v do not match queued operations %v", f.queues, owners)
		}
		for peer, count := range owners {
			if f.queues[peer] != count {
				t.Errorf("queue charges %v do not match queued operations %v", f.queues, owners)
			}
		}
	})
}

// makeCandidateBlocks builds n distinct header-only blocks at number whose
// headers commit to a non-empty body, so the fetcher has to request bodies.
func makeCandidateBlocks(n int, number int64) map[common.Hash]*types.Block {
	candidates := make(map[common.Hash]*types.Block, n)
	for i := 0; i < n; i++ {
		header := &types.Header{
			Number:    big.NewInt(number),
			TxHash:    common.BigToHash(big.NewInt(int64(i + 1))),
			UncleHash: common.Hash{0x42},
		}
		block := types.NewBlockWithHeader(header)
		candidates[block.Hash()] = block
	}

	return candidates
}

// silentBodyFetcher sends a body request that is never answered.
func silentBodyFetcher(peer string) bodyRequesterFn {
	return func(hashes []common.Hash, sink chan *eth.Response) (*eth.Request, error) {
		return &eth.Request{Peer: peer}, nil
	}
}

// silentHeaderFetcher sends a header request that is never answered.
func silentHeaderFetcher(peer string) headerRequesterFn {
	return func(hash common.Hash, sink chan *eth.Response) (*eth.Request, error) {
		return &eth.Request{Peer: peer}, nil
	}
}

// notifyAndSettle announces hashes from peer and waits until none of them is
// still announced, fetching its header, or fetched waiting for body retrieval.
func notifyAndSettle(t *testing.T, tester *fetcherTester, peer string, hashes []common.Hash, number uint64, headerFetcher headerRequesterFn, bodyFetcher bodyRequesterFn) {
	t.Helper()

	for _, hash := range hashes {
		if err := tester.fetcher.Notify(peer, hash, number, time.Now().Add(-arriveTimeout), headerFetcher, bodyFetcher, nil); err != nil {
			t.Fatal(err)
		}
	}
	waitFetcher(t, tester.fetcher, 5*time.Second, "announces to settle", func() bool {
		for _, hash := range hashes {
			if f := tester.fetcher; f.announced[hash] != nil || f.fetching[hash] != nil || f.fetched[hash] != nil {
				return false
			}
		}
		return true
	})
}

// The attacker announces more than the per-peer limit of unique in-range hashes, serves
// their headers (non-empty body commitments) and answers every body request
// with an empty list. The per-peer charge must stay on each hash through
// completing, the hashes the empty answers did not deliver must leave
// completing, and the peer must not hold more than its limit at any point.
func TestAnnounceChargeHeldUntilBodyCompletion(t *testing.T) {
	const peer = "attacker"

	tester := newTester(false)
	defer tester.fetcher.Stop()

	candidates := makeCandidateBlocks(hashLimit+8, 1)
	headerFetcher := tester.makeHeaderFetcher(peer, candidates, -gatherSlack)
	emptyBodyFetcher := tester.makeBodyFetcher(peer, nil, 0)

	hashes := make([]common.Hash, 0, len(candidates))
	for hash := range candidates {
		hashes = append(hashes, hash)
	}
	for start := 0; start < len(hashes); start += 64 {
		end := min(start+64, len(hashes))
		notifyAndSettle(t, tester, peer, hashes[start:end], 1, headerFetcher, emptyBodyFetcher)
		checkAnnounceCharges(t, tester.fetcher)
	}
	// Every empty answer releases its hashes; nothing stays in completing.
	waitFetcher(t, tester.fetcher, 5*time.Second, "completing to drain", func() bool {
		return len(tester.fetcher.completing) == 0 && len(tester.fetcher.announces) == 0
	})
	checkAnnounceCharges(t, tester.fetcher)

	// An empty answer is allowed by the protocol ("don't have it"), so it
	// is not a reason to drop the peer.
	tester.lock.RLock()
	dropped := tester.drops[peer]
	tester.lock.RUnlock()
	if dropped {
		t.Fatalf("peer was dropped for an empty body response")
	}
}

// Hashes waiting for their body still count against the per-peer
// limit, so a peer that never answers body requests can't hold more than the
// limit.
func TestCompletingCountsAgainstPeerLimit(t *testing.T) {
	const peer = "attacker"

	tester := newTester(false)
	defer tester.fetcher.Stop()

	candidates := makeCandidateBlocks(hashLimit+40, 1)
	headerFetcher := tester.makeHeaderFetcher(peer, candidates, -gatherSlack)

	hashes := make([]common.Hash, 0, len(candidates))
	for hash := range candidates {
		hashes = append(hashes, hash)
	}
	for start := 0; start < len(hashes); start += 64 {
		end := min(start+64, len(hashes))
		notifyAndSettle(t, tester, peer, hashes[start:end], 1, headerFetcher, silentBodyFetcher(peer))
		checkAnnounceCharges(t, tester.fetcher)
	}
	var completing, charged int
	inspectFetcher(t, tester.fetcher, func() {
		completing, charged = len(tester.fetcher.completing), tester.fetcher.announces[peer]
	})
	if completing != hashLimit || charged != hashLimit {
		t.Fatalf("completing=%d charged=%d, want both at the per-peer limit %d", completing, charged, hashLimit)
	}
}

// A body request that never ends (no answer, no timeout yet, peer
// gone quiet) expires on its own, without needing another network event.
func TestCompletingExpires(t *testing.T) {
	const peer = "attacker"

	tester := newConfiguredTester(false, func(f *BlockFetcher) {
		f.completeExpiry = 200 * time.Millisecond
		f.expiryTick = 20 * time.Millisecond
	})
	defer tester.fetcher.Stop()

	candidates := makeCandidateBlocks(8, 1)
	headerFetcher := tester.makeHeaderFetcher(peer, candidates, -gatherSlack)
	hashes := make([]common.Hash, 0, len(candidates))
	for hash := range candidates {
		hashes = append(hashes, hash)
	}
	notifyAndSettle(t, tester, peer, hashes, 1, headerFetcher, silentBodyFetcher(peer))

	var completing int
	inspectFetcher(t, tester.fetcher, func() { completing = len(tester.fetcher.completing) })
	if completing != len(hashes) {
		t.Fatalf("completing=%d, want %d before expiry", completing, len(hashes))
	}
	waitFetcher(t, tester.fetcher, 2*time.Second, "completing to expire", func() bool {
		return len(tester.fetcher.completing) == 0 && len(tester.fetcher.announces) == 0
	})
}

// Moving an announce from announced to fetching used to release its
// charge, and forgetting the fetch released it a second time, taking it from
// the peer's other live announces. Expiring one fetch must leave the charge
// of the peer's other announce in place.
func TestExpiredFetchReleasesOnce(t *testing.T) {
	const peer = "attacker"

	tester := newConfiguredTester(false, func(f *BlockFetcher) {
		f.fetchExpiry = 100 * time.Millisecond
		f.expiryTick = 20 * time.Millisecond
	})
	defer tester.fetcher.Stop()

	candidates := makeCandidateBlocks(2, 1)
	var fetched, waiting common.Hash
	for hash := range candidates {
		if fetched == (common.Hash{}) {
			fetched = hash
		} else {
			waiting = hash
		}
	}
	// The first hash is fetched right away and never answered; the second
	// is announced for the future, so it stays announced.
	if err := tester.fetcher.Notify(peer, fetched, 1, time.Now().Add(-arriveTimeout), silentHeaderFetcher(peer), silentBodyFetcher(peer), nil); err != nil {
		t.Fatal(err)
	}
	if err := tester.fetcher.Notify(peer, waiting, 1, time.Now().Add(time.Hour), silentHeaderFetcher(peer), silentBodyFetcher(peer), nil); err != nil {
		t.Fatal(err)
	}
	waitFetcher(t, tester.fetcher, 2*time.Second, "the fetch to expire", func() bool {
		return tester.fetcher.fetching[fetched] == nil && tester.fetcher.announced[fetched] == nil && tester.fetcher.announced[waiting] != nil
	})
	var charged int
	inspectFetcher(t, tester.fetcher, func() { charged = tester.fetcher.announces[peer] })
	if charged != 1 {
		t.Fatalf("charge after the expired fetch: have %d, want 1 for the live announce", charged)
	}
	checkAnnounceCharges(t, tester.fetcher)
}

// A disconnected peer's announces and requests are released at
// once. Another peer's announce of the same hash survives.
func TestDropReleasesPeerState(t *testing.T) {
	tester := newTester(false)
	defer tester.fetcher.Stop()

	candidates := makeCandidateBlocks(6, 1)
	hashes := make([]common.Hash, 0, len(candidates))
	for hash := range candidates {
		hashes = append(hashes, hash)
	}
	headerFetcher := tester.makeHeaderFetcher("attacker", candidates, -gatherSlack)

	// Two hashes reach completing and are never answered.
	notifyAndSettle(t, tester, "attacker", hashes[:2], 1, headerFetcher, silentBodyFetcher("attacker"))
	// Three more stay announced, one of them also announced by an honest peer.
	for _, hash := range hashes[2:5] {
		if err := tester.fetcher.Notify("attacker", hash, 1, time.Now().Add(time.Hour), silentHeaderFetcher("attacker"), silentBodyFetcher("attacker"), nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := tester.fetcher.Notify("honest", hashes[4], 1, time.Now().Add(time.Hour), silentHeaderFetcher("honest"), silentBodyFetcher("honest"), nil); err != nil {
		t.Fatal(err)
	}
	checkAnnounceCharges(t, tester.fetcher)

	tester.fetcher.Drop("attacker")
	waitFetcher(t, tester.fetcher, 2*time.Second, "the drop to apply", func() bool {
		return tester.fetcher.announces["attacker"] == 0
	})
	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		if owners := announceOwners(f); owners["attacker"] != 0 || owners["honest"] != 1 {
			t.Errorf("owned entries after drop: %v, want only the honest announce", owners)
		}
		if len(f.completing) != 0 {
			t.Errorf("completing=%d after drop, want 0", len(f.completing))
		}
		if len(f.announced[hashes[4]]) != 1 || f.announced[hashes[4]][0].origin != "honest" {
			t.Errorf("honest announce of the shared hash was not kept")
		}
	})
	checkAnnounceCharges(t, tester.fetcher)
}

// A fetched header is held until its body arrives, so it gets the same size
// bounds as a NewBlock header. An oversized one drops the peer.
func TestFetchedHeaderSanityCheck(t *testing.T) {
	const peer = "attacker"

	tester := newTester(false)
	defer tester.fetcher.Stop()

	header := &types.Header{
		Number:    big.NewInt(1),
		TxHash:    common.Hash{0x01},
		UncleHash: common.Hash{0x42},
		Extra:     make([]byte, 100*1024+1),
	}
	block := types.NewBlockWithHeader(header)
	blocks := map[common.Hash]*types.Block{block.Hash(): block}

	notifyAndSettle(t, tester, peer, []common.Hash{block.Hash()}, 1, tester.makeHeaderFetcher(peer, blocks, -gatherSlack), silentBodyFetcher(peer))

	inspectFetcher(t, tester.fetcher, func() {
		if tester.fetcher.completing[block.Hash()] != nil || len(tester.fetcher.announces) != 0 {
			t.Errorf("oversized header is still held")
		}
	})
	tester.lock.RLock()
	dropped := tester.drops[peer]
	tester.lock.RUnlock()
	if !dropped {
		t.Fatalf("peer serving an oversized header was not dropped")
	}
}

// One peer sends a full window of far-ahead blocks with unknown parents. It
// keeps at most the per-peer limit queued, and another peer can still queue
// blocks.
func TestQueuedBlocksPerPeerLimit(t *testing.T) {
	const limit = 16

	tester := newConfiguredTester(false, func(f *BlockFetcher) { f.SetLimits(Limits{QueuedBlocksPerPeer: limit}) })
	defer tester.fetcher.Stop()

	attack, attackBlocks := makeChain(maxQueueDist-1, 0, unknownBlock)
	for _, hash := range attack[:maxQueueDist-2] {
		tester.fetcher.Enqueue("attacker", attackBlocks[hash])
	}
	other, otherBlocks := makeChain(4, 1, unknownBlock)
	for _, hash := range other[:3] {
		tester.fetcher.Enqueue("other", otherBlocks[hash])
	}
	waitFetcher(t, tester.fetcher, 2*time.Second, "blocks to queue", func() bool {
		return tester.fetcher.queues["other"] == 3
	})
	var attacker int
	inspectFetcher(t, tester.fetcher, func() { attacker = tester.fetcher.queues["attacker"] })
	if attacker != limit {
		t.Fatalf("attacker queued %d blocks, want the per-peer limit %d", attacker, limit)
	}
	checkQueueCharges(t, tester.fetcher)
}

// The queue has a byte budget. When full, blocks ranked below the
// incoming one are evicted, farthest from the head first. A block ranked
// below everything queued is dropped and the queue is left untouched.
func TestQueueByteBudget(t *testing.T) {
	// Far-ahead blocks with unknown parents stay queued: numbers 3, 5, 9.
	_, blocks := makeChain(9, 0, unknownBlock)
	byNumber := make(map[uint64]*types.Block)
	for _, block := range blocks {
		byNumber[block.NumberU64()] = block
	}
	size := func(n uint64) uint64 { return retainedSize(&blockOrHeaderInject{block: byNumber[n]}) }

	// Room for blocks 5 and 9 only.
	budget := size(5) + size(9)
	tester := newConfiguredTester(false, func(f *BlockFetcher) {
		f.SetLimits(Limits{QueuedBytes: budget})
	})
	defer tester.fetcher.Stop()

	queued := func() map[uint64]bool {
		set := make(map[uint64]bool)
		inspectFetcher(t, tester.fetcher, func() {
			for _, op := range tester.fetcher.queued {
				set[op.number()] = true
			}
		})
		return set
	}

	tester.fetcher.Enqueue("a", byNumber[5])
	tester.fetcher.Enqueue("b", byNumber[9])
	waitFetcher(t, tester.fetcher, 2*time.Second, "blocks to queue", func() bool { return len(tester.fetcher.queued) == 2 })

	// Block 3 ranks above block 9 (closer to the head): 9 is evicted.
	tester.fetcher.Enqueue("c", byNumber[3])
	waitFetcher(t, tester.fetcher, 2*time.Second, "eviction", func() bool { return tester.fetcher.queued[byNumber[3].Hash()] != nil })
	if q := queued(); !q[3] || !q[5] || q[9] {
		t.Fatalf("queued %v after eviction, want 3 and 5", q)
	}
	checkQueueCharges(t, tester.fetcher)

	// Block 9 now ranks below everything queued: it is dropped and nothing
	// is evicted for it.
	tester.fetcher.Enqueue("d", byNumber[9])
	time.Sleep(50 * time.Millisecond)
	if q := queued(); !q[3] || !q[5] || q[9] {
		t.Fatalf("queued %v after a rejected block, want 3 and 5 untouched", q)
	}
	checkQueueCharges(t, tester.fetcher)

	inspectFetcher(t, tester.fetcher, func() {
		if tester.fetcher.queuedBytes > budget {
			t.Errorf("queued bytes %d over the budget %d", tester.fetcher.queuedBytes, budget)
		}
	})
}

// Every way out of the queue releases the block's charges, and
// evicted blocks leave the queue itself, not only the bookkeeping.
func TestQueueChargesReleased(t *testing.T) {
	tester := newTester(false)
	defer tester.fetcher.Stop()

	imported := make(chan interface{}, 16)
	tester.fetcher.importedHook = func(header *types.Header, block *types.Block) { imported <- block }

	hashes, blocks := makeChain(8, 0, genesis)
	for i := len(hashes) - 2; i >= 0; i-- {
		tester.fetcher.Enqueue("valid", blocks[hashes[i]])
	}
	verifyImportCount(t, imported, len(hashes)-1)

	waitFetcher(t, tester.fetcher, 2*time.Second, "charges to drain", func() bool {
		f := tester.fetcher
		return len(f.queued) == 0 && len(f.queues) == 0 && f.queuedBytes == 0 && f.queue.Empty()
	})
}

// The queue budget counts the heap a decoded transaction keeps, not only its
// encoded bytes: a block of tiny transactions holds about 26 times its size.
func TestRetainedSizeCountsTransactions(t *testing.T) {
	const n = 1000

	txs := make(types.Transactions, n)
	for i := range txs {
		txs[i] = types.NewTx(&types.LegacyTx{Nonce: uint64(i), Data: []byte{1}})
	}
	header := &types.Header{Number: big.NewInt(1), TxHash: types.DeriveSha(txs, trie.NewStackTrie(nil)), UncleHash: types.EmptyUncleHash}
	block := types.NewBlockWithHeader(header).WithBody(types.Body{Transactions: txs})

	have := retainedSize(&blockOrHeaderInject{block: block})
	if want := retainedBlockSize(block); have != want {
		t.Fatalf("retained size: have %d, want %d", have, want)
	}
	if have < 20*block.Size() {
		t.Fatalf("retained size %d does not reflect the decoded transactions (encoded %d)", have, block.Size())
	}
}

// The queue charges the nested transaction fields the witness stage charges:
// SetCode authorizations and access lists decode to several times their
// encoded bytes. The earlier charge was the encoded size plus 384 B per
// transaction, which let SetCode blocks keep about 5x the budget.
func TestRetainedSizeCountsNestedTxFields(t *testing.T) {
	const auths, tuples, keys = 1000, 10, 50

	accessList := make(types.AccessList, tuples)
	for i := range accessList {
		accessList[i].StorageKeys = make([]common.Hash, keys)
	}
	txs := []*types.Transaction{
		types.NewTx(&types.SetCodeTx{
			AuthList:  make([]types.SetCodeAuthorization, auths),
			ChainID:   uint256.NewInt(137),
			GasTipCap: uint256.NewInt(0),
			GasFeeCap: uint256.NewInt(0),
			Value:     uint256.NewInt(0),
		}),
		types.NewTx(&types.DynamicFeeTx{AccessList: accessList, ChainID: big.NewInt(137), GasTipCap: big.NewInt(0), GasFeeCap: big.NewInt(0), Value: big.NewInt(0)}),
	}
	block := types.NewBlock(&types.Header{Number: big.NewInt(1)}, &types.Body{Transactions: txs}, nil, trie.NewStackTrie(nil))

	have := retainedSize(&blockOrHeaderInject{block: block})
	if want := retainedBlockSize(block); have != want {
		t.Fatalf("retained size: have %d, want %d", have, want)
	}
	// The old charge (encoded size plus 384 B per transaction) and the fixed
	// 1536 B per block: whatever is left must cover the nested fields.
	old := block.Size() + 1536 + uint64(len(txs))*384
	if extra, want := have-old, uint64(auths*192+tuples*72+tuples*keys*48); extra < want {
		t.Fatalf("nested fields charged %d B beyond the old estimate, want at least %d", extra, want)
	}
}

// A block carrying withdrawals or a blob sidecar never enters the queue: its
// charge would undercount those fields, and Bor rejects it at import anyway.
// A copy with body withdrawals keeps the honest block's hash, so it must not
// take the honest copy's place either.
func TestQueueRefusesHeapFieldsBorRejects(t *testing.T) {
	const attacker, honest = "attacker", "honest"

	tester := newTester(false)
	defer tester.fetcher.Stop()

	real := forgedAt(20, 0)
	shadow := real.WithBody(types.Body{Withdrawals: make([]*types.Withdrawal, 1000)})
	if shadow.Hash() != real.Hash() {
		t.Fatal("body withdrawals changed the block hash")
	}
	// Header-only: WithdrawalsHash set, no withdrawals in the body.
	empty := types.EmptyWithdrawalsHash
	withHash := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(21), ParentHash: common.Hash{0x77}, Difficulty: big.NewInt(1), WithdrawalsHash: &empty})
	sidecar := types.NewBlock(&types.Header{Number: big.NewInt(22), ParentHash: common.Hash{0x77}, Difficulty: big.NewInt(1)},
		&types.Body{Transactions: []*types.Transaction{
			types.NewTx(&types.BlobTx{ChainID: uint256.NewInt(137), GasTipCap: uint256.NewInt(0), GasFeeCap: uint256.NewInt(0), Value: uint256.NewInt(0), BlobFeeCap: uint256.NewInt(0), Sidecar: &types.BlobTxSidecar{}}),
		}}, nil, trie.NewStackTrie(nil))

	invalid := blockQueueInvalidMeter.Snapshot().Count()
	rejected := blockQueueRejectMeter.Snapshot().Count()
	for _, block := range []*types.Block{shadow, withHash, sidecar} {
		if err := tester.fetcher.Enqueue(attacker, block); err != nil {
			t.Fatal(err)
		}
	}
	if err := tester.fetcher.Enqueue(honest, real); err != nil {
		t.Fatal(err)
	}
	waitFetcher(t, tester.fetcher, 2*time.Second, "the honest block to queue", func() bool {
		return tester.fetcher.queued[real.Hash()] != nil
	})
	inspectFetcher(t, tester.fetcher, func() {
		f := tester.fetcher
		if op := f.queued[real.Hash()]; op.origin != honest || op.block.Withdrawals() != nil {
			t.Errorf("queued copy of the honest hash came from %q with %d withdrawals", op.origin, len(op.block.Withdrawals()))
		}
		if f.queued[withHash.Hash()] != nil || f.queued[sidecar.Hash()] != nil || f.queues[attacker] != 0 {
			t.Errorf("attacker blocks queued: %d", f.queues[attacker])
		}
		if f.queuedBytes != f.queued[real.Hash()].retained {
			t.Errorf("queued bytes %d, want only the honest block's %d", f.queuedBytes, f.queued[real.Hash()].retained)
		}
	})
	if got := blockQueueInvalidMeter.Snapshot().Count() - invalid; got != 3 {
		t.Errorf("invalid meter marked %d times, want 3", got)
	}
	if got := blockQueueRejectMeter.Snapshot().Count() - rejected; got != 0 {
		t.Errorf("budget reject meter marked %d times, want 0", got)
	}
	checkQueueCharges(t, tester.fetcher)
}

// Splitting out hasHeapFieldsBorRejects must not change what the witness
// stage refuses: uncles still count there.
func TestHasFieldsBorRejectsKeepsUncles(t *testing.T) {
	withUncle := types.NewBlock(&types.Header{Number: big.NewInt(2)}, &types.Body{Uncles: []*types.Header{{Number: big.NewInt(1)}}}, nil, trie.NewStackTrie(nil))
	uncleHash := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(2), UncleHash: common.HexToHash("0x01")})
	for _, block := range []*types.Block{withUncle, uncleHash} {
		if !hasFieldsBorRejects(block) {
			t.Errorf("block %v with uncle fields not refused by the witness stage check", block.Hash())
		}
		if hasHeapFieldsBorRejects(block) {
			t.Errorf("block %v with only uncle fields refused by the queue check", block.Hash())
		}
	}
	if hasFieldsBorRejects(nil) || hasHeapFieldsBorRejects(nil) {
		t.Error("nil block refused")
	}
}

func TestQueueRankLess(t *testing.T) {
	base := queueRank{dist: 1, peerEntries: 2, size: 100}
	tests := []struct {
		name  string
		worse queueRank
	}{
		{"farther after nearer", queueRank{dist: 2, peerEntries: 0, size: 1}},
		{"more peer entries after fewer", queueRank{dist: 1, peerEntries: 3, size: 1}},
		{"larger after smaller", queueRank{dist: 1, peerEntries: 2, size: 101}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !base.less(tt.worse) {
				t.Errorf("%+v should rank before %+v", base, tt.worse)
			}
			if tt.worse.less(base) {
				t.Errorf("%+v should not rank before %+v", tt.worse, base)
			}
		})
	}
	if base.less(base) {
		t.Errorf("a rank must not rank before itself")
	}
}

func TestLimitsWithDefaults(t *testing.T) {
	if have := (Limits{}).withDefaults(); have != DefaultLimits() {
		t.Fatalf("zero limits: have %+v, want defaults %+v", have, DefaultLimits())
	}
	custom := Limits{AnnouncesPerPeer: 1, QueuedBlocksPerPeer: 2, QueuedBytes: 3, HeaderBytesPerPeer: 4, HeaderBytes: 5}
	if have := custom.withDefaults(); have != custom {
		t.Fatalf("custom limits changed: have %+v, want %+v", have, custom)
	}
}

// Drop is called on peer teardown and must never wait on the fetcher loop,
// even when the loop is not running.
func TestDropDoesNotBlock(t *testing.T) {
	f := NewBlockFetcher(false, nil, nil, nil, nil, nil, nil, nil, nil, nil, false, false, 0, nil, nil) // never started

	done := make(chan struct{})
	go func() {
		for i := 0; i < 2*dropQueueSize; i++ {
			f.Drop("peer")
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Drop blocked on a fetcher that is not running")
	}
}
