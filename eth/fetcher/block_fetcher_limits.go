package fetcher

import (
	"sort"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
)

// A peer can make the block fetcher hold state for blocks nobody has verified
// yet: announced hashes and their headers, and whole blocks waiting in the
// import queue. Limits bounds both.
const (
	// DefaultQueuedBlocksPerPeer is the default of Limits.QueuedBlocksPerPeer.
	// It keeps the old per-peer limit, maxQueueDist: a node with few peers
	// that falls behind still queues every block one peer sends it. Memory
	// is bounded by the byte budget, not by this count.
	DefaultQueuedBlocksPerPeer = maxQueueDist

	// DefaultQueuedBytes is the default of Limits.QueuedBytes.
	DefaultQueuedBytes = 256 * 1024 * 1024

	// DefaultHeaderBytesPerPeer is the default of Limits.HeaderBytesPerPeer:
	// about 10 headers with the largest allowed Extra (100 KiB), or about a
	// thousand normal headers.
	DefaultHeaderBytesPerPeer = 1024 * 1024

	// DefaultHeaderBytes is the default of Limits.HeaderBytes. It is larger
	// than 50 peers (the default peer count) times DefaultHeaderBytesPerPeer,
	// so connected peers alone can't fill it.
	DefaultHeaderBytes = 64 * 1024 * 1024

	// witnessEntryOverhead is the heap a witness keeps per state node or code
	// entry on top of the entry's bytes (map slot and string header).
	witnessEntryOverhead = 64

	// expiryInterval is how often the fetcher loop wakes up to expire stale
	// requests when no other event wakes it.
	expiryInterval = time.Second

	// dropQueueSize is how many peer disconnects can wait for the fetcher
	// loop before Drop starts skipping them.
	dropQueueSize = 64

	// completeTimeout is how long a block may wait for its body after its
	// header arrived. The body request itself gives up after 2*fetchTimeout.
	completeTimeout = 3 * fetchTimeout
)

var (
	blockQueuePeerLimitMeter = metrics.NewRegisteredMeter("eth/fetcher/block/queue/peerlimit", nil)
	blockQueueEvictMeter     = metrics.NewRegisteredMeter("eth/fetcher/block/queue/evict", nil)
	blockQueueRejectMeter    = metrics.NewRegisteredMeter("eth/fetcher/block/queue/reject", nil)
	blockQueueInvalidMeter   = metrics.NewRegisteredMeter("eth/fetcher/block/queue/invalid", nil)
	blockQueueBytesGauge     = metrics.NewRegisteredGauge("eth/fetcher/block/queue/bytes", nil)

	blockHeaderPeerLimitMeter = metrics.NewRegisteredMeter("eth/fetcher/block/headers/peerlimit", nil)
	blockHeaderEvictMeter     = metrics.NewRegisteredMeter("eth/fetcher/block/headers/evict", nil)
	blockHeaderRejectMeter    = metrics.NewRegisteredMeter("eth/fetcher/block/headers/reject", nil)
	blockHeaderBytesGauge     = metrics.NewRegisteredGauge("eth/fetcher/block/headers/bytes", nil)

	blockDropSkipMeter    = metrics.NewRegisteredMeter("eth/fetcher/block/drop/skip", nil)
	blockBodyReleaseMeter = metrics.NewRegisteredMeter("eth/fetcher/block/bodies/release", nil)
)

// Limits bounds what peers can make the block fetcher hold. A zero field takes
// its default.
type Limits struct {
	// AnnouncesPerPeer caps the hashes one peer can have in the fetcher at
	// once, counted from the announcement until the block is imported or
	// dropped: announced, fetching the header, fetched and fetching the body.
	AnnouncesPerPeer int

	// QueuedBlocksPerPeer caps the blocks one peer can have in the import
	// queue.
	QueuedBlocksPerPeer int

	// QueuedBytes caps the estimated memory of all blocks in the import queue
	// (see retainedSize).
	QueuedBytes uint64

	// HeaderBytesPerPeer caps the bytes of fetched headers one peer can have
	// held while their bodies are fetched.
	HeaderBytesPerPeer uint64

	// HeaderBytes caps the bytes of all fetched headers held while their
	// bodies are fetched.
	HeaderBytes uint64
}

