package server

import (
	"container/list"
	"sync"

	"github.com/chandanpasunoori/zbar/datastore"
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

type cacheEntry struct {
	key     cacheKey
	allowed bool
}

func newCache(size int) *cache {
	return &cache{size: size, items: map[cacheKey]*list.Element{}, order: list.New()}
}

func (c *cache) get(rev datastore.Revision, req string) (allowed, ok bool) {
	if c.size < 0 {
		return false, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.items[cacheKey{rev, req}]
	if !ok {
		return false, false
	}
	c.order.MoveToFront(e)
	return e.Value.(*cacheEntry).allowed, true
}

func (c *cache) put(rev datastore.Revision, req string, allowed bool) {
	if c.size < 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	k := cacheKey{rev, req}
	if e, ok := c.items[k]; ok {
		e.Value.(*cacheEntry).allowed = allowed
		c.order.MoveToFront(e)
		return
	}
	c.items[k] = c.order.PushFront(&cacheEntry{key: k, allowed: allowed})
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
