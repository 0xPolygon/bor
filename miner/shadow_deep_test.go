package miner

import (
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
)

// fakeDeepReader returns a fixed miss list once per drain call.
type fakeDeepReader struct {
	state.Reader
	queue [][]state.DeepMiss
}

func (f *fakeDeepReader) GetStats() state.ReaderStats           { return state.ReaderStats{} }
func (f *fakeDeepReader) GetPrefetchStats() state.PrefetchStats { return state.PrefetchStats{} }
func (f *fakeDeepReader) EnableDeep()                           {}
func (f *fakeDeepReader) DrainDeep() []state.DeepMiss {
	if len(f.queue) == 0 {
		return nil
	}
	out := f.queue[0]
	f.queue = f.queue[1:]

	return out
}

func TestShadowDeepClassify(t *testing.T) {
	state.DeepStats.Store(true)
	defer state.DeepStats.Store(false)

	us := time.Microsecond
	r := &fakeDeepReader{queue: [][]state.DeepMiss{
		{{Storage: true, Dur: 5 * us}},                   // probe: outside
		{{Storage: true, Dur: 50 * us}, {Dur: 200 * us}}, // never-sent tx
		nil, // probe
		{{Storage: true, Dur: 5 * us, Race: true}}, // sent-not-done tx (race still counts as b)
		nil, // probe
		{{Storage: true, Race: true}, {Storage: true, OtherCache: true}, {Storage: true}}, // ready tx
	}}
	env := &environment{processReader: r}
	a := &shadowApplyStats{}

	now := time.Now()
	for _, c := range []struct{ ready, sent bool }{{false, false}, {false, true}, {true, true}} {
		p := shadowTxProbe{ready: c.ready, sent: c.sent, start: now}
		p.deep = a.deepProbe(env, [32]byte{})
		p.deep.sentAt = now.Add(-3 * time.Millisecond).UnixNano()
		p.deep.doneAt = now.Add(-1 * time.Millisecond).UnixNano()
		a.deepRecord(env, p, nil)
	}
	d := a.Deep
	d.finish()

	if !d.On || d.Outside != 1 {
		t.Fatalf("on %v outside %d", d.On, d.Outside)
	}
	if d.Never.Slot != 1 || d.Never.Acct != 1 || d.SentNotDone.Slot != 1 {
		t.Fatalf("a/b classes wrong: %+v %+v", d.Never, d.SentNotDone)
	}
	if d.ReadyRace.Slot != 1 || d.ReadyOtherCache.Slot != 1 || d.ReadyOtherKey.Slot != 1 {
		t.Fatalf("ready classes wrong: %+v %+v %+v", d.ReadyRace, d.ReadyOtherCache, d.ReadyOtherKey)
	}
	if d.Fast != 4 || d.Mid != 1 || d.Slow != 1 || d.OtherCacheAny != 1 {
		t.Fatalf("buckets fast %d mid %d slow %d otherAny %d", d.Fast, d.Mid, d.Slow, d.OtherCacheAny)
	}
	if d.SentAgeP50 != 3 || d.LatencyP50 != 2 || d.LeadP50 != 1 {
		t.Fatalf("timing age %v latency %v lead %v", d.SentAgeP50, d.LatencyP50, d.LeadP50)
	}
}

func TestShadowDeep2Classify(t *testing.T) {
	state.DeepStats.Store(true)
	defer state.DeepStats.Store(false)

	m := newShadowDeepMaps()
	c := vm.NewShadowCounters(false)
	m.attach(c)
	if c.TxStart == nil || c.TxOutcome == nil {
		t.Fatal("attach did not wire the run maps")
	}

	h := func(b byte) common.Hash { return common.Hash{b} }
	// Plan: tx1 listed, tx2 cut, 10 gas skipped (already prefetched).
	rec := m.recorder()
	rec.plan(h(1), 5)
	rec.cut(h(2))
	rec.skip(10)
	rec.finish(100)

	now := time.Now()
	c.TxStart.Store(h(4), now.Add(-2*time.Millisecond).UnixNano())        // sent, running
	c.TxStart.Store(h(5), now.Add(-8*time.Millisecond).UnixNano())        // ready
	c.TxOutcome.Store(h(5), vm.PrefetchOutcomeReverted)                  // ...but its prefetch reverted
	c.TxOutcome.Store(h(6), vm.PrefetchOutcomeFailed)                    // sent, failed
	env := &environment{processReader: &fakeDeepReader{}, deepMaps: m}
	env.receipts = []*types.Receipt{{Status: types.ReceiptStatusSuccessful}}
	a := &shadowApplyStats{}

	for _, tc := range []struct {
		h           byte
		ready, sent bool
	}{{1, false, false}, {2, false, false}, {3, false, false}, {4, false, true}, {5, true, true}, {6, false, true}, {7, false, true}} {
		p := shadowTxProbe{ready: tc.ready, sent: tc.sent, start: now}
		p.deep = a.deepProbe(env, h(tc.h))
		if tc.sent {
			p.deep.sentAt = now.Add(-10 * time.Millisecond).UnixNano()
		}
		if tc.ready {
			p.deep.doneAt = now.Add(-1 * time.Millisecond).UnixNano()
		}
		a.deepRecord(env, p, nil)
	}
	d := a.Deep
	d.D2.planFrom(m)
	d.finish()
	x := d.D2

	if x.NeverPlanned.Txs != 1 || x.NeverCut.Txs != 1 || x.NeverUnseen.Txs != 1 {
		t.Fatalf("never: planned %d cut %d unseen %d", x.NeverPlanned.Txs, x.NeverCut.Txs, x.NeverUnseen.Txs)
	}
	if x.SentRunning.Txs != 1 || x.SentFailed.Txs != 1 || x.SentQueued.Txs != 1 {
		t.Fatalf("sent: running %d failed %d queued %d", x.SentRunning.Txs, x.SentFailed.Txs, x.SentQueued.Txs)
	}
	if x.ReadyRevOK.Txs != 1 || x.ReadySame.Txs != 0 {
		t.Fatalf("ready: revOK %d same %d", x.ReadyRevOK.Txs, x.ReadySame.Txs)
	}
	if x.QueueP50 != 8 || x.RunP50 != 7 { // queue [2 ms tx5, 8 ms tx4]: pct(.5) takes the upper one; run tx5 = 7 ms
		t.Fatalf("queue p50 %v run p50 %v", x.QueueP50, x.RunP50)
	}
	if x.Plans != 1 || x.PlanSentTx != 1 || x.PlanCutTx != 1 || x.SkipMgas != 10e-6 || x.BudgetMgas != 100e-6 {
		t.Fatalf("plan accounting %+v", x)
	}
}