// DefaultLimits returns the limits used when none are configured.
func DefaultLimits() Limits {
	return Limits{
		AnnouncesPerPeer:    hashLimit,
		QueuedBlocksPerPeer: DefaultQueuedBlocksPerPeer,
		QueuedBytes:         DefaultQueuedBytes,
		HeaderBytesPerPeer:  DefaultHeaderBytesPerPeer,
		HeaderBytes:         DefaultHeaderBytes,
	}
}

// withDefaults returns l with every zero field set to its default.
func (l Limits) withDefaults() Limits {
	d := DefaultLimits()
	if l.AnnouncesPerPeer <= 0 {
		l.AnnouncesPerPeer = d.AnnouncesPerPeer
	}
	if l.QueuedBlocksPerPeer <= 0 {
		l.QueuedBlocksPerPeer = d.QueuedBlocksPerPeer
	}
	if l.QueuedBytes == 0 {
		l.QueuedBytes = d.QueuedBytes
	}
	if l.HeaderBytesPerPeer == 0 {
		l.HeaderBytesPerPeer = d.HeaderBytesPerPeer
	}
	if l.HeaderBytes == 0 {
		l.HeaderBytes = d.HeaderBytes
	}

	return l
}

// SetLimits sets the fetcher's limits. Zero fields take their defaults. It
// must be called before Start.
func (f *BlockFetcher) SetLimits(l Limits) {
	f.limits = l.withDefaults()
}

// retainedSize estimates the memory an import operation keeps while queued:
// the decoded block as retainedBlockSize counts it (the same estimate the
// witness stage charges), and the witness if one is attached.
func retainedSize(op *blockOrHeaderInject) uint64 {
	var size uint64
	switch {
	case op.block != nil:
		size = retainedBlockSize(op.block)
	case op.header != nil:
		size = uint64(op.header.Size())
	}
	if op.witness != nil {
		size += witnessRetainedSize(op.witness)
	}

	return size
}

// witnessRetainedSize estimates the memory of a complete witness.
func witnessRetainedSize(w *stateless.Witness) uint64 {
	var size uint64
	for _, h := range w.Headers {
		size += uint64(h.Size())
	}
	for node := range w.State {
		size += uint64(len(node)) + witnessEntryOverhead
	}
	for code := range w.Codes {
		size += uint64(len(code)) + witnessEntryOverhead
	}

	return size
}

// queueRank orders queued blocks for eviction, worst last: the farthest ahead
// of head+1 first, then the origin holding the most queued blocks, then the
// largest. Blocks at or below the head rank with head+1 (distance 0): the
// import loop takes them in its next pass, so they never stay parked, and a
// full budget of far-ahead blocks must not keep out a sibling block that
// could win a reorg.
type queueRank struct {
	dist        uint64 // from head+1; 0 at or below it
	peerEntries int
	size        uint64
}

func (r queueRank) less(o queueRank) bool {
	switch {
	case r.dist < o.dist:
		return true
	case r.dist > o.dist:
		return false
	case r.peerEntries < o.peerEntries:
		return true
	case r.peerEntries > o.peerEntries:
		return false
	default:
		return r.size < o.size
	}
}

// queueRankLocked computes the eviction rank of op, queued or not. Peer
// counts are the current ones on both sides. Caller must hold f.mu.
func (f *BlockFetcher) queueRankLocked(op *blockOrHeaderInject, head uint64) queueRank {
	r := queueRank{
		peerEntries: f.queues[op.origin],
		size:        op.retained,
	}
	if number := op.number(); number > head+1 {
		r.dist = number - head - 1
	}

	return r
}

