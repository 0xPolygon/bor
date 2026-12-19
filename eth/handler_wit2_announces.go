package eth

import (
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/eth/protocols/wit"
	"github.com/ethereum/go-ethereum/p2p/peerpolicy"
)

// Per-peer rate-limit + strike tracker for wit2 announces. We size the bucket
// at burst=256 with a sustained rate of 64 announces/sec — higher than any
// honest gossip mesh would produce on Polygon's block cadence, low enough to
// neutralise an attacker spamming valid-but-redundant signed packets.
const (
	wit2AnnounceBurstCap        = 256
	wit2AnnounceRefillPerSecond = 64
	// wit2MisbehaviorStrikeLimit is the number of structurally-invalid (bad
	// signature, wrong producer, oversized packet) announces a peer may
	// produce within strikeDecayWindow before being disconnected.
	wit2MisbehaviorStrikeLimit = 5
	wit2MisbehaviorWindow      = time.Minute

	// wit2FetchTriggerBurstCap/RefillPerSecond bound how often a single peer
	// can cause us to spawn a triggerRelayFetch goroutine via
	// recordWitnessWaiter. Unlike announce ingestion (cheap, purely local),
	// each allowed trigger costs a real upstream round trip (possibly several
	// pages) against another peer — the per-hash dedup in
	// handler.relayFetchInFlight only stops the SAME hash from being
	// re-fetched concurrently, not a peer requesting many distinct
	// real-but-unfetched signed hashes to force many concurrent fetches. The
	// budget is sized well above any honest multi-hop relay's demand (a
	// well-connected relay serves a handful of distinct in-flight hashes at
	// the chain tip at once) while capping the cost an adversarial requester
	// can impose.
	wit2FetchTriggerBurstCap        = 8
	wit2FetchTriggerRefillPerSecond = 2

	// wit2RelayFetchGlobalConcurrencyCap bounds the total number of
	// concurrently-running triggerRelayFetch goroutines across ALL peers
	// combined, independent of wit2FetchTriggerBurstCap (which only limits
	// a single requesting peer's own rate). Without a global cap, several
	// distinct peers can each independently exhaust their own per-peer
	// budget at the same time, stacking into dozens of concurrent fetch
	// goroutines — enough to transiently exhaust file descriptors on a
	// relay node with multiple downstream peers (confirmed on a real
	// devnet run: a burst of concurrent fetches produced real "too many
	// open files" errors that permanently dropped peer connections and the
	// heimdall HTTP client, stalling the node). Sized well above what any
	// single relay hop needs concurrently while bounding worst-case total
	// concurrent outbound fetch attempts.
	wit2RelayFetchGlobalConcurrencyCap = 8
)

// peerWit2State tracks a peer's wit2 burst budget and recent strikes.
// Lifecycle is tied to the eth handler's peer registration; entries are
// cleaned up when the peer disconnects.
type peerWit2State struct {
	tokens     float64
	lastRefill time.Time
	// strikes holds the timestamps of recent misbehavior strikes, oldest
	// first, pruned to wit2MisbehaviorWindow on every call to strike so it
	// implements a true sliding window rather than a fixed/tumbling one.
	strikes []time.Time
}

// peerWit2Tracker is a generic per-peer token-bucket + strike tracker. The
// bucket's capacity and refill rate are fixed at construction so the same
// type can back budgets of very different size (cheap announce ingestion vs.
// expensive relay-fetch triggers) without cross-contaminating each other's
// budget.
type peerWit2Tracker struct {
	mu         sync.Mutex
	state      map[string]*peerWit2State
	burstCap   float64
	refillRate float64
}

func newPeerWit2Tracker() *peerWit2Tracker {
	return newPeerWit2TrackerWithBudget(wit2AnnounceBurstCap, wit2AnnounceRefillPerSecond)
}

func newPeerWit2TrackerWithBudget(burstCap, refillPerSecond float64) *peerWit2Tracker {
	return &peerWit2Tracker{
		state:      make(map[string]*peerWit2State),
		burstCap:   burstCap,
		refillRate: refillPerSecond,
	}
}

