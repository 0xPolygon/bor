package state

import "sync"

// prefetchedTries holds a StateDB's own copies of the prefetcher's tries.
// StateDB.Copy shares the prefetcher, and Verkle resolves every lookup to one
// trie whose updates must stick, so a consumer gets the same copy each time.
// Living on the consumer, the copies go away with it.
type prefetchedTries struct {
	lock  sync.Mutex
	from  *triePrefetcher
	tries map[string]Trie
}

func newPrefetchedTries() *prefetchedTries {
	return &prefetchedTries{tries: make(map[string]Trie)}
}

// get returns the copy of trie id from p, loading it on first use. Copies from
// a previous prefetcher are dropped.
func (c *prefetchedTries) get(p *triePrefetcher, id string, load func() Trie) Trie {
	c.lock.Lock()
	if c.from != p {
		c.from, c.tries = p, make(map[string]Trie)
	}
	tr := c.tries[id]
	c.lock.Unlock()

	if tr != nil {
		return tr
	}
	// Load outside the lock: it blocks until the fetcher terminates, and the
	// consumer's storage workers look up different tries concurrently.
	tr = load()

	c.lock.Lock()
	defer c.lock.Unlock()

	if c.from != p {
		return tr
	}
	if cached := c.tries[id]; cached != nil {
		return cached
	}
	c.tries[id] = tr

	return tr
}

// reset drops every copy and the prefetcher they came from.
func (c *prefetchedTries) reset() {
	c.lock.Lock()
	defer c.lock.Unlock()

	c.from, c.tries = nil, make(map[string]Trie)
}
