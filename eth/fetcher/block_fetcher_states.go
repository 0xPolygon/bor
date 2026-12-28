// Copyright 2026 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package fetcher

import (
	"math/rand"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
)

// This file holds the steps of the fetcher loop that move announces between
// the announce states (announced, fetching, fetched, completing) and release
// what they are charged. Unless noted, only the fetcher loop calls them.

// expireRequests drops header fetches older than fetchExpiry and body fetches
// older than completeExpiry. A completing entry of a queued block lives until
// its import ends.
func (f *BlockFetcher) expireRequests() {
	var expiredHeaders, expiredBodies []common.Hash

	f.mu.RLock()
	for hash, announce := range f.fetching {
		if time.Since(announce.time) > f.fetchExpiry {
			expiredHeaders = append(expiredHeaders, hash)
		}
	}
	for hash, announce := range f.completing {
		if f.queued[hash] == nil && time.Since(announce.time) > f.completeExpiry {
			expiredBodies = append(expiredBodies, hash)
		}
	}
	f.mu.RUnlock()

	for _, hash := range expiredHeaders {
		f.forgetHash(hash)
	}
	for _, hash := range expiredBodies {
		f.releaseCompleting(hash, "")
	}
}

// chargeAnnounce schedules notification and charges it to its origin, whose
// new announce count is count.
func (f *BlockFetcher) chargeAnnounce(notification *blockAnnounce, count int) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.announces[notification.origin] = count
	notification.countCharged = true
	f.announced[notification.hash] = append(f.announced[notification.hash], notification)
}

// startHeaderFetch moves one random announce of hash to fetching and returns
// it. The chosen announce stays charged to its origin; the other announcers of
// the hash are released.
func (f *BlockFetcher) startHeaderFetch(hash common.Hash, announces []*blockAnnounce) *blockAnnounce {
	chosen := announces[rand.Intn(len(announces))]

	f.mu.Lock()
	for _, announce := range announces {
		if announce != chosen {
			f.releaseAnnounceLocked(announce)
		}
	}
	delete(f.announced, hash)
	f.fetching[hash] = chosen
	f.mu.Unlock()

	if f.announceChangeHook != nil {
		f.announceChangeHook(hash, false)
	}
	f.wm.forget(hash)

	return chosen
}

// dropAnnounced drops the announces of hash that won't be fetched and
// releases them.
func (f *BlockFetcher) dropAnnounced(hash common.Hash, announces []*blockAnnounce) {
	f.mu.Lock()
	for _, announce := range announces {
		f.releaseAnnounceLocked(announce)
	}
	delete(f.announced, hash)
	f.mu.Unlock()

	if f.announceChangeHook != nil {
		f.announceChangeHook(hash, false)
	}
}

// startBodyFetch picks one random announce of a fetched header and releases
// the others. If the block still didn't arrive (not imported, not queued by
// another way), the chosen announce moves to completing, stays charged to its
// origin, and is returned. Otherwise it is released and nil is returned. (The
// isPending check rarely fires: wm.forget runs just before it.)
func (f *BlockFetcher) startBodyFetch(hash common.Hash, announces []*blockAnnounce) *blockAnnounce {
	chosen := announces[rand.Intn(len(announces))]

	f.mu.Lock()
	for _, announce := range announces {
		if announce != chosen {
			f.releaseAnnounceLocked(announce)
		}
	}
	delete(f.fetched, hash)
	f.mu.Unlock()
	f.wm.forget(hash)

	f.mu.Lock()
	defer f.mu.Unlock()

	if f.wm.isPending(hash) || f.queued[hash] != nil || f.getBlock(hash) != nil {
		f.releaseAnnounceLocked(chosen)
		return nil
	}
	f.completing[hash] = chosen

	return chosen
}

// bodyRequestEnded tells the loop that the body request for hashes sent to
// peer has ended, however it ended, so it releases the hashes the request did
// not deliver. Called from the request goroutine. It only fails when the
// fetcher is stopping, and then nothing is left to release.
func (f *BlockFetcher) bodyRequestEnded(peer string, hashes []common.Hash) {
	if err := sendOrQuit(f.quit, f.bodyDone, &bodyRequestDone{peer: peer, hashes: hashes}); err != nil {
		log.Trace("Body request end not reported, fetcher stopping", "peer", peer, "err", err)
	}
}

// releaseUndelivered releases the hashes an ended body request did not deliver
// (empty or partial answer, error, timeout), so they don't sit in completing
// until they expire and can be fetched again.
func (f *BlockFetcher) releaseUndelivered(req *bodyRequestDone) {
	for _, hash := range req.hashes {
		if f.releaseCompleting(hash, req.peer) {
			blockBodyReleaseMeter.Mark(1)
			log.Debug("Released undelivered block body", "peer", req.peer, "hash", hash)
		}
	}
}

