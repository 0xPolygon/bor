package state

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

// Lab-only deep read attribution (live shadow). It costs performance: use it to
// explain WHY the builder misses its cache, never for timing A/Bs. When
// DeepStats is off, the readers pay one atomic load per read and nothing else.

// DeepStats switches deep read attribution on for all readers.
var DeepStats atomic.Bool

// DeepMiss is one builder (process-role) read that missed the shared cache.
type DeepMiss struct {
	Storage bool
	// Race: a prefetch reader inserted the key while this read was going to
	// the backing store (both paid the read).
	Race bool
	// OtherCache: a prefetch reader inserted this key recently into ANOTHER
	// cache (an earlier build or an import), so the work was lost.
	OtherCache bool
	Dur        time.Duration // backing read time
}

// DeepReader is implemented by readers that can log their misses.
type DeepReader interface {
	// EnableDeep starts logging misses (only while DeepStats is on).
	EnableDeep()
	// DrainDeep returns and clears the misses logged so far.
	DrainDeep() []DeepMiss
}

type deepKey struct {
	addr common.Address
	slot common.Hash
	acct bool
}

// recentPrefetch remembers which cache each recently prefetched key went into,
// across caches. Two generations, rotated every recentPrefetchSpan, so a key is
// remembered for between one and two spans.
type recentPrefetch struct {
	cur, prev atomic.Pointer[sync.Map]
	rotatedAt atomic.Int64
}

const recentPrefetchSpan = 30 * time.Second

var deepRecent = newRecentPrefetch()

func newRecentPrefetch() *recentPrefetch {
	r := &recentPrefetch{}
	r.cur.Store(new(sync.Map))
	r.prev.Store(new(sync.Map))
	r.rotatedAt.Store(time.Now().UnixNano())

	return r
}

func (r *recentPrefetch) add(k deepKey, owner *readerWithCache) {
	now := time.Now().UnixNano()
	if last := r.rotatedAt.Load(); now-last > int64(recentPrefetchSpan) && r.rotatedAt.CompareAndSwap(last, now) {
		r.prev.Store(r.cur.Load())
		r.cur.Store(new(sync.Map))
	}
	r.cur.Load().Store(k, owner)
}

// other reports whether k was prefetched recently into a cache other than owner.
func (r *recentPrefetch) other(k deepKey, owner *readerWithCache) bool {
	for _, m := range []*sync.Map{r.cur.Load(), r.prev.Load()} {
		if v, ok := m.Load(k); ok && v.(*readerWithCache) != owner {
			return true
		}
	}

	return false
}

// deepLog is the miss log of one process reader.
type deepLog struct {
	on     atomic.Bool
	mu     sync.Mutex
	misses []DeepMiss
}

// EnableDeep implements DeepReader.
func (r *readerWithCacheStats) EnableDeep() { r.deep.on.Store(true) }

// DrainDeep implements DeepReader.
func (r *readerWithCacheStats) DrainDeep() []DeepMiss {
	r.deep.mu.Lock()
	out := r.deep.misses
	r.deep.misses = nil
	r.deep.mu.Unlock()

	return out
}

// deepNote records one read. origin is the cache entry's origin (0 if none),
// inserted whether this read inserted the entry.
func (r *readerWithCacheStats) deepNote(k deepKey, incache, inserted bool, origin readerRole, dur time.Duration) {
	if r.role == rolePrefetch && inserted {
		deepRecent.add(k, r.readerWithCache)
		return
	}

	if r.role != roleProcess || incache || !r.deep.on.Load() {
		return
	}

	m := DeepMiss{Storage: !k.acct, Dur: dur}
	if !inserted && origin == rolePrefetch {
		m.Race = true
	} else {
		m.OtherCache = deepRecent.other(k, r.readerWithCache)
	}

	r.deep.mu.Lock()
	r.deep.misses = append(r.deep.misses, m)
	r.deep.mu.Unlock()
}
