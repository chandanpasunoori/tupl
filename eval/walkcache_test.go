package eval

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/chandanpasunoori/zbar/datastore"
	"github.com/chandanpasunoori/zbar/tuple"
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
	c.put(key("x"), ids)
	one := c.used
	if one != 0 {
		t.Fatalf("a zero budget kept %d bytes", one)
	}
	probe := NewWalkCache(1 << 20)
	probe.put(key("x"), ids)
	size := probe.Stats().Bytes
	c = NewWalkCache(2 * size)
	c.put(key("x"), ids)
	c.put(key("y"), ids)
	c.get(key("x")) // x is now the most recently used
	c.put(key("z"), ids)
	if _, ok := c.get(key("y")); ok {
		t.Fatal("y, the least recently used, was kept")
	}
	if _, ok := c.get(key("x")); !ok {
		t.Fatal("x, used since, was dropped")
	}
	if s := c.Stats(); s.Evictions != 1 || s.Entries != 2 || s.Bytes != 2*size {
		t.Fatalf("stats %+v, want 1 eviction, 2 entries, %d bytes", s, 2*size)
	}
	big := make([]string, 1000)
	for i := range big {
		big[i] = strings.Repeat("x", 10)
	}
	c.put(key("big"), big)
	if _, ok := c.get(key("big")); ok || c.Stats().Entries != 2 {
		t.Fatalf("an entry over the budget was kept: %+v", c.Stats())
	}
}
