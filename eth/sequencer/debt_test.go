package sequencer

import (
	"math/big"
	"slices"
	"testing"

	"github.com/0xPolygon/sequence-store-proto/commitment"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// A probe-inferred boundary is not a decoded seal: recording it as the
// sealed tip told every backfill the height was owed nothing, and an
// outage's partial delivery at exactly that height became a permanent hole
// (devnet height 364: partial 340/1399, skipped by every repairer).
func TestInferredBoundaryDoesNotAdvanceTheSealedTip(t *testing.T) {
	p := barePublisher()
	p.chain = &fakeChain{}

	p.applyTail(tailInfo{haveSeal: true, lastSealHeight: 9}) // no sealDecoded

	p.mu.Lock()
	tip := p.storeSealedTip
	p.mu.Unlock()

	if tip != 0 {
		t.Fatalf("storeSealedTip = %d from an inferred boundary, want 0: "+
			"only a decoded seal proves anything is sealed", tip)
	}
}

// Priming from an undecoded boundary includes the boundary height itself: it
// may be a partial delivery, and a duplicate generation is cheaper than a
// hole.
func TestPrimeIncludesAnUndecodedBoundary(t *testing.T) {
	p := barePublisher()
	p.chain = &fakeChain{}

	p.mu.Lock()
	p.primeBackfillLocked(tailInfo{haveSeal: true, lastSealHeight: 7}, 10)
	from, to := p.pendingFrom, p.pendingTo
	p.mu.Unlock()

	if from != 7 || to != 9 {
		t.Fatalf("pending = [%d,%d], want [7,9]: an inferred boundary at 7 "+
			"may be a partial window and must be re-delivered", from, to)
	}
}

// And a decoded seal at the boundary starts the range above it, as before.
func TestPrimeExcludesADecodedSeal(t *testing.T) {
	p := barePublisher()
	p.chain = &fakeChain{}

	p.mu.Lock()
	p.primeBackfillLocked(tailInfo{haveSeal: true, sealDecoded: true, lastSealHeight: 7}, 10)
	from, to := p.pendingFrom, p.pendingTo
	p.mu.Unlock()

	if from != 8 || to != 9 {
		t.Fatalf("pending = [%d,%d], want [8,9]", from, to)
	}
}

// A refold that abandons unacked sealed heights must put them back in the
// pending range: the backfill advanced past them at build time, and without
// restoration nothing remembers the debt.
func TestAbandonedBackfillHeightsReturnToPending(t *testing.T) {
	p := barePublisher()
	chain := &fakeChain{blocks: map[uint64]*types.Block{}}
	p.chain = chain

	parent := common.Hash{0xef}
	for n := uint64(4); n <= 6; n++ {
		header := testHeader(n, parent)
		chain.blocks[n] = blockFor(header, nil)
		parent = header.Hash()
	}

	// The journal holds rebuilt-but-unacked seals for 4..5, as after a
	// backfill batch whose delivery lost its head race. pendingFrom has
	// already advanced past them.
	p.mu.Lock()
	cur := commitment.Seed(testChainID)
	fresh := newJournal()
	for n := uint64(4); n <= 5; n++ {
		next, ok := p.appendBlockLocked(fresh, cur, chain.blocks[n])
		if !ok {
			p.mu.Unlock()
			t.Fatal("appendBlock failed")
		}
		cur = next
	}
	p.journal = fresh
	p.ackedSeq = 0
	p.pendingFrom, p.pendingTo = 6, 6

	// A forward-jump refold abandons everything (empty suffix). The restored
	// debt is drained by this same refold's backfill, so the proof is the
	// rebuilt content: the fresh journal must carry the abandoned heights
	// again, not silently forget them.
	p.refoldLocked(commitment.Head{0x99}, ^uint64(0), nil)

	rebuilt := map[uint64]bool{}
	for _, it := range p.journal.items {
		if it.kind == entrySeal {
			rebuilt[it.height] = true
		}
	}
	p.mu.Unlock()

	for _, h := range []uint64{4, 5, 6} {
		if !rebuilt[h] {
			t.Fatalf("height %d not rebuilt after its batch was abandoned: "+
				"the debt was forgotten (rebuilt: %v)", h, rebuilt)
		}
	}
}

// A partial abandonment restores only what was actually abandoned: heights
// kept by the refold's suffix are still owed by the journal itself, and
// re-adding them to pending would double-deliver every surviving flush.
func TestPartialAbandonmentRestoresOnlyTheAbandonedHeights(t *testing.T) {
	p := barePublisher()
	chain := &fakeChain{blocks: map[uint64]*types.Block{}}
	p.chain = chain

	parent := common.Hash{0xef}
	for n := uint64(4); n <= 6; n++ {
		header := testHeader(n, parent)
		chain.blocks[n] = blockFor(header, nil)
		parent = header.Hash()
	}

	p.mu.Lock()
	cur := commitment.Seed(testChainID)
	fresh := newJournal()
	for n := uint64(4); n <= 6; n++ {
		next, ok := p.appendBlockLocked(fresh, cur, chain.blocks[n])
		if !ok {
			p.mu.Unlock()
			t.Fatal("appendBlock failed")
		}
		cur = next
	}
	p.journal = fresh
	p.ackedSeq = 0

	// The refold keeps height 6 (a live flush) and abandons 4-5.
	p.refoldLocked(commitment.Head{0x99}, 6, nil)
	from, to := p.pendingFrom, p.pendingTo

	rebuilt := map[uint64]int{}
	for _, it := range p.journal.items {
		if it.kind == entrySeal {
			rebuilt[it.height]++
		}
	}
	p.mu.Unlock()

	// 4 and 5 return via the restored pending range (drained by this same
	// refold's backfill); 6 survives via the suffix — exactly once each.
	for _, h := range []uint64{4, 5, 6} {
		if rebuilt[h] != 1 {
			t.Fatalf("height %d appears %d times, want exactly once "+
				"(pending was [%d,%d])", h, rebuilt[h], from, to)
		}
	}
}

// A collapse during an active drain reaches heights below pendingFrom — the
// stranded batch suffix is the journal's oldest content — and must merge
// into the pending range. Clobbering pendingTo downward inverted the range,
// which the backfill read as "nothing owed" and zeroed: 25 heights of a
// 50-block outage evaporated as permanent holes exactly that way.
func TestCollapseMergesIntoThePendingRange(t *testing.T) {
	p := barePublisher()
	p.pendingFrom, p.pendingTo = 254, 270

	parent := common.Hash{0xee}

	for n := uint64(228); n <= 231; n++ {
		header := testHeader(n, parent)
		p.OpenBlock(n, header.Time, parent, header.GasLimit, header.BaseFee)
		p.SealBlock(blockFor(header, nil))
		parent = header.Hash()
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.unackedSealsLocked() > journalHotSeals {
		t.Fatalf("collapse did not run: %d unacked seals", p.unackedSealsLocked())
	}

	if p.pendingFrom != 228 {
		t.Fatalf("pendingFrom = %d, want 228: the collapsed height must extend the range downward", p.pendingFrom)
	}

	if p.pendingTo != 270 {
		t.Fatalf("pendingTo = %d, want 270: the upper bound must never move down", p.pendingTo)
	}

	if p.pendingEntries == 0 {
		t.Fatal("collapsed entries were not accounted")
	}
}

// A dangling window names its height exactly, so it is primed even at height 1
// and remembered for settling; a seal edge at 1 still primes nothing.
func TestPrimeDanglingWindow(t *testing.T) {
	cases := []struct {
		name             string
		info             tailInfo
		number           uint64
		from, to, marked uint64
	}{
		{name: "dangling parent", info: tailInfo{tipOpen: true, tipOpenHeight: 4}, number: 5, from: 4, to: 4, marked: 4},
		{name: "dangling at height 1", info: tailInfo{tipOpen: true, tipOpenHeight: 1}, number: 2, from: 1, to: 1, marked: 1},
		{name: "window at our height", info: tailInfo{tipOpen: true, tipOpenHeight: 5}, number: 5},
		{name: "seal edge at 1", info: tailInfo{haveSeal: true, lastSealHeight: 1}, number: 2},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := barePublisher()
			p.chain = &fakeChain{}

			p.mu.Lock()
			p.primeBackfillLocked(tc.info, tc.number)
			from, to, marked := p.pendingFrom, p.pendingTo, p.danglingDebt
			p.mu.Unlock()

			if from != tc.from || to != tc.to || marked != tc.marked {
				t.Fatalf("pending [%d,%d] dangling %d, want [%d,%d] dangling %d", from, to, marked, tc.from, tc.to, tc.marked)
			}
		})
	}
}

