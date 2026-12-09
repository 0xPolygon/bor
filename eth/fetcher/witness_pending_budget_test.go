package fetcher

import (
	"errors"
	"math"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/holiman/uint256"
)

// boundsTestHead keeps every test block number in the same RLP width, so
// blocks with the same extra length have the same encoded size.
const boundsTestHead = 200

func newBoundsTestManager(t *testing.T) *witnessManager {
	t.Helper()

	quit := make(chan struct{})
	t.Cleanup(func() { close(quit) })

	return newWitnessManager(
		quit,
		func(string) {},
		make(chan *enqueueRequest, 64),
		func(common.Hash) *types.Block { return nil },
		func(common.Hash) *types.Header { return nil },
		func() uint64 { return boundsTestHead },
		nil,
		nil,
		nil,
		0,
	)
}

// sizedTestBlock returns a block at number whose hash is unique per salt.
func sizedTestBlock(number uint64, salt byte, extra int) *types.Block {
	header := &types.Header{
		Number: new(big.Int).SetUint64(number),
		Extra:  append(make([]byte, extra), salt),
	}

	return types.NewBlock(header, nil, nil, trie.NewStackTrie(nil))
}

func addTestPending(m *witnessManager, origin string, block *types.Block) bool {
	state := &witnessRequestState{
		op: &blockOrHeaderInject{origin: origin, block: block},
		announce: &blockAnnounce{
			origin: origin,
			hash:   block.Hash(),
			number: block.NumberU64(),
			time:   time.Now(),
		},
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	return m.addPendingLocked(block.Hash(), state, retainedBlockSize(block))
}

func noopFetchWitness(common.Hash, chan *eth.Response) (*eth.Request, error) {
	return nil, nil
}

func TestPendingWitnessPerPeerCap(t *testing.T) {
	m := newBoundsTestManager(t)

	var first *types.Block
	for i := 0; i < maxPendingWitnessPerPeer; i++ {
		block := sizedTestBlock(boundsTestHead+1, byte(i), 0)
		if i == 0 {
			first = block
		}
		m.handleNeed(&injectBlockNeedWitnessMsg{origin: "a", block: block, fetchWitness: noopFetchWitness})
		if !m.isPending(block.Hash()) {
			t.Fatalf("block %d from a not pending", i)
		}
	}

	over := sizedTestBlock(boundsTestHead+1, 0xff, 0)
	limited := witnessPendingPeerLimitMeter.Snapshot().Count()
	m.handleNeed(&injectBlockNeedWitnessMsg{origin: "a", block: over, fetchWitness: noopFetchWitness})
	if m.isPending(over.Hash()) {
		t.Fatal("block past the per-peer cap is pending")
	}
	if got := witnessPendingPeerLimitMeter.Snapshot().Count() - limited; got != 1 {
		t.Errorf("peer limit meter marked %d times, want 1", got)
	}

	other := sizedTestBlock(boundsTestHead+1, 0xfe, 0)
	m.handleNeed(&injectBlockNeedWitnessMsg{origin: "b", block: other, fetchWitness: noopFetchWitness})
	if !m.isPending(other.Hash()) {
		t.Fatal("block from another peer not pending")
	}

	m.forget(first.Hash())
	m.handleNeed(&injectBlockNeedWitnessMsg{origin: "a", block: over, fetchWitness: noopFetchWitness})
	if !m.isPending(over.Hash()) {
		t.Fatal("block not pending after the peer freed an entry")
	}
}

func TestPendingWitnessByteBudget(t *testing.T) {
	const extra = 1000

	type entry struct {
		origin string
		number uint64
	}
	tests := []struct {
		name     string
		stored   []entry
		incoming entry
		admitted bool
		evicted  int // index into stored, -1 for none
	}{
		{
			name:     "evicts the farthest from head",
			stored:   []entry{{"a", boundsTestHead + 1}, {"b", boundsTestHead + 50}, {"c", boundsTestHead + 2}},
			incoming: entry{"d", boundsTestHead + 1},
			admitted: true,
			evicted:  1,
		},
		{
			name:     "rejects an incoming block farther than every stored one",
			stored:   []entry{{"a", boundsTestHead + 1}, {"b", boundsTestHead + 1}, {"c", boundsTestHead + 2}},
			incoming: entry{"d", boundsTestHead + 40},
			admitted: false,
			evicted:  -1,
		},
		{
			name:     "at equal distance evicts from the peer holding the most bytes",
			stored:   []entry{{"a", boundsTestHead + 1}, {"b", boundsTestHead + 1}, {"b", boundsTestHead + 1}},
			incoming: entry{"c", boundsTestHead + 1},
			admitted: true,
			evicted:  1, // either b entry; checked by origin below
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stored := make([]*types.Block, len(tt.stored))
			for i, e := range tt.stored {
				stored[i] = sizedTestBlock(e.number, byte(i), extra)
			}
			incoming := sizedTestBlock(tt.incoming.number, 0xff, extra)

			m := newBoundsTestManager(t)
			m.pendingBytesLimit = uint64(len(tt.stored)) * retainedBlockSize(stored[0])
			for i, e := range tt.stored {
				if !addTestPending(m, e.origin, stored[i]) {
					t.Fatalf("stored block %d not added", i)
				}
			}

			if got := addTestPending(m, tt.incoming.origin, incoming); got != tt.admitted {
				t.Fatalf("admitted = %v, want %v", got, tt.admitted)
			}

			missing := []int{}
			for i, b := range stored {
				if !m.isPending(b.Hash()) {
					missing = append(missing, i)
				}
			}
			switch {
			case tt.evicted < 0 && len(missing) != 0:
				t.Fatalf("evicted %v, want none", missing)
			case tt.evicted >= 0 && len(missing) != 1:
				t.Fatalf("evicted %v, want exactly one", missing)
			case tt.evicted >= 0 && tt.stored[missing[0]].origin != tt.stored[tt.evicted].origin:
				t.Fatalf("evicted entry from %q, want %q", tt.stored[missing[0]].origin, tt.stored[tt.evicted].origin)
			}
			if m.pendingBytes > m.pendingBytesLimit {
				t.Fatalf("pendingBytes %d over limit %d", m.pendingBytes, m.pendingBytesLimit)
			}
		})
	}
}