// queueVictimsLocked returns the queued operations to evict so op fits the
// byte budget, worst first. Only operations ranked below op and still waiting
// in the queue (not being imported) are candidates. replaced, if not nil, is
// being evicted already: its bytes count as freed and it is not a candidate.
// fits is false when they can't free enough room; then nothing should be
// evicted. Caller must hold f.mu.
func (f *BlockFetcher) queueVictimsLocked(op, replaced *blockOrHeaderInject) (victims []*blockOrHeaderInject, fits bool) {
	need := f.queuedBytes + op.retained
	if replaced != nil {
		need -= replaced.retained
	}
	if need <= f.limits.QueuedBytes {
		return nil, true
	}
	over := need - f.limits.QueuedBytes

	type candidate struct {
		op   *blockOrHeaderInject
		rank queueRank
	}

	head := f.chainHeight()
	incoming := f.queueRankLocked(op, head)

	var candidates []candidate
	for _, queued := range f.queued {
		if queued.queueIndex < 0 || queued == replaced {
			continue // popped for import, or already evicted
		}
		if r := f.queueRankLocked(queued, head); incoming.less(r) {
			candidates = append(candidates, candidate{queued, r})
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[j].rank.less(candidates[i].rank) })

	var freed uint64
	for _, c := range candidates {
		victims = append(victims, c.op)
		if freed += c.rank.size; freed >= over {
			return victims, true
		}
	}

	return nil, false
}

// removeQueuedLocked removes op from the import queue, if still waiting there,
// and from the queued set, and releases its share of the limits. Caller must
// hold f.mu.
func (f *BlockFetcher) removeQueuedLocked(hash common.Hash) *blockOrHeaderInject {
	op := f.queued[hash]
	if op == nil {
		return nil
	}
	if op.queueIndex >= 0 {
		f.queue.Remove(op.queueIndex)
		if f.queueChangeHook != nil {
			f.queueChangeHook(hash, false)
		}
	}
	delete(f.queued, hash)

	f.queuedBytes -= op.retained
	blockQueueBytesGauge.Update(int64(f.queuedBytes))
	if f.queues[op.origin] <= 1 {
		delete(f.queues, op.origin)
	} else {
		f.queues[op.origin]--
	}

	return op
}

// releaseHeaderLocked releases the header bytes charged to announce, if any.
// Caller must hold f.mu.
func (f *BlockFetcher) releaseHeaderLocked(announce *blockAnnounce) {
	f.headerBytes -= announce.headerBytes
	if f.peerHeaderBytes[announce.origin] <= announce.headerBytes {
		delete(f.peerHeaderBytes, announce.origin)
	} else {
		f.peerHeaderBytes[announce.origin] -= announce.headerBytes
	}
	announce.headerBytes = 0
	blockHeaderBytesGauge.Update(int64(f.headerBytes))
}

// releaseAnnounceLocked releases what announce is charged: its place in the
// per-peer announce count and the bytes of its header, if one is held. Each
// part is released once, so calling it again is a no-op. Every path that
// drops an announce from the fetcher goes through here. Caller must hold f.mu.
func (f *BlockFetcher) releaseAnnounceLocked(announce *blockAnnounce) {
	if announce.countCharged {
		announce.countCharged = false
		if f.announces[announce.origin] <= 1 {
			delete(f.announces, announce.origin)
		} else {
			f.announces[announce.origin]--
		}
	}
	f.releaseHeaderLocked(announce)
}

// chargeHeaderLocked charges size header bytes to announce. Caller must hold
// f.mu and have checked the limits (headerVictimsLocked).
func (f *BlockFetcher) chargeHeaderLocked(announce *blockAnnounce, size uint64) {
	announce.headerBytes = size
	f.headerBytes += size
	f.peerHeaderBytes[announce.origin] += size
	blockHeaderBytesGauge.Update(int64(f.headerBytes))
}

// headerVictimsLocked returns the held headers to evict so a new header of
// size bytes from origin fits the global header budget. Victims come from the
// origin holding the most header bytes, largest header first, so a few peers
// filling the budget can't block the headers of others. If the heaviest
// origin is the new header's own (counting the new header), it is rejected:
// fits is false and nothing should be evicted. Headers of blocks already in
// the import queue are not evicted (that frees no memory). Caller must hold
// f.mu.
func (f *BlockFetcher) headerVictimsLocked(origin string, size uint64) (victims []*blockAnnounce, fits bool) {
	if f.headerBytes+size <= f.limits.HeaderBytes {
		return nil, true
	}
	over := f.headerBytes + size - f.limits.HeaderBytes

	weight := make(map[string]uint64)
	for peer, bytes := range f.peerHeaderBytes {
		weight[peer] = bytes
	}
	weight[origin] += size
	evictable := f.evictableHeadersLocked(origin)

	var freed uint64
	for freed < over {
		heaviest := heaviestOrigin(weight, origin)
		if heaviest == origin {
			return nil, false
		}
		list := evictable[heaviest]
		if len(list) == 0 {
			delete(weight, heaviest) // holds only queued headers
			continue
		}
		victim := list[0]
		evictable[heaviest] = list[1:]
		weight[heaviest] -= victim.headerBytes
		freed += victim.headerBytes
		victims = append(victims, victim)
	}

	return victims, true
}

