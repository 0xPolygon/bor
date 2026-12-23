// Copyright 2023 The go-ethereum Authors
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

// Package locals implements tracking for "local" transactions
package locals

import (
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/txpool/legacypool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
	"github.com/ethereum/go-ethereum/params"
)

// txSlotSize is the pool's unit for transaction size.
const txSlotSize = 32 * 1024

var (
	recheckInterval = time.Minute
	localGauge      = metrics.GetOrRegisterGauge("txpool/local", nil)
	untrackedMeter  = metrics.GetOrRegisterMeter("txpool/local/untracked", nil)

	// floorDroppedMeter counts local transactions no longer tracked because the
	// pool refused them below the producers' base fee floor.
	floorDroppedMeter = metrics.GetOrRegisterMeter("txpool/local/floordropped", nil)
)

// Limits bounds the tracked set. The tracker keeps transactions the pool
// rejected or has since dropped, so the pool's own limits don't cover it. A
// field that is zero or out of range takes the pool's default.
type Limits struct {
	AccountTxs uint64        // Maximum number of transactions tracked per account
	Slots      uint64        // Maximum number of slots taken by all tracked transactions
	Lifetime   time.Duration // How long a transaction stays tracked without being included
}

func (l Limits) maxAccountTxs() int {
	return positive(l.AccountTxs, legacypool.DefaultConfig.AccountLocals)
}

func (l Limits) maxSlots() int {
	return positive(l.Slots, legacypool.DefaultConfig.GlobalLocals)
}

// positive returns v as an int, or def if v is zero or doesn't fit one.
func positive(v, def uint64) int {
	if n := int(v); n > 0 {
		return n
	}
	return int(def)
}

func (l Limits) lifetime() time.Duration {
	if l.Lifetime <= 0 {
		return legacypool.DefaultConfig.Lifetime
	}
	return l.Lifetime
}

// TxTracker is a struct used to track priority transactions; it will check from
// time to time if the main pool has forgotten about any of the transaction
// it is tracking, and if so, submit it again.
// This is used to track 'locals'.
// This struct does not care about transaction validity or price-bumps, but
// optimistically accepts transactions up to its own limits.
type TxTracker struct {
	all       map[common.Hash]*types.Transaction       // All tracked transactions
	byAddr    map[common.Address]*legacypool.SortedMap // Transactions by address
	slots     int                                      // Slots taken by the tracked transactions
	journaled int                                      // Slots appended to the journal since its last rotation
	limits    Limits                                   // Bounds of the tracked set
	warned    time.Time                                // Last warning about a transaction the limits kept out

	journal   *journal      // Journal of local transaction to back up to disk
	rejournal time.Duration // How often to rotate journal
	pool      trackedTxPool // The tx pool to interact with
	signer    types.Signer

	shutdownCh chan struct{}
	mu         sync.Mutex
	wg         sync.WaitGroup
}

type trackedTxPool interface {
	Add([]*types.Transaction, bool) []error
	Has(common.Hash) bool
	Nonce(common.Address) uint64
}

type recheckResult struct {
	nonces  map[common.Address]uint64
	missing []*types.Transaction
	numOk   int
}

// New creates a new TxTracker
func New(journalPath string, journalTime time.Duration, limits Limits, chainConfig *params.ChainConfig, next *txpool.TxPool) *TxTracker {
	pool := &TxTracker{
		all:        make(map[common.Hash]*types.Transaction),
		byAddr:     make(map[common.Address]*legacypool.SortedMap),
		limits:     limits,
		signer:     types.LatestSigner(chainConfig),
		shutdownCh: make(chan struct{}),
		pool:       next,
	}
	if journalPath != "" {
		pool.journal = newTxJournal(journalPath)
		pool.rejournal = journalTime
	}
	return pool
}