func TestPendingWitnessBoundsReleased(t *testing.T) {
	tests := []struct {
		name   string
		remove func(m *witnessManager, block *types.Block)
	}{
		{"forget", func(m *witnessManager, b *types.Block) { m.forget(b.Hash()) }},
		{"mark unavailable", func(m *witnessManager, b *types.Block) { m.markWitnessUnavailable(b.Hash()) }},
		{"hard fetch failure", func(m *witnessManager, b *types.Block) {
			m.handleWitnessFetchFailureExt(b.Hash(), "", errors.New("test"), true)
		}},
		{"fetch success", func(m *witnessManager, b *types.Block) {
			m.handleWitnessFetchSuccess("peer", b.Hash(), createTestWitnessForBlock(b), time.Now(), WitnessFromProducer)
		}},
		{"invalid state swept", func(m *witnessManager, b *types.Block) {
			m.mu.Lock()
			defer m.mu.Unlock()
			m.pending[b.Hash()].op = nil
			m.collectReadyHashesLocked(time.Now())
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newBoundsTestManager(t)
			block := sizedTestBlock(boundsTestHead+1, 1, 100)
			m.handleNeed(&injectBlockNeedWitnessMsg{origin: "a", block: block, fetchWitness: noopFetchWitness})

			m.mu.Lock()
			if m.pendingBytes != retainedBlockSize(block) || m.pendingPerPeer["a"] != 1 {
				m.mu.Unlock()
				t.Fatalf("after add: bytes %d, per peer %v", m.pendingBytes, m.pendingPerPeer)
			}
			m.mu.Unlock()

			tt.remove(m, block)

			m.mu.Lock()
			defer m.mu.Unlock()
			if len(m.pending) != 0 || m.pendingBytes != 0 || len(m.pendingPerPeer) != 0 {
				t.Fatalf("after remove: pending %d, bytes %d, per peer %v", len(m.pending), m.pendingBytes, m.pendingPerPeer)
			}
		})
	}
}

func TestPendingWitnessEvictionOrderAroundHead(t *testing.T) {
	const extra = 1000

	tests := []struct {
		name    string
		stored  []uint64 // block numbers, one origin each
		evicted int      // index into stored
	}{
		{"block at the head goes before the next block", []uint64{boundsTestHead, boundsTestHead + 1}, 0},
		{"block behind the head goes before one far ahead", []uint64{boundsTestHead + 50, boundsTestHead - 5}, 1},
		{"farthest behind goes first among stale blocks", []uint64{boundsTestHead, boundsTestHead - 5}, 1},
		{"block just behind the head goes before one at the head", []uint64{boundsTestHead, boundsTestHead - 1}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newBoundsTestManager(t)
			m.pendingBytesLimit = 0
			stored := make([]*types.Block, len(tt.stored))
			for i, number := range tt.stored {
				stored[i] = sizedTestBlock(number, byte(i), extra)
				m.pendingBytesLimit += retainedBlockSize(stored[i])
			}
			for i, b := range stored {
				if !addTestPending(m, string(rune('a'+i)), b) {
					t.Fatalf("stored block %d not added", i)
				}
			}

			incoming := sizedTestBlock(boundsTestHead+1, 0xff, extra)
			evicted := witnessPendingEvictMeter.Snapshot().Count()
			if !addTestPending(m, "z", incoming) {
				t.Fatal("next block rejected")
			}
			if got := witnessPendingEvictMeter.Snapshot().Count() - evicted; got != 1 {
				t.Errorf("evict meter marked %d times, want 1", got)
			}
			for i, b := range stored {
				if got, want := m.isPending(b.Hash()), i != tt.evicted; got != want {
					t.Errorf("stored block %d (number %d) pending = %v, want %v", i, tt.stored[i], got, want)
				}
			}
		})
	}
}

func TestPendingWitnessReplacesLargerBlockFromSamePeer(t *testing.T) {
	large := sizedTestBlock(boundsTestHead+1, 1, 3000)
	small := sizedTestBlock(boundsTestHead+1, 2, 1000)

	m := newBoundsTestManager(t)
	m.pendingBytesLimit = retainedBlockSize(large)
	if !addTestPending(m, "a", large) {
		t.Fatal("large block not added")
	}

	if !addTestPending(m, "a", small) {
		t.Fatal("smaller block from the same peer rejected")
	}
	if m.isPending(large.Hash()) {
		t.Error("larger block kept")
	}
}