func (t *peerWit2Tracker) forget(peerID string) {
	t.mu.Lock()
	delete(t.state, peerID)
	t.mu.Unlock()
}

// allow returns true if the peer has enough budget to consume `count`
// units right now. False means the request should be dropped and a
// rate-limit metric recorded; the caller decides whether to disconnect.
func (t *peerWit2Tracker) allow(peerID string, count int) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	st, ok := t.state[peerID]
	now := time.Now()
	if !ok {
		st = &peerWit2State{tokens: t.burstCap, lastRefill: now}
		t.state[peerID] = st
	}
	elapsed := now.Sub(st.lastRefill).Seconds()
	if elapsed > 0 {
		st.tokens += elapsed * t.refillRate
		if st.tokens > t.burstCap {
			st.tokens = t.burstCap
		}
		st.lastRefill = now
	}
	if st.tokens < float64(count) {
		return false
	}
	st.tokens -= float64(count)
	return true
}

// strike records a misbehavior for the peer. Returns true when the peer has
// accumulated wit2MisbehaviorStrikeLimit or more strikes within a true
// sliding wit2MisbehaviorWindow and must be disconnected.
//
// This must slide rather than tumble: a fixed window that only resets when
// now-firstStrikeAt exceeds the window lets an attacker land a strike near
// the end of one window and more right after it resets, netting up to ~2x
// the documented budget indefinitely without ever crossing the threshold.
// Pruning strikes older than the window on every call, instead of resetting
// a counter at a fixed boundary, closes that gap.
func (t *peerWit2Tracker) strike(peerID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	st, ok := t.state[peerID]
	now := time.Now()
	if !ok {
		st = &peerWit2State{tokens: t.burstCap, lastRefill: now}
		t.state[peerID] = st
	}
	cutoff := now.Add(-wit2MisbehaviorWindow)
	live := st.strikes[:0]
	for _, s := range st.strikes {
		if s.After(cutoff) {
			live = append(live, s)
		}
	}
	st.strikes = append(live, now)
	return len(st.strikes) >= wit2MisbehaviorStrikeLimit
}

// deferredAnnounceCapacity bounds how many header-unknown signed announcements
// we hold while waiting for the corresponding block to arrive. Each entry is
// ~200 bytes; the cap is sized for a worst-case stall window where the local
// chain falls a few hundred blocks behind a busy mesh and announcements
// arrive ahead of headers en masse.
const deferredAnnounceCapacity = 256

// deferredAnnouncePerPeerDivisor caps how large a share of the deferred queue a
// single peer may occupy: perPeerCap = capacity / divisor. Without a per-peer
// cap, one peer operating within the announce rate limit (64/s) can fill all
// the slots with its own entries — each a distinct, attacker-chosen blockHash
// at a plausible near-tip number (the cache is keyed by hash, so a fixed
// blockNumber is no obstacle) — and evict honest header-racing announces,
// silently downgrading those blocks to unsigned WIT1 byte-verification. The cap
// reserves the bulk of the queue for the honest mesh. Honest peers race only
// the current tip, so a handful of in-flight deferrals is the norm and this cap
// is never approached in practice.
const deferredAnnouncePerPeerDivisor = 8

// deferredAnnounceMaxCandidatesPerBlock bounds how many distinct candidate
// announcements we keep for a single block hash while its header is unknown.
// At deferral time the header is absent by definition, so the honest producer's
// signer cannot be distinguished from a forger: an attacker that knows the
// (gossiped) block hash can submit a structurally-valid signature over a forged
// WitnessHash. Keeping only one candidate lets that forgery evict the honest
// commitment (whether by last- or first-write-wins) — on import the forged
// entry fails producer-binding and is dropped, leaving no signed hash on file
// and silently downgrading the block to WIT1 byte-handling. Holding several
// candidates and letting the post-import drain promote the one whose signer is
// the real producer closes that vector. One candidate per (blockHash, peerID)
// keeps a single peer to a single slot per block. Crowding out the honest
// candidate from distinct peer connections is closed by the producer tier: a
// candidate whose signer is a producer of a locally cached span displaces a
// non-producer one when the bucket is full, never the reverse.
const deferredAnnounceMaxCandidatesPerBlock = 8

