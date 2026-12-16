package sequencer

import (
	"testing"

	"github.com/0xPolygon/sequence-store-proto/commitment"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/downloader/whitelist"
)

// A milestone source with nothing final covers no height, which is the answer
// ceiling gives the audit pass, so the live path holds too: the mark and the
// commitment stay, and a pass is queued that judges the height once a
// milestone covers it. Advancing instead would drop the commitment unjudged
// and leave that pass nothing to compare.
func TestLivePathHoldsWhileTheMilestoneSourceHasNothingFinal(t *testing.T) {
	cases := []struct {
		name string
		// source returns a milestone source that reports nothing final, and
		// the step that makes the head final.
		source func(h *execHarness, head *types.Header) (func() (bool, uint64, common.Hash), func())
	}{
		{
			// The number a source reports alongside false carries no meaning,
			// so one at the head must not let the mark step.
			name: "source reports nothing final",
			source: func(_ *execHarness, head *types.Header) (func() (bool, uint64, common.Hash), func()) {
				final := false
				return func() (bool, uint64, common.Hash) {
					return final, head.Number.Uint64(), head.Hash()
				}, func() { final = true }
			},
		},
		{
			name: "milestone purged by a rewind",
			source: func(h *execHarness, head *types.Header) (func() (bool, uint64, common.Hash), func()) {
				milestones := whitelist.NewService(h.chain.DB(), false, 0)
				milestones.ProcessMilestone(head.Number.Uint64(), head.Hash())
				milestones.PurgeMilestonesAfter(head.Number.Uint64() - 1)
				return milestones.GetWhitelistedMilestone, func() {
					milestones.ProcessMilestone(head.Number.Uint64(), head.Hash())
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := startExecHarness(t)
			db := h.chain.DB()
			consumer := newAuditTestConsumer(h)
			consumer.watching.Store(true)

			head := h.chain.CurrentBlock()
			number := head.Number.Uint64()
			if err := rawdb.WritePreconfAuditedThrough(db, number-1); err != nil {
				t.Fatalf("seed watermark: %v", err)
			}
			// One served transaction, which the empty canonical head does not carry.
			consumer.persistServed(number, 1, common.Hash{0xde, 0xad})

			var finalize func()
			consumer.finality, finalize = tc.source(h, head)

			consumer.handleCanonicalHead()

			if got := auditedThrough(t, db); got != number-1 {
				t.Fatalf("watermark = %d, want it held at %d while nothing is final", got, number-1)
			}
			if _, _, ok, _ := rawdb.ReadPreconfServed(db, number); !ok {
				t.Fatal("served commitment dropped before anything judged it")
			}
			if len(consumer.auditTrigger) != 1 {
				t.Fatal("holding for finality did not request an audit pass")
			}

			finalize()
			audit := &auditor{
				db: db, chain: h.chain, fetch: fetchFrom(t, nil),
				finalized: consumer.finalizedHeight, advance: consumer.advanceAudited, servedMu: &consumer.servedMu,
			}
			if _, err := audit.run(t.Context()); err != nil {
				t.Fatalf("audit: %v", err)
			}

			records := rawdb.ReadInvalidPreconfsInRange(db, number, number)
			if len(records) != 1 || records[0].Reason != servedMismatchReason {
				t.Fatalf("records = %+v, want one %s once a milestone covers the head", records, servedMismatchReason)
			}
			if got := auditedThrough(t, db); got != number {
				t.Fatalf("watermark = %d, want %d", got, number)
			}
		})
	}
}

// A commitment left by an earlier process has no pending entry behind it, so
// nothing on the live path compared it. The live path judges it against the
// canonical block before dropping it, by the audit's rule: a block that kept
// what was served clears it without a record, one that did not is recorded.
func TestLivePathJudgesAnInheritedServedCommitment(t *testing.T) {
	cases := []struct {
		name string
		// kept is how many of the two served transactions the canonical block
		// carries.
		kept       int
		milestone  bool
		wantRecord bool
	}{
		{name: "kept, milestone covers the head", kept: 2, milestone: true},
		{name: "not kept, milestone covers the head", kept: 1, milestone: true, wantRecord: true},
		{name: "kept, no milestone source", kept: 2},
		{name: "not kept, no milestone source", kept: 1, wantRecord: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := startExecHarness(t)
			db := h.chain.DB()
			served := types.Transactions{h.transfer(t, 0), h.transfer(t, 1)}

			block, _ := buildPartialReuseBlock(t, h, served[:tc.kept])
			number := block.NumberU64()
			serveInEarlierProcess(t, h, served)
			if count, _, ok, _ := rawdb.ReadPreconfServed(db, number); !ok || count != uint64(len(served)) {
				t.Fatalf("served commitment = (%d, %v), want %d transactions on disk", count, ok, len(served))
			}
			if _, err := h.chain.InsertChain(types.Blocks{block}, false); err != nil {
				t.Fatalf("insert canonical block: %v", err)
			}

			consumer := newAuditTestConsumer(h)
			consumer.watching.Store(true)
			if tc.milestone {
				consumer.finality = func() (bool, uint64, common.Hash) { return true, number, block.Hash() }
			}
			if err := rawdb.WritePreconfAuditedThrough(db, number-1); err != nil {
				t.Fatalf("seed watermark: %v", err)
			}

			consumer.handleCanonicalHead()

			if got := auditedThrough(t, db); got != number {
				t.Fatalf("watermark = %d, want %d", got, number)
			}
			if _, _, ok, _ := rawdb.ReadPreconfServed(db, number); ok {
				t.Fatal("served commitment left in place after it was judged")
			}
			records := rawdb.ReadInvalidPreconfsInRange(db, number, number)
			if tc.wantRecord && (len(records) != 1 || records[0].Reason != servedMismatchReason) {
				t.Fatalf("records = %+v, want one %s", records, servedMismatchReason)
			}
			if !tc.wantRecord && len(records) != 0 {
				t.Fatalf("records = %+v, want none: the canonical block kept what was served", records)
			}
		})
	}
}

// A commitment that cannot be read is neither judged nor dropped: the audit
// sweep below the watermark gets another try at it.
func TestLivePathLeavesAnUnreadableCommitmentInPlace(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	digest := common.Hash{0x01}

	if err := rawdb.WritePreconfServed(db, 7, 2, digest); err != nil {
		t.Fatalf("write served commitment: %v", err)
	}

	audit := &auditor{db: failingReadDB{db}}
	audit.judgeHeld(7)

	count, got, ok, err := rawdb.ReadPreconfServed(db, 7)
	if err != nil || !ok || count != 2 || got != digest {
		t.Fatalf("commitment = (%d, %x, %v, %v), want it left as written", count, got, ok, err)
	}

	if records := rawdb.ReadInvalidPreconfsInRange(db, 0, 10); len(records) != 0 {
		t.Fatalf("records = %v, want none for a commitment that was not judged", records)
	}
}

// serveInEarlierProcess serves txs at the height above the head through a
// consumer that is then dropped, which is what a process that stopped before
// the height went canonical leaves behind: a commitment and no pending entry.
func serveInEarlierProcess(t *testing.T, h *execHarness, txs types.Transactions) {
	t.Helper()

	s := h.session()
	cur := handleOK(t, s, openOn(h.chain.CurrentBlock(), h.config, commitment.Head{0x51}))
	for _, tx := range txs {
		raw, err := tx.MarshalBinary()
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		cur = handleOK(t, s, recordEntry(raw, cur))
	}
}