func TestPendingWitnessBoundsRejectOtherInserts(t *testing.T) {
	tests := []struct {
		name   string
		insert func(m *witnessManager, origin string, block *types.Block)
	}{
		{"filter result", func(m *witnessManager, origin string, b *types.Block) {
			m.handleFilterResult(createTestBlockAnnounce(origin, b, noopFetchWitness), b)
		}},
		{"completed body", func(m *witnessManager, origin string, b *types.Block) {
			m.checkCompleting(createTestBlockAnnounce(origin, b, noopFetchWitness), b)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newBoundsTestManager(t)
			for i := 0; i < maxPendingWitnessPerPeer; i++ {
				if !addTestPending(m, "a", sizedTestBlock(boundsTestHead+1, byte(i), 0)) {
					t.Fatalf("block %d not added", i)
				}
			}

			over := sizedTestBlock(boundsTestHead+1, 0xff, 0)
			tt.insert(m, "a", over)
			if m.isPending(over.Hash()) {
				t.Fatal("block past the per-peer cap is pending")
			}

			other := sizedTestBlock(boundsTestHead+1, 0xfe, 0)
			tt.insert(m, "b", other)
			if !m.isPending(other.Hash()) {
				t.Fatal("block from a peer under the cap is not pending")
			}
		})
	}
}

func TestPendingWitnessDuplicateInsertCountedOnce(t *testing.T) {
	m := newBoundsTestManager(t)
	block := sizedTestBlock(boundsTestHead+1, 1, 100)

	if !addTestPending(m, "a", block) || !addTestPending(m, "b", block) {
		t.Fatal("insert of a pending block reported as rejected")
	}

	m.mu.Lock()
	if m.pendingBytes != retainedBlockSize(block) || len(m.pendingPerPeer) != 1 || m.pendingPerPeer["a"] != 1 {
		m.mu.Unlock()
		t.Fatalf("after duplicate insert: bytes %d, per peer %v", m.pendingBytes, m.pendingPerPeer)
	}
	m.mu.Unlock()

	m.forget(block.Hash())

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pendingBytes != 0 || len(m.pendingPerPeer) != 0 {
		t.Fatalf("after forget: bytes %d, per peer %v", m.pendingBytes, m.pendingPerPeer)
	}
}

func TestPendingWitnessRejectLeavesPendingUntouched(t *testing.T) {
	far := sizedTestBlock(boundsTestHead+50, 1, 1000) // ranked below incoming
	near := sizedTestBlock(boundsTestHead+1, 2, 3000) // ranked above incoming
	incoming := sizedTestBlock(boundsTestHead+10, 3, 3000)

	m := newBoundsTestManager(t)
	m.pendingBytesLimit = retainedBlockSize(far) + retainedBlockSize(near)
	if !addTestPending(m, "a", far) || !addTestPending(m, "b", near) {
		t.Fatal("stored blocks not added")
	}

	rejected := witnessPendingRejectMeter.Snapshot().Count()
	evicted := witnessPendingEvictMeter.Snapshot().Count()
	if addTestPending(m, "c", incoming) {
		t.Fatal("block that can't fit was admitted")
	}
	if got := witnessPendingRejectMeter.Snapshot().Count() - rejected; got != 1 {
		t.Errorf("reject meter marked %d times, want 1", got)
	}
	if got := witnessPendingEvictMeter.Snapshot().Count() - evicted; got != 0 {
		t.Errorf("evict meter marked %d times, want 0", got)
	}
	if !m.isPending(far.Hash()) || !m.isPending(near.Hash()) {
		t.Error("a stored block was evicted for a block that was then rejected")
	}
}