// Track adds a transaction to the tracked set and reports whether it is tracked.
// Note: blob-type transactions are ignored.
func (tracker *TxTracker) Track(tx *types.Transaction) bool {
	if ignored(tx) {
		return false
	}
	if tracker.TrackAll([]*types.Transaction{tx}) == 1 {
		return true
	}
	// Included transactions hold their slots until the next recheck. Release
	// the sender's before giving up on the limits.
	if tracker.releaseIncluded(tx) && tracker.TrackAll([]*types.Transaction{tx}) == 1 {
		return true
	}
	tracker.noteUntracked()
	return false
}

// ignored reports whether tx is of a kind the tracker never tracks.
func ignored(tx *types.Transaction) bool {
	return tx.Type() == types.BlobTxType
}

// noteUntracked records a transaction the limits kept out of the tracked set,
// and warns about it at most once per recheck interval.
func (tracker *TxTracker) noteUntracked() {
	untrackedMeter.Mark(1)

	tracker.mu.Lock()
	defer tracker.mu.Unlock()

	if time.Since(tracker.warned) < recheckInterval {
		return
	}
	tracker.warned = time.Now()
	log.Warn("Local transaction tracker at its limits, not tracking new transactions", "tracked", len(tracker.all), "slots", tracker.slots)
}

// releaseIncluded drops the tracked transactions of tx's sender that the chain
// has already included, and reports whether there were any. The nonce is read
// before taking the lock, so the lock is never held across a state read.
func (tracker *TxTracker) releaseIncluded(tx *types.Transaction) bool {
	addr, err := types.Sender(tracker.signer, tx)
	if err != nil {
		return false
	}
	nonce := tracker.pool.Nonce(addr)

	tracker.mu.Lock()
	defer tracker.mu.Unlock()

	txs := tracker.byAddr[addr]
	if txs == nil {
		return false
	}
	stales := txs.Forward(nonce)
	for _, tx := range stales {
		delete(tracker.all, tx.Hash())
		tracker.slots -= numSlots(tx)
	}
	return len(stales) > 0
}

// TrackAll adds a list of transactions to the tracked set and returns how many
// of them are tracked.
// Note: blob-type transactions are ignored.
func (tracker *TxTracker) TrackAll(txs []*types.Transaction) int {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()

	var tracked int
	for _, tx := range txs {
		if tracker.track(tx) {
			tracked++
		}
	}
	localGauge.Update(int64(len(tracker.all)))
	return tracked
}

// track adds a transaction to the tracked set, in place of any tracked one with
// the same sender and nonce, and reports whether it is tracked.
func (tracker *TxTracker) track(tx *types.Transaction) bool {
	if ignored(tx) {
		return false
	}
	// If we're already tracking it, it's a no-op
	if _, ok := tracker.all[tx.Hash()]; ok {
		return true
	}
	// Theoretically, checking the error here is unnecessary since sender recovery
	// is already part of basic validation. However, retrieving the sender address
	// from the transaction cache is effectively a no-op if it was previously verified.
	// Therefore, the error is still checked just in case.
	addr, err := types.Sender(tracker.signer, tx)
	if err != nil {
		return false
	}
	old, ok := tracker.reserve(addr, tx)
	if !ok {
		return false
	}
	if old != nil {
		delete(tracker.all, old.Hash())
	}
	tracker.all[tx.Hash()] = tx
	if tracker.byAddr[addr] == nil {
		tracker.byAddr[addr] = legacypool.NewSortedMap()
	}
	tracker.byAddr[addr].Put(tx)
	tracker.appendJournal(tx)
	return true
}

// appendJournal writes a newly tracked transaction to the journal while the
// append budget lasts. Past it the transaction reaches the journal with the
// next rotation, which recheck brings forward.
func (tracker *TxTracker) appendJournal(tx *types.Transaction) {
	if tracker.journal == nil || tracker.journaled >= tracker.limits.maxSlots() {
		return
	}
	if err := tracker.journal.insert(tx); err == nil {
		tracker.journaled += numSlots(tx)
	}
}

