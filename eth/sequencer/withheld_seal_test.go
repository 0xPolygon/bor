package sequencer

import (
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/miner"
)

// withheldSeal is one producer on a sealed parent, facing a generation
// another producer sealed at height 2 whose block the chain never receives.
type withheldSeal struct {
	h        *harness
	p        *Publisher
	parent   common.Hash
	record   *types.Transaction // the store generation's one transaction
	graceEnd time.Time
}

func newWithheldSeal(t *testing.T) *withheldSeal {
	t.Helper()

	h := startHarness(t)

	head := testHeader(1, common.Hash{0xef})
	chain := &fakeChain{canonical: map[uint64]common.Hash{1: head.Hash()}, current: head}
	p := newTestPublisher(t, h, chain)

	parent := sealHash(t, publishBlock(t, p, 1, common.Hash{0xef}, 1))
	waitHead(t, h, p, 5*time.Second)

	return &withheldSeal{h: h, p: p, parent: parent, record: testTx(t, 0)}
}

// sealElsewhere lands the other producer's generation at height 2, sealed
// just now.
func (s *withheldSeal) sealElsewhere(t *testing.T) {
	t.Helper()

	sealed := testHeader(2, s.parent)
	sealed.Time = uint64(time.Now().Unix())

	appendForeignOpenAt(t, s.h, 2, s.parent, sealed.Time)
	appendForeignRecord(t, s.h, s.record)
	appendForeignSeal(t, s.h, sealed)

	s.graceEnd = time.Unix(int64(sealed.Time), 0).Add(recoverGrace)
}

// rebuild runs one work cycle at height 2 with content of our own, the way
// the miner rebuilds after a refusal, and returns the gate's verdict.
func (s *withheldSeal) rebuild(t *testing.T, attempt int) miner.SealVerdict {
	t.Helper()

	if w := s.p.AdoptWindow(2, s.parent); w != nil || modeKind(s.p) != modeSealedWait {
		t.Fatalf("build %d: window=%v mode=%d, want the seal withheld (mode %d)",
			attempt, w != nil, modeKind(s.p), modeSealedWait)
	}

	ours := testHeader(2, s.parent)
	ours.Extra = []byte{byte(attempt)}
	s.p.SealBlock(blockFor(ours, []*types.Transaction{testTx(t, 9)}))

	return s.p.ConfirmSeal(20 * time.Millisecond)
}

// recovers runs the first work cycle after the grace and checks it rebuilds
// the store's generation and broadcasts it without publishing anything.
func (s *withheldSeal) recovers(t *testing.T) {
	t.Helper()

	if !time.Now().Before(s.graceEnd) {
		t.Fatal("the grace elapsed before the builds inside it were done")
	}

	time.Sleep(time.Until(s.graceEnd) + 100*time.Millisecond)

	w := s.p.AdoptWindow(2, s.parent)
	if w == nil || modeKind(s.p) != modeRecover {
		t.Fatalf("window=%v mode=%d after the grace, want the store's generation rebuilt (mode %d)",
			w != nil, modeKind(s.p), modeRecover)
	}

	if !w.Complete || len(w.Txs) != 1 || w.Txs[0].Hash() != s.record.Hash() {
		t.Fatalf("recovered window %+v does not carry the store's generation", w)
	}

	rebuilt := testHeader(2, s.parent)
	rebuilt.Time = w.Timestamp
	s.p.SealBlock(blockFor(rebuilt, w.Txs))

	if v := s.p.ConfirmSeal(20 * time.Millisecond); v == miner.SealRefused {
		t.Fatal("the rebuilt generation was refused")
	}

	sealed := 0

	for _, g := range readAllGenerations(t, s.h) {
		if g.height == 2 && g.sealed {
			sealed++
		}
	}

	if sealed != 1 {
		t.Fatalf("%d sealed generations at height 2, want the store's one", sealed)
	}
}

func sealedTipOf(p *Publisher) uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.sealedTip
}

// A withheld seal that is refused leaves the height as the store has it, so
// the build after the grace recovers the generation instead of muting itself
// behind a tip the refused block never earned.
func TestRefusedWithheldSealRecoversAfterGrace(t *testing.T) {
	s := newWithheldSeal(t)
	s.sealElsewhere(t)

	if v := s.rebuild(t, 1); v != miner.SealRefused {
		t.Fatalf("verdict = %v, want Refused", v)
	}

	if tip := sealedTipOf(s.p); tip != 1 {
		t.Errorf("sealed tip = %d after the refusal, want the parent's 1", tip)
	}

	s.recovers(t)
}