// deferredAnnounceEntry holds a signed announcement whose producer-binding
// could not be checked yet because the corresponding block header wasn't
// local. The drain path re-runs verification once the chain catches up.
type deferredAnnounceEntry struct {
	observe      func(peerpolicy.Reason)
	announcement wit.SignedWitnessAnnouncement
	peerID       string
	receivedAt   time.Time
	// producer is set when the signer is a selected producer of the locally
	// cached span for the block (bor.IsCachedSpanProducer). It only ranks
	// candidates for admission and pre-import binding; the drain still binds
	// the signer to the header's seal.
	producer bool
}

// deferredAnnounceCache holds signed announcements deferred on header-unknown
// rejection so the chain-head loop can re-evaluate them when the matching
// block arrives. Without it, an announce that races ahead of its block — the
// expected outcome of independent block + announce gossip streams — is lost
// for good and subsequent witness fetches silently fall back to unsigned
// (WIT1) verification, leaking the WIT2 trust property for that block.
//
// Each block hash maps to a bounded set of candidate announcements (at most one
// per peer, at most deferredAnnounceMaxCandidatesPerBlock total) so a forged
// header-racing announce cannot evict the honest commitment before the producer
// binding can be checked at import. The drain promotes the candidate whose
// signer is the actual block producer.
type deferredAnnounceCache struct {
	mu          sync.RWMutex
	entries     map[common.Hash][]*deferredAnnounceEntry
	perPeer     map[string]int // live entry count per originating peer
	total       int            // total live candidate entries across all hashes
	capacity    int
	perPeerCap  int
	maxPerBlock int
}

func newDeferredAnnounceCache(capacity int) *deferredAnnounceCache {
	perPeerCap := capacity / deferredAnnouncePerPeerDivisor
	if perPeerCap < 1 {
		perPeerCap = 1
	}
	return &deferredAnnounceCache{
		entries:     make(map[common.Hash][]*deferredAnnounceEntry),
		perPeer:     make(map[string]int),
		capacity:    capacity,
		perPeerCap:  perPeerCap,
		maxPerBlock: deferredAnnounceMaxCandidatesPerBlock,
	}
}

// decPeerLocked drops one live-entry credit for peerID, removing the map key
// when it reaches zero. Caller must hold the write lock.
func (c *deferredAnnounceCache) decPeerLocked(peerID string) {
	c.perPeer[peerID]--
	if c.perPeer[peerID] <= 0 {
		delete(c.perPeer, peerID)
	}
}

// removeAtLocked removes the candidate at index idx for blockHash, refunding the
// per-peer credit and the total counter. Caller must hold the write lock.
func (c *deferredAnnounceCache) removeAtLocked(blockHash common.Hash, idx int) {
	cands := c.entries[blockHash]
	c.decPeerLocked(cands[idx].peerID)
	cands = append(cands[:idx], cands[idx+1:]...)
	if len(cands) == 0 {
		delete(c.entries, blockHash)
	} else {
		c.entries[blockHash] = cands
	}
	c.total--
}

// putObserved stores the announcement as a candidate for its block hash. A re-put from
// the same peer for the same block refreshes that peer's single candidate in
// place (net-zero slot change). A new peer adds a distinct candidate, subject to
// (in order) the per-block candidate cap, the per-peer cap, and the global cap
// (which evicts the oldest entry across all blocks, non-producer entries first).
// At the per-block cap a producer candidate displaces the oldest non-producer
// one; anything else is dropped. Each cap drop records a metric. Holding
// multiple candidates is deliberate — see deferredAnnounceMaxCandidatesPerBlock.
func (c *deferredAnnounceCache) putObserved(ann wit.SignedWitnessAnnouncement, peerID string, observe func(peerpolicy.Reason), producer bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gcLocked()

	entry := &deferredAnnounceEntry{
		observe:      observe,
		announcement: ann,
		peerID:       peerID,
		receivedAt:   time.Now(),
		producer:     producer,
	}
	cands := c.entries[ann.BlockHash]
	if refreshPeerSlot(cands, entry) {
		return
	}

	victim := -1
	if len(cands) >= c.maxPerBlock {
		victim = blockVictim(cands, producer)
		if victim < 0 {
			wit2DeferredPerBlockDropMeter.Mark(1)
			return
		}
	}
	if c.perPeer[peerID] >= c.perPeerCap {
		wit2DeferredPerPeerDropMeter.Mark(1)
		return
	}
	if victim >= 0 {
		c.removeAtLocked(ann.BlockHash, victim)
		wit2DeferredProducerDisplaceMeter.Mark(1)
	} else if c.total >= c.capacity {
		c.evictOldestLocked()
	}

	c.entries[ann.BlockHash] = append(c.entries[ann.BlockHash], entry)
	c.perPeer[peerID]++
	c.total++
}