// reserve takes the slots a transaction needs and returns the tracked
// transaction it replaces, if any. It reports false, changing nothing, if the
// transaction doesn't fit the tracker's limits.
func (tracker *TxTracker) reserve(addr common.Address, tx *types.Transaction) (*types.Transaction, bool) {
	var (
		old   *types.Transaction
		slots = tracker.slots + numSlots(tx)
	)
	if txs := tracker.byAddr[addr]; txs != nil {
		if old = txs.Get(tx.Nonce()); old != nil {
			slots -= numSlots(old)
		} else if txs.Len() >= tracker.limits.maxAccountTxs() {
			return nil, false
		}
	}
	if slots > tracker.limits.maxSlots() {
		return nil, false
	}
	tracker.slots = slots
	return old, true
}

func numSlots(tx *types.Transaction) int {
	return int((tx.Size() + txSlotSize - 1) / txSlotSize)
}

// expire drops an account's transactions that the node first saw more than
// the lifetime ago, and returns how many it dropped. A transaction that can
// never be included, such as one above a nonce gap, would otherwise hold its
// slots for good.
func (tracker *TxTracker) expire(txs *legacypool.SortedMap) int {
	deadline := time.Now().Add(-tracker.limits.lifetime())
	expired := txs.Filter(func(tx *types.Transaction) bool {
		return tx.Time().Before(deadline)
	})
	for _, tx := range expired {
		delete(tracker.all, tx.Hash())
		tracker.slots -= numSlots(tx)
	}
	return len(expired)
}

// rotateJournal rewrites the journal with the given transactions. A failed
// rotation leaves the append budget spent, so the next recheck tries again.
func (tracker *TxTracker) rotateJournal(txs map[common.Address]types.Transactions) {
	if tracker.journal == nil {
		return
	}
	if err := tracker.journal.rotate(txs); err != nil {
		log.Warn("Transaction journal rotation failed", "err", err)
		return
	}
	tracker.journaled = 0
}

// Has reports whether the tracker holds hash, including transactions awaiting
// resubmission after pool eviction.
func (tracker *TxTracker) Has(hash common.Hash) bool {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	_, ok := tracker.all[hash]
	return ok
}

// recheck checks and returns any transactions that needs to be resubmitted.
func (tracker *TxTracker) recheck(journalCheck bool) []*types.Transaction {
	snapshot := tracker.snapshot()
	result := tracker.inspect(snapshot)

	tracker.mu.Lock()
	defer tracker.mu.Unlock()

	numStales := 0
	for sender, nonce := range result.nonces {
		txs := tracker.byAddr[sender]
		stales := txs.Forward(nonce)
		for _, tx := range stales {
			delete(tracker.all, tx.Hash())
			tracker.slots -= numSlots(tx)
		}
		numStales += tracker.expire(txs)
		numStales += len(stales)
		if txs.Len() == 0 {
			delete(tracker.byAddr, sender)
		}
	}
	resubmits := make([]*types.Transaction, 0, len(result.missing))
	for _, tx := range result.missing {
		if _, ok := tracker.all[tx.Hash()]; ok {
			resubmits = append(resubmits, tx)
		}
	}

	if journalCheck || tracker.journaled >= tracker.limits.maxSlots() { // rejournal
		rejournal := make(map[common.Address]types.Transactions)
		for _, tx := range tracker.all {
			addr, _ := types.Sender(tracker.signer, tx)
			rejournal[addr] = append(rejournal[addr], tx)
		}
		// Sort them
		for _, list := range rejournal {
			// cmp(a, b) should return a negative number when a < b,
			slices.SortFunc(list, func(a, b *types.Transaction) int {
				return int(a.Nonce() - b.Nonce())
			})
		}
		// Rejournal the tracker while holding the lock. No new transactions will
		// be added to the old journal during this period, preventing any potential
		// transaction loss.
		tracker.rotateJournal(rejournal)
	}
	localGauge.Update(int64(len(tracker.all)))
	log.Debug("Tx tracker status", "need-resubmit", len(resubmits), "stale", numStales, "ok", result.numOk)
	return resubmits
}

func (tracker *TxTracker) snapshot() map[common.Address]types.Transactions {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()

	snapshot := make(map[common.Address]types.Transactions, len(tracker.byAddr))
	for sender, txs := range tracker.byAddr {
		snapshot[sender] = txs.Flatten()
	}
	return snapshot
}

