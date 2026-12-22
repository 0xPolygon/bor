package fetcher

import (
	"sort"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/metrics"
)

// Blocks enter witnessManager.pending before their header is verified, so a
// peer can hand us any number of distinct hashes. These bounds keep that map
// from growing with whatever peers send.
const (
	// maxPendingWitnessPerPeer caps the entries one origin can hold. An honest
	// peer at the chain tip has one or two blocks awaiting witnesses.
	maxPendingWitnessPerPeer = 16

	// maxPendingWitnessBytes caps the retained size of all blocks held (see
	// retainedBlockSize).
	maxPendingWitnessBytes = 256 * 1024 * 1024

	// maxPendingWitnessEntries caps the number of blocks held, whatever their
	// size. New node IDs are free, so the per-peer cap alone doesn't bound the
	// count, and admission over budget scans and sorts all of pending. Honest
	// load is a few entries.
	maxPendingWitnessEntries = 1024

	// pendingWitnessPeerByteShare is the fraction of the byte budget one origin
	// may hold (1/8, 32 MiB by default), so a single peer's blocks can't fill
	// the budget and force everyone else's out. Neither the share nor the
	// budget itself drops below minPendingWitnessPeerBytes, so a small
	// configured budget can't refuse an honest block, which is charged a few
	// MiB at most.
	pendingWitnessPeerByteShare = 8
	minPendingWitnessPeerBytes  = 16 * 1024 * 1024

	// pendingWitnessTxOverhead is the heap a decoded transaction keeps beyond
	// its encoded bytes, rounded up from a measured ~335 B. A block of small
	// transactions decodes to tens of times its wire size.
	pendingWitnessTxOverhead = 384

	// pendingWitnessEntryOverhead is the fixed heap of one pending entry
	// beyond the block's encoded bytes: the decoded Block and header structs,
	// the entry's own structs and map slot (measured ~840 B), and the per-block
	// witness requester closure with its tried map. Without it a flood of
	// minimal headers retains over twice the budget.
	pendingWitnessEntryOverhead = 1536

	// Nested transaction fields decode to more than their encoded bytes too,
	// so they're charged per item, rounded up from the measured heap beyond
	// the minimum wire size: a SetCode authorization keeps ~215 B for 27 on
	// the wire, an access-list tuple ~90 B for 23, a storage key ~77 B for 33.
	// Blob hashes decode like storage keys. A Bor state-sync entry keeps ~162 B
	// for 58.
	pendingWitnessAuthOverhead        = 192
	pendingWitnessAccessTupleOverhead = 72
	pendingWitnessStorageKeyOverhead  = 48
	pendingWitnessBlobHashOverhead    = 48
	pendingWitnessStateSyncOverhead   = 112

	// maxPendingWitnessAge bounds how long a block stays pending, whatever its
	// retries. Empty answers back off to a second and unanswered fetches wait
	// out fetchTimeout, so maxWitnessFetchRetries alone can hold an entry for
	// minutes. An honest block gets its witness within seconds.
	maxPendingWitnessAge = time.Minute
)

// pendingExpired reports whether state has been pending longer than
// maxPendingWitnessAge. Entries stored without addPendingLocked never expire.
func pendingExpired(state *witnessRequestState, now time.Time) bool {
	return !state.addedAt.IsZero() && now.Sub(state.addedAt) > maxPendingWitnessAge
}

// hasFieldsBorRejects reports whether block carries something no valid Bor
// block can: withdrawals in the body or header (ErrUnexpectedWithdrawals),
// uncles or a non-empty uncle hash (errUncleDetected, errInvalidUncleHash),
// or a transaction with a blob sidecar attached (validateBlobUsage).
func hasFieldsBorRejects(block *types.Block) bool {
	if block == nil {
		return false
	}
	if hasHeapFieldsBorRejects(block) {
		return true
	}

	return len(block.Uncles()) > 0 || block.UncleHash() != types.EmptyUncleHash
}

// hasHeapFieldsBorRejects reports whether block carries withdrawals (in the
// body or header) or a transaction with a blob sidecar. No valid Bor block
// has them, and retainedBlockSize charges them only at their encoded size,
// while their decoded form keeps several times that on the heap.
func hasHeapFieldsBorRejects(block *types.Block) bool {
	if block == nil {
		return false
	}
	if block.Withdrawals() != nil || block.Header().WithdrawalsHash != nil {
		return true
	}
	for _, tx := range block.Transactions() {
		if tx.BlobTxSidecar() != nil {
			return true
		}
	}

	return false
}

