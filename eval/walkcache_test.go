package eval

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/tuple"
)

const walkSchema = `definition user {}
definition folder {
  relation viewer: user
  permission view = viewer
}
definition doc {
  relation parent: folder
  relation viewer: user
  relation editor: user
  permission view = viewer + parent->view
  permission edit = editor
}
`

// walkEnv: ann views 30 documents through folder f and edits e1, which she
// can't view; bob views x1 and x2.
func walkEnv(t *testing.T) *env {
	rels := []string{"folder:f#viewer@user:ann", "doc:e1#editor@user:ann", "doc:x1#viewer@user:bob", "doc:x2#viewer@user:bob"}
	for i := range 30 {
		rels = append(rels, fmt.Sprintf("doc:d%02d#parent@folder:f", i))
	}
	return newEnv(t, walkSchema, rels...)
}

var ann, bob = tuple.Subject{Type: "user", ID: "ann"}, tuple.Subject{Type: "user", ID: "bob"}

// pages reads a lookup in pages of n, each from a new evaluator with walks
// as its cache, as a server answers each page; between pages, it runs
// between, if set.
func (e *env) pages(walks *WalkCache, typ, perm string, sub tuple.Subject, n int, between func()) [][]string {
	e.t.Helper()
	var out [][]string
	after := ""
	for {
		opts := e.opts
		opts.Walks = walks
		ids, next, err := New(e.schema, e.ds.At(e.head()), opts).LookupResources(context.Background(), typ, perm, sub, after, n)
		if err != nil {
			e.t.Fatal(err)
		}
		out = append(out, ids)
		if next == "" {
			return out
		}
		after = next
		if between != nil {
			between()
		}
	}
}

// Every page read through the cache is the page read without it, whether
// the walk is kept for the whole lookup or dropped partway.
func TestWalkCachePages(t *testing.T) {
	e := walkEnv(t)
	want := e.pages(nil, "doc", "view", ann, 7, nil)
	if len(want) != 5 || len(want[0]) != 7 {
		t.Fatalf("the lookup without a cache: %v", want)
	}
	c := NewWalkCache(1 << 20)
	if got := e.pages(c, "doc", "view", ann, 7, nil); !slices.EqualFunc(got, want, slices.Equal) {
		t.Fatalf("through the cache:\n got %v\nwant %v", got, want)
	}
	if s := c.Stats(); s.Misses != 1 || s.Hits != 4 || s.Entries != 1 || s.Bytes <= 0 {
		t.Fatalf("one walk for five pages: %+v", s)
	}
	// Room for one entry: bob's lookup between pages drops ann's walk.
	small := NewWalkCache(c.Stats().Bytes + 100)
	got := e.pages(small, "doc", "view", ann, 7, func() { e.pages(small, "doc", "view", bob, 7, nil) })
	if !slices.EqualFunc(got, want, slices.Equal) {
		t.Fatalf("with the walk dropped between pages:\n got %v\nwant %v", got, want)
	}
	if s := small.Stats(); s.Evictions < 4 || s.Hits != 0 {
		t.Fatalf("ann's walk should have been dropped before every page: %+v", s)
	}
}

// An entry serves only its own revision, subject, type and permission: in
// each case below, the cached walk would give a wrong answer, and the
// lookup must count a miss and answer as without a cache.
func TestWalkCacheKey(t *testing.T) {
	e := walkEnv(t)
	c := NewWalkCache(1 << 20)
	lookup := func(walks *WalkCache, typ, perm string, sub tuple.Subject) []string {
		opts := e.opts
		opts.Walks = walks
		ids, _, err := New(e.schema, e.ds.At(e.head()), opts).LookupResources(context.Background(), typ, perm, sub, "", 1000)
		if err != nil {
			t.Fatal(err)
		}
		return ids
	}
	primed := lookup(c, "doc", "view", ann)
	for _, k := range []struct {
		name      string
		typ, perm string
		sub       tuple.Subject
		write     string
	}{
		{"another permission", "doc", "edit", ann, ""},
		{"another type", "folder", "view", ann, ""},
		{"another subject", "doc", "view", bob, ""},
		{"another revision", "doc", "view", ann, "doc:new#parent@folder:f"},
	} {
		if k.write != "" {
			e.write(datastore.Touch, k.write)
		}
		misses := c.Stats().Misses
		want := lookup(nil, k.typ, k.perm, k.sub)
		got := lookup(c, k.typ, k.perm, k.sub)
		if !slices.Equal(got, want) || slices.Equal(want, primed) {
			t.Errorf("%s: through the cache %v, without it %v; the primed walk gave %v", k.name, got, want, primed)
		}
		if c.Stats().Misses != misses+1 {
			t.Errorf("%s: %d misses, want %d", k.name, c.Stats().Misses, misses+1)
		}
	}
}

