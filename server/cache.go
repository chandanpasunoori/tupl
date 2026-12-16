package server

import (
	"container/list"
	"sync"
	"time"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/tuple"
)

// cache holds check results by revision. A result at a revision never
// changes, so nothing is purged on writes: once a write commits and the feed
// delivers it, reads move to the new revision and miss. The cache is flushed
// when the feed breaks, since the server's view may then be stale.
type cache struct {
	size int

	mu    sync.Mutex
	items map[cacheKey]*list.Element
	order *list.List
}

type cacheKey struct {
	rev datastore.Revision
	req string
}

// cacheEntry is a result and the moments it holds for: from the now it was
// computed at, until the earliest expiration still to come among the
// relationships it read (zero: for good). A request outside them computes
// afresh. A request older than from would otherwise get an answer from its
// future, which a relationship that expired in between makes wrong.
type cacheEntry struct {
	key     cacheKey
	allowed bool
	from    time.Time
	until   tuple.Expiration
}

func (e *cacheEntry) holdsAt(now time.Time) bool {
	return !now.Before(e.from) && (e.until == 0 || now.UnixMicro() < int64(e.until))
}

func newCache(size int) *cache {
	return &cache{size: size, items: map[cacheKey]*list.Element{}, order: list.New()}
}

func (c *cache) get(rev datastore.Revision, req string, now time.Time) (allowed, ok bool) {
	if c.size < 0 {
		return false, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.items[cacheKey{rev, req}]
	if !ok || !e.Value.(*cacheEntry).holdsAt(now) {
		return false, false
	}
	c.order.MoveToFront(e)
	return e.Value.(*cacheEntry).allowed, true
}

// put keeps a result computed at from, holding until until. It never
// replaces a result computed later: an older request's answer is no use to
// the requests still to come.
func (c *cache) put(rev datastore.Revision, req string, allowed bool, from time.Time, until tuple.Expiration) {
	if c.size < 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	k := cacheKey{rev, req}
	if e, ok := c.items[k]; ok {
		if ce := e.Value.(*cacheEntry); !from.Before(ce.from) {
			ce.allowed, ce.from, ce.until = allowed, from, until
			c.order.MoveToFront(e)
		}
		return
	}
	c.items[k] = c.order.PushFront(&cacheEntry{key: k, allowed: allowed, from: from, until: until})
	for c.order.Len() > c.size {
		last := c.order.Back()
		c.order.Remove(last)
		delete(c.items, last.Value.(*cacheEntry).key)
	}
}

func (c *cache) flush() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items = map[cacheKey]*list.Element{}
	c.order.Init()
}