// retainedBlockSize estimates the heap a decoded block keeps while it waits
// for its witness. Block.Size alone is the RLP size, which undercounts blocks
// of many small transactions and transactions with long authorization or
// access lists.
func retainedBlockSize(block *types.Block) uint64 {
	size := block.Size() + pendingWitnessEntryOverhead
	for _, tx := range block.Transactions() {
		size += pendingWitnessTxOverhead
		size += uint64(len(tx.SetCodeAuthorizations())) * pendingWitnessAuthOverhead
		size += uint64(len(tx.BlobHashes())) * pendingWitnessBlobHashOverhead
		size += uint64(len(tx.GetStateSyncData())) * pendingWitnessStateSyncOverhead
		for _, tuple := range tx.AccessList() {
			size += pendingWitnessAccessTupleOverhead + uint64(len(tuple.StorageKeys))*pendingWitnessStorageKeyOverhead
		}
	}

	return size
}

var (
	witnessPendingPeerLimitMeter = metrics.NewRegisteredMeter("eth/fetcher/witness/pending/peerlimit", nil)
	witnessPendingEvictMeter     = metrics.NewRegisteredMeter("eth/fetcher/witness/pending/evict", nil)
	witnessPendingRejectMeter    = metrics.NewRegisteredMeter("eth/fetcher/witness/pending/reject", nil)
)

// evictionRank orders pending entries for eviction. Unverified blocks go
// before header-verified ones (headerVerified): a verified block is real, so
// a forged one must never displace it. Then blocks at or below the head: that
// height is already imported, and a peer can number a forged block there to
// sit closer to the head than the next real block. Then the farthest from the
// head, the origin holding the most bytes, and the largest block. Distance
// is compared through the block number directly (lower is nearer when ahead,
// higher is nearer when stale).
type evictionRank struct {
	verified  bool // header passed verifyHeader
	stale     bool // at or below the head
	number    uint64
	peerBytes uint64
	size      uint64
}

func (r evictionRank) less(o evictionRank) bool {
	switch {
	case r.verified != o.verified:
		return r.verified
	case r.stale != o.stale:
		return o.stale
	case !r.stale && r.number < o.number, r.stale && r.number > o.number:
		return true
	case !r.stale && r.number > o.number, r.stale && r.number < o.number:
		return false
	case r.peerBytes < o.peerBytes:
		return true
	case r.peerBytes > o.peerBytes:
		return false
	default:
		return r.size < o.size
	}
}

// setPendingLimits overrides the per-origin entry cap, the byte budget and the
// total entry cap. A zero value keeps the current limit, and the byte budget
// is raised to at least minPendingWitnessPeerBytes.
func (m *witnessManager) setPendingLimits(perPeer int, maxBytes uint64, maxEntries int) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if perPeer > 0 {
		m.pendingPeerLimit = perPeer
	}
	if maxBytes > 0 {
		m.pendingBytesLimit = max(maxBytes, minPendingWitnessPeerBytes)
		m.pendingPeerBytesLimit = peerBytesLimit(m.pendingBytesLimit)
	}
	if maxEntries > 0 {
		m.pendingEntriesLimit = maxEntries
	}
}

// addPendingLocked stores state under hash if the per-peer and byte bounds
// allow it, evicting lower-priority entries to make room. size is the block's
// retainedBlockSize, computed before taking m.mu since the first call encodes
// the block. It returns false if the entry was not stored. Caller must hold
// m.mu.
func (m *witnessManager) addPendingLocked(hash common.Hash, state *witnessRequestState, size uint64) bool {
	// handleNeed, handleFilterResult and checkCompleting check for a duplicate
	// without m.mu held, so another path may have stored the block meanwhile.
	// Keep that entry: it's already counted.
	if _, ok := m.pending[hash]; ok {
		return true
	}

	// Bor rejects any block with withdrawals, uncles or blob sidecars, so such
	// a block can only be forged. Don't hold it: those fields would also be
	// charged only at their encoded size.
	if hasFieldsBorRejects(state.op.block) {
		witnessPendingRejectMeter.Mark(1)
		return false
	}

	state.origin = state.op.origin
	state.size = size
	state.addedAt = time.Now()

	if !state.headerVerified && m.overPeerLimitsLocked(state) {
		m.pruneImportedLocked(state.origin)
		if m.overPeerLimitsLocked(state) {
			witnessPendingPeerLimitMeter.Mark(1)
			return false
		}
	}
	if !m.makeRoomLocked(state) {
		witnessPendingRejectMeter.Mark(1)
		return false
	}

	m.pending[hash] = state
	if !state.headerVerified {
		m.pendingPerPeer[state.origin]++
		m.pendingBytesPerPeer[state.origin] += state.size
	}
	m.pendingBytes += state.size

	return true
}

// overPeerLimitsLocked reports whether adding state would take its origin past
// the per-peer entry cap or its share of the byte budget. Caller must hold
// m.mu.
func (m *witnessManager) overPeerLimitsLocked(state *witnessRequestState) bool {
	if m.pendingPerPeer[state.origin] >= m.pendingPeerLimit {
		return true
	}

	return m.pendingBytesPerPeer[state.origin]+state.size > m.pendingPeerBytesLimit
}