// validFetchedHeader reports whether a fetched header can be held for its
// body: it passes the NewBlock size bounds (Extra at most 100 KiB, so a peer
// can't park huge headers here) and has the number its announce promised.
func validFetchedHeader(header *types.Header, announce *blockAnnounce) bool {
	if err := header.SanityCheck(); err != nil {
		log.Debug("Invalid block header fetched", "peer", announce.origin, "hash", header.Hash(), "err", err)
		return false
	}
	if header.Number.Uint64() != announce.number {
		log.Debug("Invalid block number fetched", "peer", announce.origin, "hash", header.Hash(), "announced", announce.number, "provided", header.Number)
		return false
	}

	return true
}

// handOffEmptyBlock gives an empty block that needs a witness to the witness
// manager, which is responsible for it from here under its own bounds. If the
// witness was cached, the fetching entry is removed and its announce charge
// released before the completed op is enqueued, so the op holds no fetcher
// state of its own and the queue's charge is the only one left on it.
func (f *BlockFetcher) handOffEmptyBlock(hash common.Hash, announce *blockAnnounce, block *types.Block) {
	op := f.wm.handleFilterResult(announce, block)

	f.mu.Lock()
	delete(f.fetching, hash)
	f.releaseAnnounceLocked(announce)
	f.mu.Unlock()

	if op != nil {
		f.enqueueOp(op)
	}
}

// handOffCompleting gives a block whose body arrived to the witness manager,
// which is responsible for it from here under its own bounds.
func (f *BlockFetcher) handOffCompleting(hash common.Hash, announce *blockAnnounce, block *types.Block) {
	f.wm.checkCompleting(announce, block)

	f.mu.Lock()
	delete(f.completing, hash)
	f.releaseAnnounceLocked(announce)
	f.mu.Unlock()
}

// moveToFetched moves announce, whose header arrived, from fetching to
// fetched. A response repeating a header lists
// the announce twice; it is charged once, so it moves once. Eviction never
// picks the responding peer's headers, so the announce should still be
// fetching; the check is defensive.
func (f *BlockFetcher) moveToFetched(announce *blockAnnounce) {
	hash := announce.header.Hash()
	if f.completing[hash] != nil || f.fetched[hash] != nil || f.fetching[hash] != announce {
		return
	}

	f.mu.Lock()
	f.fetched[hash] = append(f.fetched[hash], announce)
	delete(f.fetching, hash)
	f.mu.Unlock()
}

// releaseCompleting drops the body fetch of hash and releases its charge, if
// it is still waiting for its body: not queued and not handed to the witness
// manager. A non-empty origin only drops the fetch if that peer owns it. It
// reports whether the fetch was dropped.
func (f *BlockFetcher) releaseCompleting(hash common.Hash, origin string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	announce := f.completing[hash]
	if announce == nil || (origin != "" && announce.origin != origin) {
		return false
	}
	if f.queued[hash] != nil || f.wm.isPending(hash) {
		// The queue or the witness manager holds the block now, so the
		// held header is not needed: release its bytes, keep the entry
		// and its count until that owner is done.
		f.releaseHeaderLocked(announce)
		return false
	}
	delete(f.completing, hash)
	f.releaseAnnounceLocked(announce)

	return true
}

// dropPeerAnnounces releases everything a disconnected peer holds in the
// announce states. Other peers' announces of the same hashes stay, so they
// can still be fetched from them. Blocks the peer already delivered stay
// queued: their completing entry lives until the import ends.
func (f *BlockFetcher) dropPeerAnnounces(peer string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, hash := range f.dropPeerFromListsLocked(f.announced, peer) {
		if f.announceChangeHook != nil {
			f.announceChangeHook(hash, false)
		}
	}
	for hash, announce := range f.fetching {
		if announce.origin == peer {
			delete(f.fetching, hash)
			f.releaseAnnounceLocked(announce)
		}
	}
	f.dropPeerFromListsLocked(f.fetched, peer)
	for hash, announce := range f.completing {
		if announce.origin == peer && f.queued[hash] == nil && !f.wm.isPending(hash) {
			delete(f.completing, hash)
			f.releaseAnnounceLocked(announce)
		}
	}
}

// dropPeerFromListsLocked releases and removes peer's announces from states
// (announced or fetched) and returns the hashes left with no announce, which
// it deletes. Caller must hold f.mu.
func (f *BlockFetcher) dropPeerFromListsLocked(states map[common.Hash][]*blockAnnounce, peer string) []common.Hash {
	var emptied []common.Hash
	for hash, announces := range states {
		kept := announces[:0]
		for _, announce := range announces {
			if announce.origin == peer {
				f.releaseAnnounceLocked(announce)
			} else {
				kept = append(kept, announce)
			}
		}
		if len(kept) == 0 {
			delete(states, hash)
			emptied = append(emptied, hash)
		} else {
			states[hash] = kept
		}
	}

	return emptied
}