// Only a decoded canonical seal at exactly the dangling height settles its
// debt; anything else leaves the backfill owed.
func TestSettleDanglingDebt(t *testing.T) {
	canonical := common.Hash{0x04}
	sealAt4 := tailInfo{sealDecoded: true, haveSeal: true, lastSealHeight: 4, lastSealHash: canonical}

	cases := []struct {
		name             string
		info             tailInfo
		dangling         uint64
		pendingFrom      uint64
		pendingTo        uint64
		wantFrom, wantTo uint64
	}{
		{name: "canonical seal settles", info: sealAt4, dangling: 4, pendingFrom: 4, pendingTo: 4},
		{name: "settles only its own height", info: sealAt4, dangling: 4, pendingFrom: 4, pendingTo: 6, wantFrom: 5, wantTo: 6},
		{name: "no dangling debt", info: sealAt4, pendingFrom: 4, pendingTo: 4, wantFrom: 4, wantTo: 4},
		{name: "debt starts lower", info: sealAt4, dangling: 4, pendingFrom: 3, pendingTo: 4, wantFrom: 3, wantTo: 4},
		{name: "inferred seal", info: tailInfo{haveSeal: true, lastSealHeight: 4, lastSealHash: canonical}, dangling: 4, pendingFrom: 4, pendingTo: 4, wantFrom: 4, wantTo: 4},
		{name: "seal at another height", info: tailInfo{sealDecoded: true, haveSeal: true, lastSealHeight: 5, lastSealHash: canonical}, dangling: 4, pendingFrom: 4, pendingTo: 4, wantFrom: 4, wantTo: 4},
		{name: "non-canonical seal", info: tailInfo{sealDecoded: true, haveSeal: true, lastSealHeight: 4, lastSealHash: common.Hash{0x99}}, dangling: 4, pendingFrom: 4, pendingTo: 4, wantFrom: 4, wantTo: 4},
		{name: "height reopened after its seal", info: tailInfo{sealDecoded: true, haveSeal: true, lastSealHeight: 4, lastSealHash: canonical, tipOpen: true, tipOpenHeight: 4}, dangling: 4, pendingFrom: 4, pendingTo: 4, wantFrom: 4, wantTo: 4},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := barePublisher()
			p.chain = &fakeChain{canonical: map[uint64]common.Hash{4: canonical}}
			p.danglingDebt, p.pendingFrom, p.pendingTo = tc.dangling, tc.pendingFrom, tc.pendingTo

			p.mu.Lock()
			p.settleDanglingDebtLocked(tc.info)
			from, to := p.pendingFrom, p.pendingTo
			p.mu.Unlock()

			if from != tc.wantFrom || to != tc.wantTo {
				t.Fatalf("pending [%d,%d], want [%d,%d]", from, to, tc.wantFrom, tc.wantTo)
			}
		})
	}
}