// peerBytesLimit returns an origin's share of a byte budget of maxBytes.
func peerBytesLimit(maxBytes uint64) uint64 {
	return max(maxBytes/pendingWitnessPeerByteShare, minPendingWitnessPeerBytes)
}

// pruneImportedLocked drops origin's entries whose block is already in the
// chain. Chain sync can import a block without going through the witness
// manager, so those entries would otherwise hold the origin's allowance until
// they expire. Called only when origin is at its cap, and only looks up blocks
// at or below the head. Caller must hold m.mu.
func (m *witnessManager) pruneImportedLocked(origin string) {
	head := m.parentChainHeight()
	for hash, state := range m.pending {
		if state.origin == origin && state.op.number() <= head && m.parentGetBlock(hash) != nil {
			m.removePendingLocked(hash)
			m.clearSignedHashMismatch(hash)
		}
	}
}

// makeRoomLocked evicts entries so state fits the byte budget and the entry
// cap. It picks every victim before evicting any, so a state that can't be
// made to fit leaves pending untouched. Caller must hold m.mu.
//
// Only header-verified retries are known to be real, and they rank above
// every other entry. Other blocks get no such protection: a producer-signed
// witness announcement is only accepted once the block's header is local,
// which a block still in pending never is, and a header check here can block
// on Heimdall.
func (m *witnessManager) makeRoomLocked(state *witnessRequestState) bool {
	var overBytes uint64
	if need := m.pendingBytes + state.size; need > m.pendingBytesLimit {
		overBytes = need - m.pendingBytesLimit
	}
	overEntries := len(m.pending) + 1 - m.pendingEntriesLimit
	if overBytes == 0 && overEntries <= 0 {
		return true
	}

	victims, fits := m.evictionVictimsLocked(state, overBytes, overEntries)
	if !fits {
		return false
	}
	for _, hash := range victims {
		m.removePendingLocked(hash)
		m.clearSignedHashMismatch(hash)
		witnessPendingEvictMeter.Mark(1)
	}

	return true
}

// evictionVictimsLocked returns the entries ranked below state to evict, worst
// first, to free at least overBytes bytes and overEntries entries. fits is
// false when they don't free enough. Ranks are taken once, before any
// eviction. Caller must hold m.mu.
func (m *witnessManager) evictionVictimsLocked(state *witnessRequestState, overBytes uint64, overEntries int) (victims []common.Hash, fits bool) {
	type candidate struct {
		hash common.Hash
		rank evictionRank
	}

	head := m.parentChainHeight()
	incoming := m.rankLocked(state, head)

	var candidates []candidate
	for hash, stored := range m.pending {
		if r := m.rankLocked(stored, head); incoming.less(r) {
			candidates = append(candidates, candidate{hash, r})
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[j].rank.less(candidates[i].rank) })

	var freed uint64
	for _, c := range candidates {
		victims = append(victims, c.hash)
		if freed += c.rank.size; freed >= overBytes && len(victims) >= overEntries {
			return victims, true
		}
	}

	return nil, false
}

// rankLocked computes the eviction rank of state, stored or not. Peer counts
// are the current ones on both sides, so a block replacing a larger one from
// the same origin isn't held back by counting itself. Caller must hold m.mu.
func (m *witnessManager) rankLocked(state *witnessRequestState, head uint64) evictionRank {
	number := state.op.number()

	return evictionRank{
		verified:  state.headerVerified,
		stale:     number <= head,
		number:    number,
		peerBytes: m.pendingBytesPerPeer[state.origin],
		size:      state.size,
	}
}

// forgetPeer drops the pending blocks' references to a disconnected peer.
// The entries stay, still charged to origin, until they expire or are
// evicted: their witness can come from any peer, and later copies of the block
// were dropped as already pending, so removing them would lose the block.
// Keeping the charge means a peer reconnecting under the same ID gets no fresh
// allowance. Block.ReceivedFrom is cleared so the departed peer and its caches
// aren't kept alive outside the byte budget; the import path only reads it to
// credit a still-connected supplier.
func (m *witnessManager) forgetPeer(origin string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Header-verified retries aren't counted in pendingPerPeer, so scan all
	// entries rather than skipping origins with a zero count.
	for _, state := range m.pending {
		if state.origin == origin && state.op.block != nil {
			state.op.block.ReceivedFrom = nil
		}
	}
}

// removePendingLocked deletes hash from pending and releases its share of the
// bounds. Caller must hold m.mu.
func (m *witnessManager) removePendingLocked(hash common.Hash) {
	state, ok := m.pending[hash]
	if !ok {
		return
	}
	delete(m.pending, hash)

	m.pendingBytes -= state.size
	if state.headerVerified {
		return
	}
	if m.pendingPerPeer[state.origin] <= 1 {
		delete(m.pendingPerPeer, state.origin)
		delete(m.pendingBytesPerPeer, state.origin)
	} else {
		m.pendingPerPeer[state.origin]--
		m.pendingBytesPerPeer[state.origin] -= state.size
	}
}