// Two producers race for the height and the other one's seal lands first.
// Ours is refused, and the miner then rebuilds about once a block period, so
// more builds than the refusal cap fit inside the grace. Each is refused,
// and the height still recovers once the grace has elapsed.
func TestLostSealRaceRebuildsInsideGraceStayRefused(t *testing.T) {
	s := newWithheldSeal(t)

	if w := s.p.AdoptWindow(2, s.parent); w != nil {
		t.Fatalf("adopted %+v at a clean boundary", w)
	}

	ours := testHeader(2, s.parent)
	tx := testTx(t, 5)
	s.p.OpenBlock(2, ours.Time, s.parent, ours.GasLimit, ours.BaseFee)
	s.p.PublishTx(tx)
	waitDrained(t, s.p, 5*time.Second)

	s.sealElsewhere(t)

	s.p.SealBlock(blockFor(ours, []*types.Transaction{tx}))

	if v := s.p.ConfirmSeal(sealGateBudget); v != miner.SealRefused {
		t.Fatalf("verdict = %v for the seal that lost the race, want Refused", v)
	}

	for attempt := 1; attempt <= maxGateRefusals+2; attempt++ {
		if v := s.rebuild(t, attempt); v != miner.SealRefused {
			t.Fatalf("build %d inside the grace: verdict = %v, want Refused", attempt, v)
		}
	}

	s.recovers(t)
}

// The store's grace hangs off a timestamp another producer wrote, and one
// dated ahead keeps every build withheld for as long as it says. The
// exemption is timed on our own clock instead: one grace period after the
// first withheld refusal they count, and the cap releases the height as it
// does for any other refusal.
func TestWithheldRefusalsCountPastOneGrace(t *testing.T) {
	p := barePublisher()

	refuse := func() miner.SealVerdict {
		p.sealedTip = 7
		p.gate = sealGate{height: 7, hash: common.Hash{0x07}, refuseOnTimeout: true, prevTip: 6}

		return p.refuseGated()
	}

	for i := 0; i <= maxGateRefusals; i++ {
		if v := refuse(); v != miner.SealRefused {
			t.Fatalf("refusal %d inside the grace: verdict = %v, want Refused", i, v)
		}
	}

	// Age the streak by one grace period rather than sleep through it.
	p.refusals.withheldSince = p.refusals.withheldSince.Add(-recoverGrace)

	for i := 0; i < maxGateRefusals; i++ {
		if v := refuse(); v != miner.SealRefused {
			t.Fatalf("counted refusal %d: verdict = %v, want Refused", i, v)
		}
	}

	if v := refuse(); v != miner.SealUnknown {
		t.Fatalf("verdict past the cap = %v, want Unknown: the height must not stay refused", v)
	}

	if p.sealedTip != 7 {
		t.Fatalf("sealed tip = %d, want 7: the released block is broadcast", p.sealedTip)
	}
}

func TestRefusalStreakAdd(t *testing.T) {
	var (
		none  time.Time
		first = time.Unix(1_700_000_000, 0)
	)

	cases := []struct {
		name      string
		since     time.Time
		withheld  bool
		now       time.Time
		wantCount int
		wantSince time.Time
	}{
		{"published refusal counts", none, false, first, 1, none},
		{"first withheld refusal starts the clock uncounted", none, true, first, 0, first},
		{"withheld refusal inside the grace", first, true, first.Add(recoverGrace - time.Nanosecond), 0, first},
		{"withheld refusal at the grace", first, true, first.Add(recoverGrace), 1, first},
		{"withheld refusal past the grace", first, true, first.Add(2 * recoverGrace), 1, first},
		{"published refusal inside the grace counts", first, false, first.Add(time.Second), 1, first},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := refusalStreak{height: 2, withheldSince: tc.since}
			s.add(tc.withheld, tc.now)

			if s.count != tc.wantCount || !s.withheldSince.Equal(tc.wantSince) {
				t.Fatalf("count=%d since=%v, want count=%d since=%v",
					s.count, s.withheldSince, tc.wantCount, tc.wantSince)
			}
		})
	}
}