// refreshPeerSlot handles a re-put from a peer that already has a candidate for
// the block, reporting whether it did: one candidate per (blockHash, peerID), so
// the peer's slot is refreshed in place. A producer candidate is never replaced
// by a non-producer one. Otherwise a peer could relay the producer's
// announcement to displace the oldest non-producer candidate (which may be the
// producer's own, deferred before its span was cached), then overwrite its slot
// with a signature of its own and leave the block with no producer candidate.
func refreshPeerSlot(cands []*deferredAnnounceEntry, entry *deferredAnnounceEntry) bool {
	for i, e := range cands {
		if e.peerID != entry.peerID {
			continue
		}
		if e.producer && !entry.producer {
			wit2DeferredProducerDowngradeDropMeter.Mark(1)
			return true
		}
		cands[i] = entry
		return true
	}
	return false
}

// blockVictim picks the candidate a new one displaces in a full bucket: the
// oldest non-producer candidate, and only for a producer newcomer. Otherwise it
// returns -1 and the newcomer is dropped, so early candidates are kept against
// a burst of non-producer signatures (which any key can make before the header
// is local).
func blockVictim(cands []*deferredAnnounceEntry, producer bool) int {
	if !producer {
		return -1
	}
	victim := -1
	for i, e := range cands {
		if !e.producer && (victim < 0 || e.receivedAt.Before(cands[victim].receivedAt)) {
			victim = i
		}
	}
	return victim
}

// evictOldestLocked drops the oldest non-producer candidate across all blocks
// and peers to make room for a new one, or the oldest producer candidate if
// none is left (linear scan is cheap at the configured size). Preferring
// non-producer entries stops peers from flushing a producer candidate out by
// filling the global cap with announces for arbitrary hashes. Caller must hold
// the write lock.
func (c *deferredAnnounceCache) evictOldestLocked() {
	var oldestHash common.Hash
	oldestIdx := -1
	var oldest *deferredAnnounceEntry
	for h, cands := range c.entries {
		for i, e := range cands {
			if oldest == nil || evictsBefore(e, oldest) {
				oldest, oldestHash, oldestIdx = e, h, i
			}
		}
	}
	if oldestIdx >= 0 {
		c.removeAtLocked(oldestHash, oldestIdx)
	}
}

// evictsBefore orders candidates for global eviction: non-producer first, then
// oldest first.
func evictsBefore(a, b *deferredAnnounceEntry) bool {
	if a.producer != b.producer {
		return !a.producer
	}
	return a.receivedAt.Before(b.receivedAt)
}

