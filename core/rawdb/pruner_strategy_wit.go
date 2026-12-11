package rawdb

import (
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/log"
)

const (
	WitnessRetentionBlocks = 6400              // Minimum necessary distance between local header and latest non pruned witness
	WitnessPruneInterval   = 120 * time.Second // The time interval between each witness prune routine
)

type WitnessStrategy struct {
	retention    uint64
	interval     time.Duration
	witnessStore WitnessStore
}

func NewWitnessStrategy(ws WitnessStore) *WitnessStrategy {
	return &WitnessStrategy{
		retention:    WitnessRetentionBlocks,
		interval:     WitnessPruneInterval,
		witnessStore: ws,
	}
}

func (w *WitnessStrategy) Name() string            { return "witness pruner" }
func (w *WitnessStrategy) RetentionBlocks() uint64 { return w.retention }
func (w *WitnessStrategy) Interval() time.Duration { return w.interval }

func (w *WitnessStrategy) ReadCursor(db ethdb.KeyValueReader) *uint64 {
	return ReadWitnessPruneCursor(db)
}
func (w *WitnessStrategy) WriteCursor(db ethdb.KeyValueWriter, cur uint64) {
	WriteWitnessPruneCursor(db, cur)
}

func (w *WitnessStrategy) ReadPrunerHead(db ethdb.KeyValueReader) *uint64 {
	return ReadWitnessPruneHead(db)
}
func (w *WitnessStrategy) WritePrunerHead(db ethdb.KeyValueWriter, cur uint64) {
	WriteWitnessPruneHead(db, cur)
}

func (w *WitnessStrategy) FindEarliest(db ethdb.Database, cutoff uint64) (uint64, bool) {
	return findEarliestWitness(db, w.witnessStore, cutoff)
}
func (w *WitnessStrategy) ReadNumberHashes(db ethdb.Database, from, to uint64) []*NumberHash {
	nhs := ReadAllHashesInRange(db, from, to)

	// Freezing a block removes its header key, and blocks freeze at finality,
	// long before they leave the retention window. The frozen count is read
	// after the scan so a block frozen in between is still covered.
	frozen, err := db.Ancients()
	if err != nil {
		return nhs
	}
	for n := from; n <= to && n < frozen; n++ {
		if hash := ReadCanonicalHash(db, n); hash != (common.Hash{}) {
			nhs = append(nhs, &NumberHash{Number: n, Hash: hash})
		}
	}
	return nhs
}
func (w *WitnessStrategy) DeletePerHash(batch ethdb.KeyValueWriter, number uint64, hash common.Hash) {
	w.witnessStore.DeleteWitness(hash)
}
func (w *WitnessStrategy) DeletePerHeight(batch ethdb.KeyValueWriter, number uint64) {
	// nothing per height for witnesses
}

// rewindWitnessCursor moves the prune cursor back to the earliest witness still
// stored below it. Releases that looked up frozen blocks in the key-value store
// advanced the cursor without deleting their witnesses.
func rewindWitnessCursor(db ethdb.Database, ws WitnessStore) {
	cur := ReadWitnessPruneCursor(db)
	if cur == nil || *cur == 0 {
		return
	}
	earliest, ok := findEarliestWitness(db, ws, *cur-1)
	if !ok {
		return
	}
	log.Info("witness pruner: rewinding cursor to leftover witnesses", "cursor", *cur, "earliest", earliest)
	WriteWitnessPruneCursor(db, earliest)
}

// findEarliestWitness returns the smallest block number h in [0, hi] that has a witness.
// If none exists in the range, it returns (hi, false).
func findEarliestWitness(db ethdb.Database, ws WitnessStore, hi uint64) (uint64, bool) {
	var (
		lo    uint64 = 1
		res   uint64
		found bool
	)
	originalHi := hi

	for lo <= hi {
		mid := lo + (hi-lo)/2

		hash := ReadCanonicalHash(db, mid)
		if (hash == common.Hash{}) || !ws.HasWitness(hash) {
			// No witness at mid, earliest (if any) must be to the right.
			lo = mid + 1
			continue
		}

		// Witness exists at mid: record and move left to find earliest.
		res = mid
		found = true
		if mid == 0 {
			break
		}
		hi = mid - 1
	}
	if !found {
		return originalHi, found
	}
	return res, found
}
