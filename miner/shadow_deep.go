package miner

import (
	"slices"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
)

// Lab-only deep stats (live shadow): classify every builder cache miss by why
// it happened, with its backing read time, and time the prefetch pipeline per
// tx. Costs performance: attribution only, never timing A/Bs.

// shadowDeepClass is one miss class in one build.
type shadowDeepClass struct {
	Txs  int     `json:"txs"` // txs in this class (part 2 classes only)
	Acct int     `json:"acct"`
	Slot int     `json:"slot"`
	Ms   float64 `json:"ms"` // backing read time of these misses
}

// shadowDeepStats explains the builder's cache misses of one build.
type shadowDeepStats struct {
	On bool `json:"on"`

	// Miss classes, by the tx that missed:
	Never       shadowDeepClass `json:"never"`       // (a) tx never handed to the prefetcher
	SentNotDone shadowDeepClass `json:"sentNotDone"` // (b) handed over, prefetch not done (queued, running or failed)
	// tx prefetched (done) before apply, and still missed:
	ReadyRace       shadowDeepClass `json:"readyRace"`       // (d) a prefetch was reading the same key at the same time
	ReadyOtherCache shadowDeepClass `json:"readyOtherCache"` // (e) key prefetched recently into another cache (earlier build / import)
	ReadyOtherKey   shadowDeepClass `json:"readyOtherKey"`   // (c) a key its prefetch did not read (state-dependent path)

	Outside       int `json:"outside"`       // misses between txs (not classified)
	OtherCacheAny int `json:"otherCacheAny"` // misses of keys prefetched into another cache, any class

	// Backing read time buckets (all classified misses).
	Fast int `json:"fast"` // < 10 µs
	Mid  int `json:"mid"`  // 10-100 µs
	Slow int `json:"slow"` // >= 100 µs

	// Prefetch pipeline timing, ms.
	SentAgeP50 float64 `json:"sentAgeP50"` // sent-not-done txs: apply start - first send
	SentAgeP90 float64 `json:"sentAgeP90"`
	LatencyP50 float64 `json:"latencyP50"` // ready txs: prefetch done - first send
	LatencyP90 float64 `json:"latencyP90"`
	LeadP50    float64 `json:"leadP50"` // ready txs: apply start - prefetch done
	NoSentTime int     `json:"noSentTime"`

	sentAge, latency, lead []float64

	D2 shadowDeep2Stats `json:"d2"` // part 2: never-sent reasons, pipeline, prefetch precision
}

// shadowDeepProbe is the per-tx state the deep stats need.
type shadowDeepProbe struct {
	on             bool
	sentAt, doneAt int64
	d2             shadowDeep2Probe
}

func drainDeep(r state.ReaderWithStats) []state.DeepMiss {
	if d, ok := r.(state.DeepReader); ok {
		return d.DrainDeep()
	}

	return nil
}

func loadNanos(m *sync.Map, h common.Hash) int64 {
	if m == nil {
		return 0
	}
	if v, ok := m.Load(h); ok {
		if t, ok := v.(int64); ok {
			return t
		}
	}

	return 0
}

// deepProbe runs before one tx: misses logged since the last tx are outside any tx.
func (a *shadowApplyStats) deepProbe(env *environment, h common.Hash) shadowDeepProbe {
	if !state.DeepStats.Load() {
		return shadowDeepProbe{}
	}

	a.Deep.On = true
	a.Deep.Outside += len(drainDeep(env.processReader))

	return shadowDeepProbe{on: true, sentAt: loadNanos(env.prefetchSent, h), doneAt: loadNanos(env.prefetchDoneAt, h), d2: env.deepMaps.probe(h)}
}

// deepRecord classifies the misses of one tx (included or not).
func (a *shadowApplyStats) deepRecord(env *environment, p shadowTxProbe, err error) {
	if !p.deep.on {
		return
	}

	d := &a.Deep
	sub := d.D2.sub(p, appliedOK(env, err))
	sub.Txs++
	for _, m := range drainDeep(env.processReader) {
		var c *shadowDeepClass
		switch {
		case !p.ready && !p.sent:
			c = &d.Never
		case !p.ready:
			c = &d.SentNotDone
		case m.Race:
			c = &d.ReadyRace
		case m.OtherCache:
			c = &d.ReadyOtherCache
		default:
			c = &d.ReadyOtherKey
		}

		if m.Storage {
			c.Slot++
			sub.Slot++
		} else {
			c.Acct++
			sub.Acct++
		}
		c.Ms += ms(m.Dur)
		sub.Ms += ms(m.Dur)

		if m.OtherCache {
			d.OtherCacheAny++
		}

		switch {
		case m.Dur < 10*time.Microsecond:
			d.Fast++
		case m.Dur < 100*time.Microsecond:
			d.Mid++
		default:
			d.Slow++
		}
	}

	start := p.start.UnixNano()
	switch {
	case p.ready:
		if p.deep.doneAt > 0 {
			d.lead = append(d.lead, ms(time.Duration(start-p.deep.doneAt)))
			if p.deep.sentAt > 0 {
				d.latency = append(d.latency, ms(time.Duration(p.deep.doneAt-p.deep.sentAt)))
			}
		}
	case p.sent:
		if p.deep.sentAt > 0 {
			d.sentAge = append(d.sentAge, ms(time.Duration(start-p.deep.sentAt)))
		} else {
			d.NoSentTime++
		}
	}
}

// pct returns the p-th percentile (0..1) of v (sorted in place), 0 if empty.
func pct(v []float64, p float64) float64 {
	if len(v) == 0 {
		return 0
	}
	slices.Sort(v)

	return v[min(len(v)-1, int(p*float64(len(v))))]
}

// finishDeep fills the percentiles of a copied stats value.
func (d *shadowDeepStats) finish() {
	if !d.On {
		return
	}
	d.SentAgeP50, d.SentAgeP90 = pct(d.sentAge, .5), pct(d.sentAge, .9)
	d.LatencyP50, d.LatencyP90 = pct(d.latency, .5), pct(d.latency, .9)
	d.LeadP50 = pct(d.lead, .5)
	d.D2.finish()
}
