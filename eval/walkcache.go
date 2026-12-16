package eval

import (
	"container/list"
	"sync"
	"time"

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

// walkEntry is a walk and the now it was made at. Expirations only take
// relationships away, so a walk holds every candidate of any later moment at
// the same revision: it serves requests from then on, and never an older
// one, which might need a relationship that expired in between.
type walkEntry struct {
	key  walkKey
	ids  []string
	size int64
	from time.Time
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

func (c *WalkCache) get(k walkKey, now time.Time) ([]string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[k]
	if !ok || now.Before(el.Value.(*walkEntry).from) {
		c.misses++
		return nil, false
	}
	c.hits++
	c.order.MoveToFront(el)
	return el.Value.(*walkEntry).ids, true
}

// put keeps ids for k, walked at now, dropping the least recently used
// entries to make room. ids must not change after. An entry bigger than the
// whole budget isn't kept. A walk made earlier than the one kept replaces it,
// since it serves more requests.
func (c *WalkCache) put(k walkKey, ids []string, now time.Time) {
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
		e := el.Value.(*walkEntry)
		if !now.Before(e.from) {
			c.order.MoveToFront(el)
			return
		}
		c.order.Remove(el)
		delete(c.entries, k)
		c.used -= e.size
	}
	for c.used+size > c.budget {
		last := c.order.Back()
		e := last.Value.(*walkEntry)
		c.order.Remove(last)
		delete(c.entries, e.key)
		c.used -= e.size
		c.evictions++
	}
	c.entries[k] = c.order.PushFront(&walkEntry{key: k, ids: ids, size: size, from: now})
	c.used += size
}
