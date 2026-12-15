package eval

import (
	"container/list"
	"sync"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/tuple"
)

// WalkCache keeps the candidates a lookup's walk found, sorted, by
// revision, subject, resource type and permission, so that the later pages
// of a lookup check without walking again. It holds at most a budget of
// bytes, and drops what was used least recently first. Its entries never go
// stale: a revision's relationships and schema never change.
//
// A cache belongs to one store: two stores can number their revisions
// alike. It is safe for concurrent use.
type WalkCache struct {
	mu        sync.Mutex
	budget    int64
	used      int64
	order     *list.List // of *walkEntry, most recently used first
	entries   map[walkKey]*list.Element
	hits      int64
	misses    int64
	evictions int64
}

type walkKey struct {
	rev  datastore.Revision
	sub  tuple.Subject
	typ  string
	perm string
}

type walkEntry struct {
	key  walkKey
	ids  []string
	size int64
}

// WalkCacheStats are a cache's counts since it was made, and what it holds.
type WalkCacheStats struct {
	Hits, Misses, Evictions int64
	Bytes                   int64
	Entries                 int
}

// NewWalkCache returns a cache of at most budget bytes.
func NewWalkCache(budget int64) *WalkCache {
	return &WalkCache{budget: budget, order: list.New(), entries: map[walkKey]*list.Element{}}
}

// Stats returns the cache's counts.
func (c *WalkCache) Stats() WalkCacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return WalkCacheStats{Hits: c.hits, Misses: c.misses, Evictions: c.evictions, Bytes: c.used, Entries: len(c.entries)}
}

func (c *WalkCache) get(k walkKey) ([]string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[k]
	if !ok {
		c.misses++
		return nil, false
	}
	c.hits++
	c.order.MoveToFront(el)
	return el.Value.(*walkEntry).ids, true
}

// put keeps ids for k, dropping the least recently used entries to make
// room. ids must not change after. An entry bigger than the whole budget
// isn't kept.
func (c *WalkCache) put(k walkKey, ids []string) {
	size := int64(96 + len(k.sub.Type) + len(k.sub.ID) + len(k.sub.Relation) + len(k.typ) + len(k.perm))
	for _, id := range ids {
		size += int64(16 + len(id))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if size > c.budget {
		return
	}
	if el, ok := c.entries[k]; ok {
		c.order.MoveToFront(el)
		return
	}
	for c.used+size > c.budget {
		last := c.order.Back()
		e := last.Value.(*walkEntry)
		c.order.Remove(last)
		delete(c.entries, e.key)
		c.used -= e.size
		c.evictions++
	}
	c.entries[k] = c.order.PushFront(&walkEntry{key: k, ids: ids, size: size})
	c.used += size
}