func TestEvictionRankLess(t *testing.T) {
	ahead := evictionRank{number: 205, peerBytes: 3000, size: 100}
	stale := evictionRank{stale: true, number: 195, peerBytes: 3000, size: 100}
	with := func(base evictionRank, f func(r *evictionRank)) evictionRank {
		r := base
		f(&r)
		return r
	}

	tests := []struct {
		name string
		r, o evictionRank
		want bool
	}{
		{"verified beats unverified even when stale with more origin bytes", with(stale, func(r *evictionRank) { r.verified = true; r.peerBytes = 9000 }), ahead, true},
		{"unverified loses to verified", ahead, with(stale, func(r *evictionRank) { r.verified = true }), false},
		{"verified: ahead beats stale", with(ahead, func(r *evictionRank) { r.verified = true }), with(stale, func(r *evictionRank) { r.verified = true }), true},
		{"ahead beats stale", ahead, stale, true},
		{"stale loses to ahead", stale, ahead, false},
		{"ahead: nearer beats farther", with(ahead, func(r *evictionRank) { r.number = 204 }), ahead, true},
		{"ahead: farther loses even with fewer origin bytes", with(ahead, func(r *evictionRank) { r.number = 206; r.peerBytes = 0 }), ahead, false},
		{"stale: nearer beats farther", with(stale, func(r *evictionRank) { r.number = 196 }), stale, true},
		{"stale: farther loses even with fewer origin bytes", with(stale, func(r *evictionRank) { r.number = 194; r.peerBytes = 0 }), stale, false},
		{"ahead: fewer origin bytes beat more at equal height", with(ahead, func(r *evictionRank) { r.peerBytes = 2000 }), ahead, true},
		{"ahead: more origin bytes lose at equal height", with(ahead, func(r *evictionRank) { r.peerBytes = 4000; r.size = 1 }), ahead, false},
		{"stale: fewer origin bytes beat more at equal height", with(stale, func(r *evictionRank) { r.peerBytes = 2000 }), stale, true},
		{"stale: more origin bytes lose at equal height", with(stale, func(r *evictionRank) { r.peerBytes = 4000; r.size = 1 }), stale, false},
		{"smaller beats larger otherwise equal", with(ahead, func(r *evictionRank) { r.size = 99 }), ahead, true},
		{"equal ranks are not less", ahead, ahead, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.r.less(tt.o); got != tt.want {
				t.Errorf("less = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRetainedBlockSizeChargesPerTransaction(t *testing.T) {
	txs := make([]*types.Transaction, 1000)
	for i := range txs {
		txs[i] = types.NewTx(&types.LegacyTx{Nonce: uint64(i)})
	}
	block := types.NewBlock(&types.Header{Number: big.NewInt(1)}, &types.Body{Transactions: txs}, nil, trie.NewStackTrie(nil))

	if got, want := retainedBlockSize(block), block.Size()+pendingWitnessEntryOverhead+1000*pendingWitnessTxOverhead; got != want {
		t.Fatalf("retainedBlockSize = %d, want %d", got, want)
	}
	empty := sizedTestBlock(1, 0, 0)
	if got, want := retainedBlockSize(empty), empty.Size()+pendingWitnessEntryOverhead; got != want {
		t.Fatalf("retainedBlockSize of an empty block = %d, want %d", got, want)
	}
}

func TestSetWitnessPendingLimits(t *testing.T) {
	tests := []struct {
		name             string
		perPeer, maxMB   uint64
		maxEntries       uint64
		wantPerPeer      int
		wantByteLimit    uint64
		wantEntriesLimit int
	}{
		{"zero keeps defaults", 0, 0, 0, maxPendingWitnessPerPeer, maxPendingWitnessBytes, maxPendingWitnessEntries},
		{"overrides all", 4, 64, 32, 4, 64 * 1024 * 1024, 32},
		{"overrides only the byte budget", 0, 64, 0, maxPendingWitnessPerPeer, 64 * 1024 * 1024, maxPendingWitnessEntries},
		{"small byte budget is raised to the floor", 0, 1, 0, maxPendingWitnessPerPeer, minPendingWitnessPeerBytes, maxPendingWitnessEntries},
		{"huge values saturate", math.MaxUint64, math.MaxUint64>>20 + 1, math.MaxUint64, math.MaxInt, math.MaxUint64, math.MaxInt},
		{"largest MiB value that fits", 1, math.MaxUint64 >> 20, 1, 1, (math.MaxUint64 >> 20) << 20, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := NewBlockFetcher(false, nil, func(common.Hash) *types.Block { return nil }, nil, nil,
				func() uint64 { return 0 }, nil, nil, nil, func(string) {}, false, true, 0, nil, nil)
			f.SetWitnessPendingLimits(tt.perPeer, tt.maxMB, tt.maxEntries)

			perPeer, maxBytes, maxEntries := f.WitnessPendingLimits()
			if perPeer != tt.wantPerPeer || maxBytes != tt.wantByteLimit || maxEntries != tt.wantEntriesLimit {
				t.Fatalf("limits = (%d, %d, %d), want (%d, %d, %d)", perPeer, maxBytes, maxEntries, tt.wantPerPeer, tt.wantByteLimit, tt.wantEntriesLimit)
			}
		})
	}
}

func TestPendingWitnessMaxAge(t *testing.T) {
	tests := []struct {
		name    string
		age     time.Duration
		backoff bool // next fetch scheduled in the future
		expired bool
	}{
		{"recent entry stays", 10 * time.Second, false, false},
		{"old entry expires", maxPendingWitnessAge + time.Second, false, true},
		{"old entry in backoff expires", maxPendingWitnessAge + time.Second, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newBoundsTestManager(t)
			block := sizedTestBlock(boundsTestHead+1, 1, 0)
			if !addTestPending(m, "a", block) {
				t.Fatal("block not added")
			}

			now := time.Now()
			m.mu.Lock()
			state := m.pending[block.Hash()]
			state.addedAt = now.Add(-tt.age)
			if tt.backoff {
				state.announce.time = now.Add(time.Second)
			}
			_, unavailable := m.collectReadyHashesLocked(now)
			m.mu.Unlock()

			if got := len(unavailable) == 1 && unavailable[0] == block.Hash(); got != tt.expired {
				t.Fatalf("expired = %v, want %v", got, tt.expired)
			}
		})
	}
}

func TestPendingWitnessForgetPeer(t *testing.T) {
	m := newBoundsTestManager(t)
	var gone, kept []*types.Block
	for i := 0; i < 3; i++ {
		gone = append(gone, sizedTestBlock(boundsTestHead+1, byte(i), 100))
		gone[i].ReceivedFrom = "peer a"
		kept = append(kept, sizedTestBlock(boundsTestHead+1, byte(0x80+i), 100))
		kept[i].ReceivedFrom = "peer b"
		if !addTestPending(m, "a", gone[i]) || !addTestPending(m, "b", kept[i]) {
			t.Fatalf("blocks %d not added", i)
		}
	}
	bytesBefore := m.pendingBytes

	m.forgetPeer("a")
	m.forgetPeer("unknown")

	for i := range gone {
		if !m.isPending(gone[i].Hash()) || !m.isPending(kept[i].Hash()) {
			t.Fatalf("block %d dropped on disconnect", i)
		}
		if gone[i].ReceivedFrom != nil {
			t.Errorf("block %d still references the departed peer", i)
		}
		if kept[i].ReceivedFrom != "peer b" {
			t.Errorf("block %d lost its connected peer", i)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pendingPerPeer["a"] != 3 || m.pendingPerPeer["b"] != 3 || m.pendingBytes != bytesBefore {
		t.Fatalf("after forget: per peer %v, bytes %d (was %d)", m.pendingPerPeer, m.pendingBytes, bytesBefore)
	}
}

func TestBlockFetcherForgetWitnessPeer(t *testing.T) {
	f := NewBlockFetcher(false, nil, func(common.Hash) *types.Block { return nil }, nil, nil,
		func() uint64 { return boundsTestHead }, nil, nil, nil, func(string) {}, false, true, 0, nil, nil)
	block := sizedTestBlock(boundsTestHead+1, 1, 0)
	block.ReceivedFrom = "peer a"
	if !addTestPending(f.wm, "a", block) {
		t.Fatal("block not added")
	}

	f.ForgetWitnessPeer("a")

	if block.ReceivedFrom != nil || !f.wm.isPending(block.Hash()) {
		t.Fatalf("after ForgetWitnessPeer: ReceivedFrom %v, pending %v", block.ReceivedFrom, f.wm.isPending(block.Hash()))
	}
}

func TestRetainedBlockSizeChargesNestedFields(t *testing.T) {
	const auths, tuples, keys, blobs, syncs = 1000, 10, 50, 6, 20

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
		types.NewTx(&types.BlobTx{BlobHashes: make([]common.Hash, blobs), ChainID: uint256.NewInt(137), GasTipCap: uint256.NewInt(0), GasFeeCap: uint256.NewInt(0), Value: uint256.NewInt(0), BlobFeeCap: uint256.NewInt(0)}),
		types.NewTx(&types.StateSyncTx{StateSyncData: make([]*types.StateSyncData, syncs)}),
	}
	block := types.NewBlock(&types.Header{Number: big.NewInt(1)}, &types.Body{Transactions: txs}, nil, trie.NewStackTrie(nil))

	want := block.Size() + pendingWitnessEntryOverhead + 4*pendingWitnessTxOverhead + syncs*pendingWitnessStateSyncOverhead +
		auths*pendingWitnessAuthOverhead + blobs*pendingWitnessBlobHashOverhead +
		tuples*(pendingWitnessAccessTupleOverhead+keys*pendingWitnessStorageKeyOverhead)
	if got := retainedBlockSize(block); got != want {
		t.Fatalf("retainedBlockSize = %d, want %d", got, want)
	}
}

func TestPendingWitnessRejectsWithdrawalsAndUncles(t *testing.T) {
	empty := types.EmptyWithdrawalsHash
	tests := []struct {
		name  string
		block *types.Block
	}{
		{"withdrawals in the body", types.NewBlock(&types.Header{Number: big.NewInt(boundsTestHead + 1)}, &types.Body{Withdrawals: make([]*types.Withdrawal, 3)}, nil, trie.NewStackTrie(nil))},
		{"empty withdrawals list", types.NewBlock(&types.Header{Number: big.NewInt(boundsTestHead + 1)}, &types.Body{Withdrawals: []*types.Withdrawal{}}, nil, trie.NewStackTrie(nil))},
		{"withdrawals hash only", types.NewBlockWithHeader(&types.Header{Number: big.NewInt(boundsTestHead + 1), WithdrawalsHash: &empty})},
		{"uncles", types.NewBlock(&types.Header{Number: big.NewInt(boundsTestHead + 1)}, &types.Body{Uncles: []*types.Header{{Number: big.NewInt(boundsTestHead)}}}, nil, trie.NewStackTrie(nil))},
		{"non-empty uncle hash", types.NewBlockWithHeader(&types.Header{Number: big.NewInt(boundsTestHead + 1), UncleHash: common.HexToHash("0x01")})},
		{"blob sidecar", types.NewBlock(&types.Header{Number: big.NewInt(boundsTestHead + 1)}, &types.Body{Transactions: []*types.Transaction{
			types.NewTx(&types.BlobTx{ChainID: uint256.NewInt(137), GasTipCap: uint256.NewInt(0), GasFeeCap: uint256.NewInt(0), Value: uint256.NewInt(0), BlobFeeCap: uint256.NewInt(0), Sidecar: &types.BlobTxSidecar{}}),
		}}, nil, trie.NewStackTrie(nil))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newBoundsTestManager(t)
			rejected := witnessPendingRejectMeter.Snapshot().Count()
			m.handleNeed(&injectBlockNeedWitnessMsg{origin: "a", block: tt.block, fetchWitness: noopFetchWitness})
			if m.isPending(tt.block.Hash()) {
				t.Fatal("block with fields Bor rejects is pending")
			}
			if got := witnessPendingRejectMeter.Snapshot().Count() - rejected; got != 1 {
				t.Errorf("reject meter marked %d times, want 1", got)
			}
		})
	}
}

// A retry after a witness import failure carries a block whose header already
// passed verification, so a peer holding its full allowance can't make the
// node drop it.
func TestPendingWitnessRetryAfterImportFailureSkipsPeerCap(t *testing.T) {
	m := newBoundsTestManager(t)
	for i := 0; i < maxPendingWitnessPerPeer; i++ {
		if !addTestPending(m, "a", sizedTestBlock(boundsTestHead+1, byte(i), 0)) {
			t.Fatalf("block %d not added", i)
		}
	}

	block := sizedTestBlock(boundsTestHead+1, 0xff, 0)
	m.retryAfterImportFailure(&blockOrHeaderInject{origin: "a", block: block, fetchWitness: noopFetchWitness, headerVerified: true})
	if !m.isPending(block.Hash()) {
		t.Fatal("verified retry rejected by the per-peer cap")
	}

	// The byte budget still applies.
	m2 := newBoundsTestManager(t)
	m2.pendingBytesLimit = 1
	other := sizedTestBlock(boundsTestHead+1, 0xfe, 0)
	m2.retryAfterImportFailure(&blockOrHeaderInject{origin: "a", block: other, fetchWitness: noopFetchWitness, headerVerified: true})
	if m2.isPending(other.Hash()) {
		t.Fatal("verified retry admitted past the byte budget")
	}
}

// A retry after a failed import carries a header that already passed
// verification, so forged blocks must never evict it, and it must be able to
// evict them.
func TestPendingWitnessVerifiedRetryOutranksUnverified(t *testing.T) {
	const extra = 1000

	t.Run("forged block can't evict a verified retry", func(t *testing.T) {
		m := newBoundsTestManager(t)
		retry := sizedTestBlock(boundsTestHead+1, 1, extra)
		m.pendingBytesLimit = retainedBlockSize(retry)
		m.retryAfterImportFailure(&blockOrHeaderInject{origin: "a", block: retry, fetchWitness: noopFetchWitness, headerVerified: true})
		if !m.isPending(retry.Hash()) {
			t.Fatal("retry not pending")
		}

		forged := sizedTestBlock(boundsTestHead+1, 2, extra)
		if addTestPending(m, "z", forged) {
			t.Fatal("forged block admitted over a verified retry")
		}
		if !m.isPending(retry.Hash()) {
			t.Fatal("verified retry evicted")
		}
	})

	t.Run("verified retry evicts forged blocks", func(t *testing.T) {
		m := newBoundsTestManager(t)
		forged := []*types.Block{sizedTestBlock(boundsTestHead+1, 1, extra), sizedTestBlock(boundsTestHead+1, 2, extra)}
		m.pendingBytesLimit = retainedBlockSize(forged[0]) + retainedBlockSize(forged[1])
		for i, b := range forged {
			if !addTestPending(m, string(rune('a'+i)), b) {
				t.Fatalf("forged block %d not added", i)
			}
		}

		retry := sizedTestBlock(boundsTestHead+1, 3, extra)
		m.retryAfterImportFailure(&blockOrHeaderInject{origin: "z", block: retry, fetchWitness: noopFetchWitness, headerVerified: true})
		if !m.isPending(retry.Hash()) {
			t.Fatal("verified retry rejected by a budget full of forged blocks")
		}
		if m.isPending(forged[0].Hash()) && m.isPending(forged[1].Hash()) {
			t.Fatal("no forged block evicted")
		}
	})
}

// Chain sync can import a block without going through the witness manager. A
// peer at its cap must not be refused because of entries for blocks that are
// already in the chain.
func TestPendingWitnessCapPrunesImportedEntries(t *testing.T) {
	m := newBoundsTestManager(t)
	imported := make(map[common.Hash]*types.Block)
	m.parentGetBlock = func(hash common.Hash) *types.Block { return imported[hash] }

	var blocks []*types.Block
	for i := 0; i < maxPendingWitnessPerPeer; i++ {
		number := uint64(boundsTestHead + 1)
		if i < 3 {
			number = boundsTestHead - uint64(i) // at or below the head
		}
		b := sizedTestBlock(number, byte(i), 0)
		blocks = append(blocks, b)
		if !addTestPending(m, "a", b) {
			t.Fatalf("block %d not added", i)
		}
	}

	next := sizedTestBlock(boundsTestHead+2, 0xff, 0)
	if addTestPending(m, "a", next) {
		t.Fatal("block past the cap admitted with nothing imported")
	}

	// Two of the blocks at or below the head are now in the chain.
	imported[blocks[0].Hash()] = blocks[0]
	imported[blocks[1].Hash()] = blocks[1]
	if !addTestPending(m, "a", next) {
		t.Fatal("block refused although imported entries held the allowance")
	}
	if m.isPending(blocks[0].Hash()) || m.isPending(blocks[1].Hash()) {
		t.Error("imported entries kept")
	}
	if !m.isPending(blocks[2].Hash()) {
		t.Error("an entry that isn't imported was pruned")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if got := m.pendingPerPeer["a"]; got != maxPendingWitnessPerPeer-1 {
		t.Fatalf("per-peer count = %d, want %d", got, maxPendingWitnessPerPeer-1)
	}
}

// A verified retry neither uses up its origin's allowance nor survives a
// disconnect holding the departed peer.
func TestPendingWitnessVerifiedRetryNotCountedPerPeer(t *testing.T) {
	m := newBoundsTestManager(t)
	retry := sizedTestBlock(boundsTestHead+1, 1, 0)
	retry.ReceivedFrom = "peer a"
	m.retryAfterImportFailure(&blockOrHeaderInject{origin: "a", block: retry, fetchWitness: noopFetchWitness, headerVerified: true})

	m.mu.Lock()
	count, bytes := m.pendingPerPeer["a"], m.pendingBytes
	m.mu.Unlock()
	if count != 0 || bytes != retainedBlockSize(retry) {
		t.Fatalf("after retry: per-peer count %d, bytes %d", count, bytes)
	}

	for i := 0; i < maxPendingWitnessPerPeer; i++ {
		if !addTestPending(m, "a", sizedTestBlock(boundsTestHead+1, byte(0x10+i), 0)) {
			t.Fatalf("block %d refused; the retry used up the allowance", i)
		}
	}

	m.forgetPeer("a")
	if retry.ReceivedFrom != nil {
		t.Error("verified retry still references the departed peer")
	}

	m.forget(retry.Hash())
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pendingPerPeer["a"] != maxPendingWitnessPerPeer {
		t.Fatalf("removing the retry changed the per-peer count to %d", m.pendingPerPeer["a"])
	}
}

func TestPendingWitnessEvictsSeveralVictims(t *testing.T) {
	m := newBoundsTestManager(t)
	small := []*types.Block{
		sizedTestBlock(boundsTestHead+30, 1, 0),
		sizedTestBlock(boundsTestHead+20, 2, 0),
		sizedTestBlock(boundsTestHead+10, 3, 0),
	}
	m.pendingBytesLimit = 0
	for i, b := range small {
		m.pendingBytesLimit += retainedBlockSize(b)
		if !addTestPending(m, string(rune('a'+i)), b) {
			t.Fatalf("block %d not added", i)
		}
	}

	// Bigger than one small block, smaller than two: two victims are needed.
	incoming := sizedTestBlock(boundsTestHead+1, 0xff, 1000)
	if size := retainedBlockSize(incoming); size <= retainedBlockSize(small[0]) || size > 2*retainedBlockSize(small[0]) {
		t.Fatalf("test setup: incoming size %d not between one and two small blocks", size)
	}
	evicted := witnessPendingEvictMeter.Snapshot().Count()
	if !addTestPending(m, "z", incoming) {
		t.Fatal("incoming block rejected")
	}
	if got := witnessPendingEvictMeter.Snapshot().Count() - evicted; got != 2 {
		t.Fatalf("evicted %d blocks, want 2", got)
	}
	if m.isPending(small[0].Hash()) || m.isPending(small[1].Hash()) || !m.isPending(small[2].Hash()) {
		t.Fatal("evicted the wrong blocks: the two farthest from the head should go")
	}
}

// An evicted block may arrive again; it must not inherit stale WIT2 state.
func TestPendingWitnessEvictionClearsSignedHashState(t *testing.T) {
	m := newBoundsTestManager(t)
	far := sizedTestBlock(boundsTestHead+50, 1, 0)
	m.pendingBytesLimit = retainedBlockSize(far)
	if !addTestPending(m, "a", far) {
		t.Fatal("block not added")
	}
	m.quarantineSignedHash(far.Hash())

	if !addTestPending(m, "b", sizedTestBlock(boundsTestHead+1, 2, 0)) {
		t.Fatal("nearer block rejected")
	}
	if m.isPending(far.Hash()) {
		t.Fatal("far block not evicted")
	}
	if m.isSignedHashQuarantined(far.Hash()) {
		t.Fatal("evicted block kept its signed-hash quarantine")
	}
}

// Only a full header check makes a retry trusted: ErrFutureBlock comes back
// before the seal is verified, so such a block could be forged.
func TestPendingWitnessUnverifiedRetryKeepsPeerCap(t *testing.T) {
	m := newBoundsTestManager(t)
	for i := 0; i < maxPendingWitnessPerPeer; i++ {
		if !addTestPending(m, "a", sizedTestBlock(boundsTestHead+1, byte(i), 0)) {
			t.Fatalf("block %d not added", i)
		}
	}
	block := sizedTestBlock(boundsTestHead+1, 0xff, 0)
	m.retryAfterImportFailure(&blockOrHeaderInject{origin: "a", block: block, fetchWitness: noopFetchWitness})
	if m.isPending(block.Hash()) {
		t.Fatal("retry without a verified header skipped the per-peer cap")
	}
}

func TestPendingWitnessEntryCap(t *testing.T) {
	newFull := func(t *testing.T) (*witnessManager, []*types.Block) {
		m := newBoundsTestManager(t)
		m.pendingEntriesLimit = 3
		stored := []*types.Block{
			sizedTestBlock(boundsTestHead+30, 1, 0),
			sizedTestBlock(boundsTestHead+2, 2, 0),
			sizedTestBlock(boundsTestHead+1, 3, 0),
		}
		for i, b := range stored {
			if !addTestPending(m, string(rune('a'+i)), b) {
				t.Fatalf("block %d not added", i)
			}
		}
		return m, stored
	}

	t.Run("evicts the worst entry when full", func(t *testing.T) {
		m, stored := newFull(t)
		incoming := sizedTestBlock(boundsTestHead+1, 0xff, 0)
		if !addTestPending(m, "z", incoming) {
			t.Fatal("incoming block rejected")
		}
		if m.isPending(stored[0].Hash()) || !m.isPending(stored[1].Hash()) || !m.isPending(stored[2].Hash()) {
			t.Fatal("expected only the farthest block to be evicted")
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if len(m.pending) != 3 {
			t.Fatalf("pending holds %d entries, cap is 3", len(m.pending))
		}
	})

	t.Run("rejects an incoming block worse than every entry", func(t *testing.T) {
		m, stored := newFull(t)
		if addTestPending(m, "z", sizedTestBlock(boundsTestHead+40, 0xff, 0)) {
			t.Fatal("worst block admitted over the entry cap")
		}
		for i, b := range stored {
			if !m.isPending(b.Hash()) {
				t.Fatalf("block %d evicted for a rejected block", i)
			}
		}
	})
}

// One origin may hold at most its share of the budget, so a single forged
// block charged near the whole budget is refused outright.
func TestPendingWitnessPeerByteShare(t *testing.T) {
	m := newBoundsTestManager(t)
	small := sizedTestBlock(boundsTestHead+1, 1, 0)
	m.pendingPeerBytesLimit = 2 * retainedBlockSize(small)

	if !addTestPending(m, "a", small) || !addTestPending(m, "a", sizedTestBlock(boundsTestHead+1, 2, 0)) {
		t.Fatal("blocks within the share refused")
	}
	if addTestPending(m, "a", sizedTestBlock(boundsTestHead+1, 3, 0)) {
		t.Fatal("block past the origin's byte share admitted")
	}
	if !addTestPending(m, "b", sizedTestBlock(boundsTestHead+1, 4, 0)) {
		t.Fatal("another origin refused")
	}
	if addTestPending(m, "c", sizedTestBlock(boundsTestHead+1, 5, 3000)) {
		t.Fatal("one block bigger than an origin's share admitted")
	}
}

func TestPeerBytesLimit(t *testing.T) {
	tests := []struct {
		name     string
		maxBytes uint64
		want     uint64
	}{
		{"default budget", maxPendingWitnessBytes, maxPendingWitnessBytes / pendingWitnessPeerByteShare},
		{"small budget keeps the floor", 1 << 20, minPendingWitnessPeerBytes},
		{"budget where the share equals the floor", pendingWitnessPeerByteShare * minPendingWitnessPeerBytes, minPendingWitnessPeerBytes},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := peerBytesLimit(tt.maxBytes); got != tt.want {
				t.Fatalf("peerBytesLimit(%d) = %d, want %d", tt.maxBytes, got, tt.want)
			}
		})
	}
}

// The real block R is relayed first by a peer that also sends a forged block;
// another peer holds a large forged block; a fresh peer then sends a forged
// block at the same height. The origin holding the most bytes goes first, not
// the one holding the most entries, so R stays.
func TestPendingWitnessEvictsOriginHoldingMostBytes(t *testing.T) {
	m := newBoundsTestManager(t)
	real := sizedTestBlock(boundsTestHead+1, 1, 100) // bigger than tiny, so ranking by entries would pick it
	tiny := sizedTestBlock(boundsTestHead+1, 2, 0)
	big := sizedTestBlock(boundsTestHead+1, 3, 3000)
	if !addTestPending(m, "a", real) || !addTestPending(m, "a", tiny) || !addTestPending(m, "c", big) {
		t.Fatal("setup blocks not added")
	}
	m.pendingBytesLimit = m.pendingBytes // full

	if !addTestPending(m, "b", sizedTestBlock(boundsTestHead+1, 4, 0)) {
		t.Fatal("incoming block rejected")
	}
	if !m.isPending(real.Hash()) {
		t.Fatal("real block evicted")
	}
	if m.isPending(big.Hash()) {
		t.Fatal("the origin holding the most bytes kept its block")
	}
}

// A small configured budget must not refuse an honest block that fits the
// floor, even with pending empty.
func TestSmallWitnessBudgetStillAdmitsHonestBlock(t *testing.T) {
	f := NewBlockFetcher(false, nil, func(common.Hash) *types.Block { return nil }, nil, nil,
		func() uint64 { return boundsTestHead }, nil, nil, nil, func(string) {}, false, true, 0, nil, nil)
	f.SetWitnessPendingLimits(0, 1, 0)

	block := sizedTestBlock(boundsTestHead+1, 1, 2<<20) // ~2 MiB, over the configured 1 MiB
	if !addTestPending(f.wm, "a", block) {
		t.Fatal("honest-sized block refused under a small configured budget")
	}
}