// Merged into lower standing debt, a dangling window keeps its exact height:
// a decoded canonical seal there is remembered, and the drain delivers the
// lower debt while skipping the sealed height.
func TestDanglingDebtSurvivesMerge(t *testing.T) {
	canonical := common.Hash{0x04}
	sealAt4 := tailInfo{sealDecoded: true, haveSeal: true, lastSealHeight: 4, lastSealHash: canonical}

	chain := &fakeChain{canonical: map[uint64]common.Hash{4: canonical}, blocks: map[uint64]*types.Block{}}
	for n := uint64(3); n <= 6; n++ {
		chain.blocks[n] = types.NewBlockWithHeader(&types.Header{Number: new(big.Int).SetUint64(n)})
	}

	p := barePublisher()
	p.chain = chain

	p.mu.Lock()
	defer p.mu.Unlock()

	p.pendingFrom, p.pendingTo = 3, 6
	p.primeBackfillLocked(tailInfo{tipOpen: true, tipOpenHeight: 4}, 5)

	if p.pendingFrom != 3 || p.pendingTo != 6 || p.danglingDebt != 4 {
		t.Fatalf("pending [%d,%d] dangling %d, want [3,6] dangling 4", p.pendingFrom, p.pendingTo, p.danglingDebt)
	}

	// Height 3 is still owed first: the seal at 4 is kept, not applied yet.
	p.settleDanglingDebtLocked(sealAt4)

	if p.pendingFrom != 3 || p.danglingDebt != 4 || p.danglingSeal != canonical {
		t.Fatalf("pending from %d dangling %d seal %x, want 3, 4 and the seal kept", p.pendingFrom, p.danglingDebt, p.danglingSeal)
	}

	fresh := newJournal()
	p.drainDebtLocked(fresh, p.head, p.pendingFrom, p.pendingTo)

	var heights []uint64
	for _, it := range fresh.items {
		if it.kind == entryOpen {
			heights = append(heights, it.height)
		}
	}

	if !slices.Equal(heights, []uint64{3, 5, 6}) || p.pendingFrom != 0 {
		t.Fatalf("drained %v pending from %d, want [3 5 6] and the debt cleared", heights, p.pendingFrom)
	}
}