// The least recently used entry goes first, and an entry bigger than the
// whole budget isn't kept.
func TestWalkCacheEviction(t *testing.T) {
	key := func(id string) walkKey {
		return walkKey{rev: 1, sub: tuple.Subject{Type: "user", ID: id}, typ: "doc", perm: "view"}
	}
	ids := []string{"a", "b"}
	c := NewWalkCache(0)
	c.put(key("x"), ids, t0)
	one := c.used
	if one != 0 {
		t.Fatalf("a zero budget kept %d bytes", one)
	}
	probe := NewWalkCache(1 << 20)
	probe.put(key("x"), ids, t0)
	size := probe.Stats().Bytes
	c = NewWalkCache(2 * size)
	c.put(key("x"), ids, t0)
	c.put(key("y"), ids, t0)
	c.get(key("x"), t0) // x is now the most recently used
	c.put(key("z"), ids, t0)
	if _, ok := c.get(key("y"), t0); ok {
		t.Fatal("y, the least recently used, was kept")
	}
	if _, ok := c.get(key("x"), t0); !ok {
		t.Fatal("x, used since, was dropped")
	}
	if s := c.Stats(); s.Evictions != 1 || s.Entries != 2 || s.Bytes != 2*size {
		t.Fatalf("stats %+v, want 1 eviction, 2 entries, %d bytes", s, 2*size)
	}
	big := make([]string, 1000)
	for i := range big {
		big[i] = strings.Repeat("x", 10)
	}
	c.put(key("big"), big, t0)
	if _, ok := c.get(key("big"), t0); ok || c.Stats().Entries != 2 {
		t.Fatalf("an entry over the budget was kept: %+v", c.Stats())
	}
}

// TestWalkCacheAccounting checks the cache's byte count: one put that needs
// several evictions still ends within the budget, a key put twice counts
// once, and each id counts at least its bytes and a string header.
func TestWalkCacheAccounting(t *testing.T) {
	key := func(id string) walkKey {
		return walkKey{rev: 1, sub: tuple.Subject{Type: "user", ID: id}, typ: "doc", perm: "view"}
	}
	sizeOf := func(k walkKey, ids []string) int64 {
		probe := NewWalkCache(1 << 30)
		probe.put(k, ids, t0)
		return probe.Stats().Bytes
	}
	small := []string{"a"}
	s := sizeOf(key("u1"), small)

	// A big entry, between one and two small ones, needs two evicted.
	var big []string
	for sizeOf(key("u4"), big) <= s {
		big = append(big, "b")
	}
	if b := sizeOf(key("u4"), big); b > 2*s {
		t.Fatalf("the big entry is %d bytes, over two small ones (%d)", b, 2*s)
	}
	c := NewWalkCache(3 * s)
	for _, id := range []string{"u1", "u2", "u3"} {
		c.put(key(id), small, t0)
	}
	c.put(key("u4"), big, t0)
	if st := c.Stats(); st.Bytes > 3*s || st.Entries != 2 || st.Evictions != 2 {
		t.Fatalf("after a put that needs two evictions: %+v, want at most %d bytes, 2 entries and 2 evictions", st, 3*s)
	}
	if _, ok := c.get(key("u4"), t0); !ok {
		t.Fatal("the big entry wasn't kept")
	}

	// Two lookups that miss at once both put the same walk.
	c = NewWalkCache(1 << 20)
	c.put(key("u1"), small, t0)
	c.put(key("u1"), small, t0)
	if st := c.Stats(); st.Entries != 1 || st.Bytes != s {
		t.Fatalf("a key put twice: %+v, want 1 entry of %d bytes", st, s)
	}
	// An older walk replaces the one kept, and still counts once.
	c = NewWalkCache(1 << 20)
	c.put(key("u1"), small, t0.Add(time.Hour))
	c.put(key("u1"), small, t0)
	if _, ok := c.get(key("u1"), t0); !ok {
		t.Fatal("the older walk, put second, wasn't kept")
	}
	if st := c.Stats(); st.Entries != 1 || st.Bytes != s {
		t.Fatalf("an older walk put over a newer one: %+v, want 1 entry of %d bytes", st, s)
	}

	// A floor on honest accounting, not the exact formula: every id costs
	// its bytes and a string header.
	const n, l = 100, 22
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("%0*d", l, i)
	}
	if got := sizeOf(key("u5"), ids); got < n*(l+16) {
		t.Fatalf("%d ids of %d bytes count %d bytes, under %d", n, l, got, n*(l+16))
	}
}

// t0 is the moment the walk cache tests compute at.
var t0 = time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