// take removes and returns all fresh candidates for blockHash. Returns
// ok=false when none are present or all have expired; expired entries are
// dropped (with their credits refunded) regardless.
func (c *deferredAnnounceCache) take(blockHash common.Hash) ([]*deferredAnnounceEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cands, ok := c.entries[blockHash]
	if !ok {
		return nil, false
	}
	delete(c.entries, blockHash)
	cutoff := time.Now().Add(-wit2AnnounceTTL)
	out := make([]*deferredAnnounceEntry, 0, len(cands))
	for _, e := range cands {
		c.decPeerLocked(e.peerID)
		c.total--
		if e.receivedAt.Before(cutoff) {
			continue
		}
		out = append(out, e)
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

// peekPeer returns the freshest candidate's relaying peer for blockHash without
// consuming any entry, used by the fetch path to find a pull target when no
// marked body-holder exists. The entries stay in place so the post-import drain
// still runs the real producer verification, promotion, and relay.
//
// Candidates are scanned in freshness order against isLive: the freshest
// candidate whose peer is still connected wins. This matters because deferred
// candidates are deliberately retained across the relayer's disconnect (a
// producer-signed commitment must outlive the peer that relayed it, so the
// post-import drain can still promote it). Without the liveness filter, a
// disconnected relayer whose entry happens to be freshest would keep being
// returned as the pull target — stranding the consumer for up to the TTL even
// though up to deferredAnnounceMaxCandidatesPerBlock-1 other live candidates
// hold the same commitment. A nil isLive treats every candidate as eligible.
func (c *deferredAnnounceCache) peekPeer(blockHash common.Hash, isLive func(peerID string) bool) (string, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	cutoff := time.Now().Add(-wit2AnnounceTTL)
	var best *deferredAnnounceEntry
	for _, e := range c.entries[blockHash] {
		if e.receivedAt.Before(cutoff) {
			continue
		}
		if isLive != nil && !isLive(e.peerID) {
			continue
		}
		if best == nil || e.receivedAt.After(best.receivedAt) {
			best = e
		}
	}
	if best == nil {
		return "", false
	}
	return best.peerID, true
}

// bindingCandidatesLocked returns the fresh candidates for blockHash that pushed
// bytes are bound against: the producer candidates if any is on file, all of
// them otherwise. Without the restriction a single non-producer signature with a
// large signed size would widen the accepted band for the block. A candidate
// whose signed BlockNumber differs from the pushed header's is skipped first:
// the hash commits to the number, so it can't be the block's commitment, and its
// producer tier was judged against the wrong span. Caller must hold the lock.
func (c *deferredAnnounceCache) bindingCandidatesLocked(blockHash common.Hash, blockNumber uint64) []*deferredAnnounceEntry {
	cutoff := time.Now().Add(-wit2AnnounceTTL)
	var fresh, producers []*deferredAnnounceEntry
	for _, e := range c.entries[blockHash] {
		if e.receivedAt.Before(cutoff) || e.announcement.BlockNumber != blockNumber {
			continue
		}
		fresh = append(fresh, e)
		if e.producer {
			producers = append(producers, e)
		}
	}
	if len(producers) > 0 {
		return producers
	}
	return fresh
}

// hasWitnessHash reports whether a binding candidate for blockHash commits to
// witnessHash. Used by the broadcast path to bind pushed bytes to a pending
// (deferred, not yet producer-verified) commitment without consuming it.
func (c *deferredAnnounceCache) hasWitnessHash(blockHash common.Hash, blockNumber uint64, witnessHash common.Hash) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, e := range c.bindingCandidatesLocked(blockHash, blockNumber) {
		if e.announcement.WitnessHash == witnessHash {
			return true
		}
	}
	return false
}

// hasWitnessSizeWithin reports whether a binding candidate for blockHash has a
// signed WitnessSize whose accepted band (ceiling(candidateSize)) admits size.
// Used by the broadcast path to bind pushed bytes to a pending (deferred, not
// yet producer-verified) commitment under the non-determinism-tolerant size
// oracle when no candidate's hash matches the bytes exactly.
func (c *deferredAnnounceCache) hasWitnessSizeWithin(blockHash common.Hash, blockNumber uint64, size uint64, ceiling func(signedSize uint64) uint64) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, e := range c.bindingCandidatesLocked(blockHash, blockNumber) {
		if size <= ceiling(e.announcement.WitnessSize) {
			return true
		}
	}
	return false
}

// has reports whether any fresh candidate exists for blockHash.
func (c *deferredAnnounceCache) has(blockHash common.Hash) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	cutoff := time.Now().Add(-wit2AnnounceTTL)
	for _, e := range c.entries[blockHash] {
		if !e.receivedAt.Before(cutoff) {
			return true
		}
	}
	return false
}