// A seal proof lasts one read: once the drain stops right at the dangling
// height, only a read that still shows the seal there settles it.
func TestDanglingSealProofAppliesAtItsHeight(t *testing.T) {
	canonical := common.Hash{0x04}
	sealAt4 := tailInfo{sealDecoded: true, haveSeal: true, lastSealHeight: 4, lastSealHash: canonical}
	reopened := tailInfo{tipOpen: true, tipOpenHeight: 4}

	for name, tc := range map[string]struct {
		later    tailInfo
		wantFrom uint64
	}{
		"seal still in view":      {sealAt4, 5},
		"store emptied":           {tailInfo{}, 4},
		"store back to a prefix":  {tailInfo{sealDecoded: true, haveSeal: true, lastSealHeight: 2, lastSealHash: common.Hash{0x02}}, 4},
		"reopened after the seal": {tailInfo{sealDecoded: true, haveSeal: true, lastSealHeight: 4, lastSealHash: canonical, tipOpen: true, tipOpenHeight: 4}, 4},
	} {
		t.Run(name, func(t *testing.T) {
			p := barePublisher()
			p.chain = &fakeChain{canonical: map[uint64]common.Hash{4: canonical}}
			p.danglingDebt, p.pendingFrom, p.pendingTo = 4, 3, 6

			p.mu.Lock()
			defer p.mu.Unlock()

			p.settleDanglingDebtLocked(sealAt4)
			p.pendingFrom = 4 // a drain batch ended below the dangling height
			p.settleDanglingDebtLocked(tc.later)

			if p.pendingFrom != tc.wantFrom {
				t.Fatalf("pending from %d, want %d", p.pendingFrom, tc.wantFrom)
			}

			// A fresh dangling window starts without a proof.
			p.danglingSeal = canonical
			p.primeBackfillLocked(reopened, 5)

			if p.danglingSeal != (common.Hash{}) {
				t.Fatal("priming a dangling window kept a stale seal proof")
			}
		})
	}
}

// A store that goes back after the seal read (a restart shedding acked
// writes) may no longer hold the seal: the next read's drain rebuilds it.
func TestDanglingSealProofVoidedByStoreRollback(t *testing.T) {
	canonical := common.Hash{0x04}
	sealAt4 := tailInfo{sealDecoded: true, haveSeal: true, lastSealHeight: 4, lastSealHash: canonical}

	for name, rollback := range map[string]tailInfo{
		"empty store":     {},
		"prefix sealed 2": {sealDecoded: true, haveSeal: true, lastSealHeight: 2, lastSealHash: common.Hash{0x02}},
	} {
		t.Run(name, func(t *testing.T) {
			chain := &fakeChain{canonical: map[uint64]common.Hash{4: canonical}, blocks: map[uint64]*types.Block{}}
			for n := uint64(3); n <= 6; n++ {
				chain.blocks[n] = types.NewBlockWithHeader(&types.Header{Number: new(big.Int).SetUint64(n)})
			}

			p := barePublisher()
			p.chain = chain
			p.danglingDebt, p.pendingFrom, p.pendingTo = 4, 3, 6

			p.mu.Lock()
			defer p.mu.Unlock()

			p.settleDanglingDebtLocked(sealAt4)
			p.settleDanglingDebtLocked(rollback)

			fresh := newJournal()
			p.drainDebtLocked(fresh, p.head, p.pendingFrom, p.pendingTo)

			var heights []uint64
			for _, it := range fresh.items {
				if it.kind == entryOpen {
					heights = append(heights, it.height)
				}
			}

			if !slices.Equal(heights, []uint64{3, 4, 5, 6}) {
				t.Fatalf("drained %v, want [3 4 5 6]: the store lost the seal at 4", heights)
			}
		})
	}
}

