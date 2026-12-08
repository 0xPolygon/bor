package sequencer

import (
	"context"
	"errors"
	"testing"

	pb "github.com/0xPolygon/sequence-store-proto/sequencestore/v1"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/ethdb"
)

func TestAuditSealedVerdictRetainsUnreadableCommitment(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mismatch bool
	}{
		{name: "matching seal"},
		{name: "mismatching seal", mismatch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := rawdb.NewMemoryDatabase()
			if err := rawdb.WritePreconfServed(db, 7, 3, servedDigest(7, servedTxs(3))); err != nil {
				t.Fatal(err)
			}
			it := db.NewIterator(nil, nil)
			if !it.Next() {
				t.Fatal("missing commitment")
			}
			key := append([]byte(nil), it.Key()...)
			it.Release()
			if err := db.Put(key, []byte{1}); err != nil {
				t.Fatal(err)
			}
			chain, sealed := auditFixture(t, 12)
			block := canonicalBlock(7, servedTxs(3))
			chain.blocks[7], chain.hashes[7] = block, block.Hash()
			if !tc.mismatch {
				sealed[7] = block.Header()
			}
			a := &auditor{db: db, chain: chain, fetch: fetchFrom(t, sealed)}
			var summary auditSummary
			if err := a.auditHeightInto(t.Context(), 7, &summary); err != nil {
				t.Fatal(err)
			}
			if present, err := db.Has(key); err != nil || !present {
				t.Fatalf("unreadable evidence removed: present=%v err=%v", present, err)
			}
			if summary.unheld != 1 {
				t.Fatalf("unheld = %d, want 1", summary.unheld)
			}
			records := rawdb.ReadInvalidPreconfsInRange(db, 7, 7)
			if tc.mismatch {
				if len(records) != 1 || records[0].Reason != unobservedMismatchReason {
					t.Fatalf("mismatch was not recorded: %v", records)
				}
			} else if len(records) != 0 {
				t.Fatalf("matching seal recorded as invalid: %v", records)
			}
		})
	}
}

func TestAuditRetainsCommitmentWhenVerdictWriteFails(t *testing.T) {
	for _, storeMismatch := range []bool{false, true} {
		t.Run(map[bool]string{false: "served mismatch", true: "store mismatch"}[storeMismatch], func(t *testing.T) {
			db := rawdb.NewMemoryDatabase()
			if err := rawdb.WritePreconfServed(db, 7, 3, servedDigest(7, servedTxs(3))); err != nil {
				t.Fatal(err)
			}
			chain, sealed := auditFixture(t, 12)
			chain.blocks[7] = canonicalBlock(7, servedTxs(2))
			if storeMismatch {
				chain.hashes[7] = chain.blocks[7].Hash()
			} else {
				delete(sealed, 7)
			}
			a := &auditor{db: failingWriteDB{db}, chain: chain, fetch: fetchFrom(t, sealed)}
			var summary auditSummary
			if err := a.auditHeightInto(t.Context(), 7, &summary); err != nil {
				t.Fatal(err)
			}
			if _, _, present, err := rawdb.ReadPreconfServed(db, 7); err != nil || !present {
				t.Fatalf("evidence lost after failed verdict write: present=%v err=%v", present, err)
			}
		})
	}
}

// ledgerRefusingDB refuses batched writes. In an audit pass only the
// invalidation ledger writes through a batch; the watermark and the served
// commitments are written directly, so they still land.
type ledgerRefusingDB struct {
	ethdb.Database
}

func (d ledgerRefusingDB) NewBatch() ethdb.Batch {
	return failingBatch{Batch: d.Database.NewBatch()}
}

var errStoreUnavailable = errors.New("store unavailable")

// unrecordedMismatchPass is a first pass that finds the store mismatch at 95
// but cannot write its record, and the way that pass ends.
type unrecordedMismatchPass struct {
	name    string
	through uint64
	stopAt  uint64 // the read that ends the pass early; zero lets it finish
	cancel  bool   // stopAt cancels the pass rather than failing the read
	wantErr error
}

// A store mismatch at a height this node never served, whose record the pass
// could not write, must hold the watermark below that height however the pass
// ends. Nothing at or below the mark is walked again, and with no served
// commitment there the verdict would be lost for good while the range read as
// compared and clean. Once the database recovers, the next pass records it.
func TestAuditHoldsTheWatermarkBelowAnUnrecordedMismatch(t *testing.T) {
	for _, tc := range []unrecordedMismatchPass{
		{name: "pass completes", through: 100},
		{
			name:    "store read fails past a checkpoint",
			through: 90 + auditCheckpointInterval + 10,
			stopAt:  90 + auditCheckpointInterval + 5,
			wantErr: errStoreUnavailable,
		},
		{name: "pass cancelled", through: 100, stopAt: 97, cancel: true, wantErr: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) { checkUnrecordedMismatchHeld(t, tc) })
	}
}

// checkUnrecordedMismatchHeld runs the first pass against a ledger that
// refuses the record at 95, checks the watermark stops just below it, and
// then retries on the recovered database.
func checkUnrecordedMismatchHeld(t *testing.T, tc unrecordedMismatchPass) {
	chain, sealed := auditFixture(t, tc.through)
	sealed[95] = testHeader(95, common.Hash{0xee})

	db := rawdb.NewMemoryDatabase()
	if err := rawdb.WritePreconfAuditedThrough(db, 90); err != nil {
		t.Fatalf("seed watermark: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	fetch := fetchFrom(t, sealed)
	first := &auditor{db: ledgerRefusingDB{db}, chain: chain, fetch: func(fctx context.Context, height uint64) ([]*pb.Entry, error) {
		switch {
		case height != tc.stopAt:
		case tc.cancel:
			cancel()
		default:
			return nil, errStoreUnavailable
		}

		return fetch(fctx, height)
	}}
	if _, err := first.run(ctx); !errors.Is(err, tc.wantErr) {
		t.Fatalf("first pass: err = %v, want %v", err, tc.wantErr)
	}
	if records := rawdb.ReadInvalidPreconfsInRange(db, 95, 95); len(records) != 0 {
		t.Fatalf("precondition: the record at 95 landed although the ledger refused it: %+v", records)
	}
	if got := auditedThrough(t, db); got != 94 {
		t.Fatalf("watermark = %d, want 94: it passed the mismatch at 95, which is not on record", got)
	}

	checkRecordedOnRetry(t, &auditor{db: db, chain: chain, fetch: fetch}, tc.through)
}

// checkRecordedOnRetry runs a pass on the recovered database: it walks the
// held height again, records the mismatch there, and then advances.
func checkRecordedOnRetry(t *testing.T, audit *auditor, through uint64) {
	t.Helper()

	if _, err := audit.run(t.Context()); err != nil {
		t.Fatalf("retry pass: %v", err)
	}
	records := rawdb.ReadInvalidPreconfsInRange(audit.db, 91, through)
	if len(records) != 1 || records[0].Number != 95 || records[0].Reason != unobservedMismatchReason {
		t.Fatalf("records = %+v, want one %s at 95", records, unobservedMismatchReason)
	}
	if got := auditedThrough(t, audit.db); got != through {
		t.Fatalf("watermark = %d, want %d once 95 is on record", got, through)
	}
}
