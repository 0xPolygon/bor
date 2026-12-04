package miner

import (
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/core/state"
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
		a.deepRecord(env, p)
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