// evictableHeadersLocked returns the announces of peers other than origin, by
// peer, largest held header first. Announces of blocks already in the import
// queue are left out (they hold no header bytes). Announces holding no header
// sort last and are never picked: a peer whose headers are all evicted has no
// weight left. Caller must hold f.mu.
func (f *BlockFetcher) evictableHeadersLocked(origin string) map[string][]*blockAnnounce {
	evictable := make(map[string][]*blockAnnounce)
	collect := func(hash common.Hash, announce *blockAnnounce) {
		if announce.origin != origin && f.queued[hash] == nil {
			evictable[announce.origin] = append(evictable[announce.origin], announce)
		}
	}
	for hash, announce := range f.fetching {
		collect(hash, announce)
	}
	for hash, announces := range f.fetched {
		for _, announce := range announces {
			collect(hash, announce)
		}
	}
	for hash, announce := range f.completing {
		collect(hash, announce)
	}
	for _, list := range evictable {
		sort.Slice(list, func(i, j int) bool { return list[i].headerBytes > list[j].headerBytes })
	}

	return evictable
}

// heaviestOrigin returns the peer with the most weight. On a tie origin counts
// as the heaviest, so held headers are not evicted for an equal one.
func heaviestOrigin(weight map[string]uint64, origin string) string {
	heaviest, heaviestBytes := origin, weight[origin]
	for peer, w := range weight {
		if w > heaviestBytes {
			heaviest, heaviestBytes = peer, w
		}
	}

	return heaviest
}

// evictHeaderLocked drops the held header of victim: only that announce, so
// other peers' announces of the same hash and any witness manager state for
// it stay. The hash can be announced and fetched again. Caller must hold f.mu.
func (f *BlockFetcher) evictHeaderLocked(victim *blockAnnounce) {
	hash := victim.hash
	if f.fetching[hash] == victim {
		delete(f.fetching, hash)
	}
	if announces := f.fetched[hash]; len(announces) > 0 {
		kept := announces[:0]
		for _, announce := range announces {
			if announce != victim {
				kept = append(kept, announce)
			}
		}
		if len(kept) == 0 {
			delete(f.fetched, hash)
		} else {
			f.fetched[hash] = kept
		}
	}
	if f.completing[hash] == victim {
		delete(f.completing, hash)
	}
	f.releaseAnnounceLocked(victim)
}

// admitHeader charges a fetched header to announce, which is fetching it, or
// drops the announce when its origin is over its header bytes or the global
// budget can't fit it. To make room it evicts held headers of heavier origins
// (see headerVictimsLocked). It reports whether the header was charged. Only
// the fetcher loop calls it.
func (f *BlockFetcher) admitHeader(hash common.Hash, announce *blockAnnounce, header *types.Header) bool {
	size := uint64(header.Size())

	f.mu.Lock()
	if f.peerHeaderBytes[announce.origin]+size > f.limits.HeaderBytesPerPeer {
		f.mu.Unlock()
		blockHeaderPeerLimitMeter.Mark(1)
		log.Debug("Peer exceeded held header bytes", "peer", announce.origin, "hash", hash, "limit", f.limits.HeaderBytesPerPeer)
		f.forgetHash(hash)
		return false
	}
	victims, fits := f.headerVictimsLocked(announce.origin, size)

	if !fits {
		f.mu.Unlock()
		blockHeaderRejectMeter.Mark(1)
		log.Debug("Header budget full, dropping fetched header", "peer", announce.origin, "hash", hash, "size", size)
		f.forgetHash(hash)
		return false
	}
	for _, victim := range victims {
		blockHeaderEvictMeter.Mark(1)
		log.Debug("Header budget full, evicting held header", "peer", victim.origin, "hash", victim.hash, "size", victim.headerBytes)
		f.evictHeaderLocked(victim)
	}
	f.chargeHeaderLocked(announce, size)
	f.mu.Unlock()

	return true
}