// hashes returns a snapshot of the block hashes with at least one fresh
// candidate. Used by the chain-head loop to find deferred announces whose
// header has since become local (batched insertChain fires one accumulated
// ChainHeadEvent, so head-hash-only draining would miss intermediate blocks).
func (c *deferredAnnounceCache) hashes() []common.Hash {
	c.mu.RLock()
	defer c.mu.RUnlock()
	cutoff := time.Now().Add(-wit2AnnounceTTL)
	out := make([]common.Hash, 0, len(c.entries))
	for h, cands := range c.entries {
		for _, e := range cands {
			if !e.receivedAt.Before(cutoff) {
				out = append(out, h)
				break
			}
		}
	}
	return out
}

// gcLocked drops candidates past the TTL, refunding credits. Caller must hold
// the write lock.
func (c *deferredAnnounceCache) gcLocked() {
	cutoff := time.Now().Add(-wit2AnnounceTTL)
	for h, cands := range c.entries {
		kept := cands[:0]
		for _, e := range cands {
			if e.receivedAt.Before(cutoff) {
				c.decPeerLocked(e.peerID)
				c.total--
				continue
			}
			kept = append(kept, e)
		}
		if len(kept) == 0 {
			delete(c.entries, h)
		} else {
			c.entries[h] = kept
		}
	}
}

// signedWitnessCache stores BP-signed announcements by block hash. The cache
// is consulted by:
//   - the relay path on receive (skip if already seen recently),
//   - the body-broadcast path (re-emit the cached signed announce when a
//     stateless peer requests the body), and
//   - the producer path (cache the locally-signed announcement so subsequent
//     re-emissions from this node don't re-sign).
type signedWitnessCache struct {
	mu      sync.RWMutex
	entries map[common.Hash]*signedAnnounceEntry
}

type signedAnnounceEntry struct {
	announcement wit.SignedWitnessAnnouncement
	receivedAt   time.Time
}

func newSignedWitnessCache() *signedWitnessCache {
	return &signedWitnessCache{entries: make(map[common.Hash]*signedAnnounceEntry)}
}

// putIfNewer stores the announcement keyed by block hash, returning true if
// the cache did not already contain a fresh entry for this hash. Callers use
// the return value to decide whether to relay (false → suppress duplicate).
//
// If an entry already exists with a *different* commitment — another
// WitnessHash, or the same hash with another WitnessSize (the size is signed
// too and decides the accept band, so a same-hash announce with another size
// is as much a conflict as another hash) — the new announcement is rejected
// outright (returns false): the first valid signed commitment wins for the
// lifetime of the entry. This prevents an attacker who has obtained a second
// valid signature (e.g. a compromised producer later in the same window) from
// poisoning the cache mid-fetch — dropping honest serving peers against a
// different hash, or widening/narrowing the band under an in-flight fetch.
func (c *signedWitnessCache) putIfNewer(ann wit.SignedWitnessAnnouncement) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gcLocked()
	if existing, ok := c.entries[ann.BlockHash]; ok {
		if existing.announcement.WitnessHash != ann.WitnessHash || existing.announcement.WitnessSize != ann.WitnessSize {
			wit2ConflictingWitnessHashMeter.Mark(1)
			return false
		}
		// Same commitment, recent: dedup.
		if time.Since(existing.receivedAt) < wit2RelayWindow {
			return false
		}
	}
	c.entries[ann.BlockHash] = &signedAnnounceEntry{
		announcement: ann,
		receivedAt:   time.Now(),
	}
	return true
}

// get returns the cached announcement for a block hash, if present and fresh.
func (c *signedWitnessCache) get(blockHash common.Hash) (wit.SignedWitnessAnnouncement, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	e, ok := c.entries[blockHash]
	if !ok {
		return wit.SignedWitnessAnnouncement{}, false
	}
	if time.Since(e.receivedAt) > wit2AnnounceTTL {
		return wit.SignedWitnessAnnouncement{}, false
	}
	return e.announcement, true
}

// gcLocked drops entries past the TTL. Caller must hold the write lock.
func (c *signedWitnessCache) gcLocked() {
	cutoff := time.Now().Add(-wit2AnnounceTTL)
	for h, e := range c.entries {
		if e.receivedAt.Before(cutoff) {
			delete(c.entries, h)
		}
	}
}