// admitToQueueLocked checks op against its origin's queue limit, then makes
// room in the queue byte budget, evicting lower-ranked blocks, and returns the
// evicted ones (the caller forgets them once f.mu is released). An origin at
// its limit gives up a far-ahead queued block if op is closer to the head (see
// peerQueueVictimLocked), so a peer can't keep its real next block out with
// far-ahead junk; otherwise op is dropped. Victims are picked before any eviction: if they can't free enough
// room, it returns false and the queue is left untouched. Caller must hold
// f.mu.
func (f *BlockFetcher) admitToQueueLocked(op *blockOrHeaderInject) ([]*blockOrHeaderInject, bool) {
	// retainedSize would charge these fields only at their encoded size, and
	// Bor rejects such a block at import anyway. A body with withdrawals can
	// also carry an honest block's hash, so refusing it here keeps it from
	// shadowing the honest copy in f.queued.
	if hasHeapFieldsBorRejects(op.block) {
		log.Debug("Discarded delivered block, carries fields Bor rejects", "peer", op.origin, "number", op.number(), "hash", op.hash())
		blockQueueInvalidMeter.Mark(1)
		return nil, false
	}
	// Computed under f.mu, unlike the witness stage: Size() was already
	// called here before, and the extra pass over the transactions is cheap.
	op.retained = retainedSize(op)

	var replaced *blockOrHeaderInject
	if f.queues[op.origin] >= f.limits.QueuedBlocksPerPeer {
		if replaced = f.peerQueueVictimLocked(op); replaced == nil {
			log.Debug("Discarded delivered header or block, exceeded allowance", "peer", op.origin, "number", op.number(), "hash", op.hash(), "limit", f.limits.QueuedBlocksPerPeer)
			blockBroadcastDOSMeter.Mark(1)
			blockQueuePeerLimitMeter.Mark(1)
			return nil, false
		}
	}
	victims, fits := f.queueVictimsLocked(op, replaced)
	if !fits {
		log.Debug("Discarded delivered header or block, queue budget reached", "peer", op.origin, "number", op.number(), "hash", op.hash(), "size", op.retained, "queued", f.queuedBytes)
		blockQueueRejectMeter.Mark(1)
		return nil, false
	}
	if replaced != nil {
		victims = append(victims, replaced)
	}
	for _, victim := range victims {
		f.removeQueuedLocked(victim.hash())
		blockQueueEvictMeter.Mark(1)
		log.Debug("Evicted queued block for a higher ranked one", "peer", victim.origin, "number", victim.number(), "hash", victim.hash())
	}

	return victims, true
}

// peerQueueVictimLocked returns the block op's origin should give up for op,
// or nil: its lowest-ranked block waiting in the queue (not being imported)
// that is farther from the head than op and more than maxUncleDist ahead of
// head+1. Only distance counts, so a peer can't push out a real block it
// relayed first with smaller forged blocks at the same height, and blocks
// close to the head are never replaced. Caller must hold f.mu.
func (f *BlockFetcher) peerQueueVictimLocked(op *blockOrHeaderInject) *blockOrHeaderInject {
	head := f.chainHeight()
	incoming := f.queueRankLocked(op, head)

	var (
		worst     *blockOrHeaderInject
		worstRank queueRank
	)
	for _, queued := range f.queued {
		if queued.origin != op.origin || queued.queueIndex < 0 {
			continue
		}
		r := f.queueRankLocked(queued, head)
		if r.dist <= maxUncleDist || r.dist <= incoming.dist {
			continue
		}
		if worst == nil || worstRank.less(r) {
			worst, worstRank = queued, r
		}
	}

	return worst
}

// releaseQueuedHeadersLocked releases the header bytes of hash once its block
// is queued: the queue budget now counts the block, header included, and can
// evict it. The header may be held by any state (the block may arrive as a
// NewBlock while its header waits for the body request). The announce counts
// stay held until the import ends. Caller must hold f.mu.
func (f *BlockFetcher) releaseQueuedHeadersLocked(hash common.Hash) {
	if announce := f.fetching[hash]; announce != nil {
		f.releaseHeaderLocked(announce)
	}
	for _, announce := range f.fetched[hash] {
		f.releaseHeaderLocked(announce)
	}
	if announce := f.completing[hash]; announce != nil {
		f.releaseHeaderLocked(announce)
	}
}