// A reorg that replaces the sealed block voids the proof: the height is owed
// again, so neither the drain nor a later read may skip it.
func TestDanglingSealProofVoidedByReorg(t *testing.T) {
	sealed := common.Hash{0x04}
	sealAt4 := tailInfo{sealDecoded: true, haveSeal: true, lastSealHeight: 4, lastSealHash: sealed}

	chain := &fakeChain{canonical: map[uint64]common.Hash{4: sealed}, blocks: map[uint64]*types.Block{}}
	for n := uint64(3); n <= 5; n++ {
		chain.blocks[n] = types.NewBlockWithHeader(&types.Header{Number: new(big.Int).SetUint64(n)})
	}

	p := barePublisher()
	p.chain = chain
	p.danglingDebt, p.pendingFrom, p.pendingTo = 4, 3, 5

	p.mu.Lock()
	defer p.mu.Unlock()

	p.settleDanglingDebtLocked(sealAt4)
	chain.canonical[4] = common.Hash{0x44} // reorged

	fresh := newJournal()
	p.drainDebtLocked(fresh, p.head, 3, 5)

	var heights []uint64
	for _, it := range fresh.items {
		if it.kind == entryOpen {
			heights = append(heights, it.height)
		}
	}

	if !slices.Equal(heights, []uint64{3, 4, 5}) {
		t.Fatalf("drained %v, want [3 4 5]: a reorged height is owed again", heights)
	}

	p.danglingDebt, p.pendingFrom, p.pendingTo = 4, 4, 5
	p.settleDanglingDebtLocked(sealAt4)

	if p.pendingFrom != 4 {
		t.Fatalf("pending from %d, want 4: a reorged seal must not settle", p.pendingFrom)
	}
}

func TestDanglingDebtMarkerClearsPastTheDebt(t *testing.T) {
	cases := []struct {
		name                   string
		pendingFrom, pendingTo uint64
	}{
		{name: "debt drained"},
		{name: "debt advanced past it", pendingFrom: 5, pendingTo: 6},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := barePublisher()
			p.chain = &fakeChain{}
			p.danglingDebt, p.danglingSeal, p.pendingFrom, p.pendingTo = 4, common.Hash{0x04}, tc.pendingFrom, tc.pendingTo

			p.mu.Lock()
			p.settleDanglingDebtLocked(tailInfo{})
			marked, seal, from := p.danglingDebt, p.danglingSeal, p.pendingFrom
			p.mu.Unlock()

			if marked != 0 || seal != (common.Hash{}) || from != tc.pendingFrom {
				t.Fatalf("dangling %d pending from %d, want the marker cleared and the debt untouched", marked, from)
			}
		})
	}
}

func TestBackfillStart(t *testing.T) {
	for name, tc := range map[string]struct {
		info     tailInfo
		from     uint64
		dangling bool
	}{
		"decoded seal":                   {tailInfo{haveSeal: true, sealDecoded: true, lastSealHeight: 7}, 8, false},
		"inferred seal":                  {tailInfo{haveSeal: true, lastSealHeight: 7}, 7, false},
		"open window below":              {tailInfo{tipOpen: true, tipOpenHeight: 9}, 9, true},
		"open window at number":          {tailInfo{tipOpen: true, tipOpenHeight: 10}, 0, false},
		"nothing in view":                {tailInfo{}, 0, false},
		"parent reopened after its seal": {tailInfo{haveSeal: true, sealDecoded: true, lastSealHeight: 9, tipOpen: true, tipOpenHeight: 9}, 9, true},
		"reopened at our height":         {tailInfo{haveSeal: true, sealDecoded: true, lastSealHeight: 10, tipOpen: true, tipOpenHeight: 10}, 11, false},
		"next window after the seal":     {tailInfo{haveSeal: true, sealDecoded: true, lastSealHeight: 8, tipOpen: true, tipOpenHeight: 9}, 9, false},
	} {
		t.Run(name, func(t *testing.T) {
			from, dangling := backfillStart(tc.info, 10)
			if from != tc.from || dangling != tc.dangling {
				t.Fatalf("have (%d, %v), want (%d, %v)", from, dangling, tc.from, tc.dangling)
			}
		})
	}
}