func (tracker *TxTracker) inspect(snapshot map[common.Address]types.Transactions) recheckResult {
	result := recheckResult{nonces: make(map[common.Address]uint64, len(snapshot))}
	for sender, txs := range snapshot {
		nonce := tracker.pool.Nonce(sender)
		result.nonces[sender] = nonce
		for _, tx := range txs {
			if tx.Nonce() < nonce {
				continue
			}
			if tracker.pool.Has(tx.Hash()) {
				result.numOk++
			} else {
				result.missing = append(result.missing, tx)
			}
		}
	}
	return result
}

// Start implements node.Lifecycle interface
// Start is called after all services have been constructed and the networking
// layer was also initialized to spawn any goroutines required by the service.
func (tracker *TxTracker) Start() error {
	tracker.wg.Add(1)
	go tracker.loop()
	return nil
}

// Stop implements node.Lifecycle interface
// Stop terminates all goroutines belonging to the service, blocking until they
// are all terminated.
func (tracker *TxTracker) Stop() error {
	close(tracker.shutdownCh)
	tracker.wg.Wait()
	return nil
}

// resubmit adds txs back to the pool and stops tracking those refused below the
// producers' base fee floor: they were swept after a floor was confirmed, and
// retrying cannot help while it holds. The next rejournal drops them from disk.
func (tracker *TxTracker) resubmit(txs []*types.Transaction) {
	errs := tracker.pool.Add(txs, false)

	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	for i, err := range errs {
		if errors.Is(err, legacypool.ErrBelowBaseFeeFloor) {
			tracker.dropFloorRefusedLocked(txs[i], err)
		}
	}
	localGauge.Update(int64(len(tracker.all)))
}

// dropFloorRefusedLocked stops tracking a transaction the pool refused below
// the base fee floor. The caller must hold tracker.mu.
func (tracker *TxTracker) dropFloorRefusedLocked(tx *types.Transaction, err error) {
	// The tracker may have dropped it already while the pool was busy
	// (included, expired): release its slots only once.
	if _, ok := tracker.all[tx.Hash()]; !ok {
		return
	}
	delete(tracker.all, tx.Hash())
	tracker.slots -= numSlots(tx)
	floorDroppedMeter.Mark(1)
	log.Warn("Stopped tracking local transaction below the base fee floor", "hash", tx.Hash(), "err", err)
	addr, serr := types.Sender(tracker.signer, tx)
	if serr != nil {
		return
	}
	// A replacement with the same nonce may have been tracked while the
	// pool was busy: only unlink the refused transaction itself.
	if list := tracker.byAddr[addr]; list != nil {
		if cur := list.Get(tx.Nonce()); cur != nil && cur.Hash() == tx.Hash() {
			list.Remove(tx.Nonce())
		}
		if list.Len() == 0 {
			delete(tracker.byAddr, addr)
		}
	}
}

func (tracker *TxTracker) loop() {
	defer tracker.wg.Done()

	if tracker.journal != nil {
		tracker.journal.load(func(transactions []*types.Transaction) []error {
			tracker.TrackAll(transactions)
			return nil
		})

		// Setup the writer for the upcoming transactions
		if err := tracker.journal.setupWriter(); err != nil {
			log.Error("Failed to setup the journal writer", "err", err)
			return
		}
		defer tracker.journal.close()
	}
	var (
		lastJournal = time.Now()
		timer       = time.NewTimer(10 * time.Second) // Do initial check after 10 seconds, do rechecks more seldom.
	)
	for {
		select {
		case <-tracker.shutdownCh:
			return
		case <-timer.C:
			var rejournal bool
			if tracker.journal != nil && time.Since(lastJournal) > tracker.rejournal {
				rejournal, lastJournal = true, time.Now()
				log.Debug("Rejournal the transaction tracker")
			}
			resubmits := tracker.recheck(rejournal)
			if len(resubmits) > 0 {
				tracker.resubmit(resubmits)
			}
			timer.Reset(recheckInterval)
		}
	}
}
