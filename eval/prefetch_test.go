package eval

import (
	"context"
	"fmt"
	"iter"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/tuple"
)

// batching is a store's reader that reads for several filters at once, one
// at a time underneath, so a lookup prefetches; it counts the round trips
// a store would make and records what each batched read asked for.
type batching struct {
	datastore.Reader
	queries, batches int
	asked            []datastore.Filter
}

func (b *batching) Query(ctx context.Context, f datastore.Filter, p datastore.Page) iter.Seq2[tuple.Relationship, error] {
	b.queries++
	return b.Reader.Query(ctx, f, p)
}

func (b *batching) QueryEach(ctx context.Context, fs []datastore.Filter) ([][]tuple.Relationship, error) {
	b.batches++
	b.asked = append(b.asked, fs...)
	return datastore.QueryOneByOne(ctx, b.Reader, fs)
}

const prefetchSchema = `use expiration

caveat on_net(user_ip ipaddress, cidr string) {
	user_ip.in_cidr(cidr)
}

definition user {}

definition team {
  relation member: user | user with on_net | user with expiration | team#member
}

definition folder {
  relation parent: folder
  relation viewer: user | user:* | team#member | user with expiration
  permission view = viewer + parent->view
}

definition doc {
  relation parent: folder
  relation viewer: user | team#member | user with on_net
  relation banned: user | team#member
  permission view = (viewer + parent->view) - banned
}
`

// prefetchWorld is folders f0 to f3, f1 and f3 under f0 and f2 under f1,
// and docs d00 to d39 in them, with grants through teams, a wildcard,
// caveats, a ban and expirations: at prefetchNow, bob's grant on f2 has
// expired and ann's membership of eng hasn't. It returns the revision
// with all of it, and a later one that takes ann off f1 and gives her d01.
func prefetchWorld(t *testing.T) (*env, datastore.Revision, datastore.Revision) {
	t.Helper()
	e := newEnv(t, prefetchSchema)
	rels := []string{
		"folder:f1#parent@folder:f0", "folder:f2#parent@folder:f1", "folder:f3#parent@folder:f0",
		"folder:f0#viewer@team:all#member", "folder:f1#viewer@user:ann", "folder:f3#viewer@user:*",
		"team:all#member@team:eng#member", "team:ops#member@user:bob",
		`team:eng#member@user:cat[on_net:{"cidr":"10.0.0.0/8"}]`,
	}
	for i := range 40 {
		d := fmt.Sprintf("doc:d%02d", i)
		rels = append(rels, fmt.Sprintf("%s#parent@folder:f%d", d, i%4))
		if i%5 == 0 {
			rels = append(rels, d+"#viewer@user:bob")
		}
		if i%7 == 0 {
			rels = append(rels, d+"#viewer@team:ops#member")
		}
		if i%6 == 0 {
			rels = append(rels, d+"#banned@user:ann")
		}
		if i%9 == 0 {
			rels = append(rels, d+`#viewer@user:cat[on_net:{"cidr":"10.0.0.0/8"}]`)
		}
	}
	e.write(datastore.Touch, rels...)
	expiring := func(s string, at time.Time) tuple.Relationship {
		r := tuple.MustParse(s)
		r.Expiration = tuple.ExpiresAt(at)
		return r
	}
	e.writeRels(expiring("folder:f2#viewer@user:bob", T), expiring("team:eng#member@user:ann", T.Add(2*time.Hour)))
	r1 := e.head()
	e.write(datastore.Delete, "folder:f1#viewer@user:ann")
	r2 := e.write(datastore.Touch, "doc:d01#viewer@user:ann")
	return e, r1, r2
}

// prefetchNow is when prefetchWorld is read: one expiration has passed.
var prefetchNow = T.Add(time.Hour)

func docs(n int) []tuple.Object {
	out := make([]tuple.Object, n)
	for i := range out {
		out[i] = tuple.Object{Type: "doc", ID: fmt.Sprintf("d%02d", i)}
	}
	return out
}

var prefetchSubjects = []tuple.Subject{
	{Type: "user", ID: "ann"}, {Type: "user", ID: "bob"}, {Type: "user", ID: "cat"}, {Type: "user", ID: "nobody"},
	{Type: "team", ID: "eng", Relation: "member"},
}

// After a prefetch, every filter it read answers what the store holds for
// it at that revision, expired and caveated relationships included, at an
// old revision as at the head; and it read a hop at a time.
func TestPrefetchHoldsWhatTheStoreDoes(t *testing.T) {
	e, r1, r2 := prefetchWorld(t)
	ctx := context.Background()
	for _, rev := range []datastore.Revision{r1, r2} {
		for _, sub := range prefetchSubjects {
			b := &batching{Reader: e.ds.At(rev)}
			ev := New(e.schema, b, Options{Now: prefetchNow})
			ev.prefetch(ctx, docs(40), "view", sub, "")
			if len(b.asked) == 0 || b.queries != 0 {
				t.Fatalf("at %d for %s: the prefetch asked for %d filters, with %d single queries", rev, sub, len(b.asked), b.queries)
			}
			// docs, then their folders, then the folders' parents, teams and
			// so on: never more hops than the world is deep.
			if b.batches > 5 {
				t.Errorf("at %d for %s: the prefetch took %d round trips", rev, sub, b.batches)
			}
			held := 0
			for _, f := range b.asked {
				got, ok := ev.cache.get(f)
				if !ok {
					t.Fatalf("at %d for %s: %v was read but isn't held", rev, sub, f)
				}
				var want []tuple.Relationship
				for r, err := range e.ds.At(rev).Query(ctx, f, datastore.Page{}) {
					if err != nil {
						t.Fatal(err)
					}
					want = append(want, r)
				}
				if !slices.EqualFunc(got, want, func(a, b tuple.Relationship) bool { return a.Full() == b.Full() }) {
					t.Errorf("at %d for %s: %v holds %v, the store %v", rev, sub, f, got, want)
				}
				held += len(got)
			}
			if held != ev.cache.held || held == 0 {
				t.Errorf("at %d for %s: the cache counts %d relationships, its filters hold %d", rev, sub, ev.cache.held, held)
			}
		}
	}
}

// A lookup that prefetches answers as one that doesn't, page by page, also
// when the prefetch stops early, and leaves the evaluator with the same
// expirations and caveats noted, since its checks read the same filters
// through the expiry; the cache is empty again after it.
func TestLookupWithPrefetchAgrees(t *testing.T) {
	e, r1, r2 := prefetchWorld(t)
	ctx := context.Background()
	for _, rev := range []datastore.Revision{r1, r2} {
		for _, sub := range prefetchSubjects {
			for _, context := range []map[string]any{nil, {"user_ip": "10.1.2.3"}, {"user_ip": "192.168.1.1"}} {
				for _, limit := range []int{1, 3, 1000} {
					for _, typ := range []string{"doc", "folder"} {
						opts := Options{Now: prefetchNow, Context: context}
						plain := New(e.schema, e.ds.At(rev), opts)
						b := &batching{Reader: e.ds.At(rev)}
						pre := New(e.schema, b, opts)
						// Half the time the cache may hold one relationship,
						// so the prefetch stops after its first hop and the
						// checks read the rest from the store.
						if limit == 3 {
							pre.cache.limit = 1
						}
						want, werr := pages(func(after string) ([]string, string, error) {
							return plain.LookupResources(ctx, typ, "view", sub, after, limit)
						})
						got, gerr := pages(func(after string) ([]string, string, error) {
							return pre.LookupResources(ctx, typ, "view", sub, after, limit)
						})
						what := fmt.Sprintf("at %d, %s#view for %s, context %v, limit %d", rev, typ, sub, context, limit)
						if fmt.Sprint(werr) != fmt.Sprint(gerr) || !slices.Equal(got, want) {
							t.Errorf("%s: got %v, %v; want %v, %v", what, got, gerr, want, werr)
						}
						if pre.Until() != plain.Until() || pre.TouchedCaveat() != plain.TouchedCaveat() {
							t.Errorf("%s: noted %v and caveat %v, want %v and %v", what, pre.Until(), pre.TouchedCaveat(), plain.Until(), plain.TouchedCaveat())
						}
						if b.batches == 0 {
							t.Errorf("%s: nothing was read in batches", what)
						}
						if len(pre.cache.rows) != 0 || pre.cache.held != 0 {
							t.Errorf("%s: the cache still holds %d filters after the lookup", what, len(pre.cache.rows))
						}
					}
				}
			}
		}
	}
}

// A page of a lookup reads its candidates' relationships a hop at a time,
// not a check at a time; a store that can't batch isn't prefetched for.
func TestLookupPrefetchRoundTrips(t *testing.T) {
	e, _, r2 := prefetchWorld(t)
	ctx := context.Background()
	ann := tuple.Subject{Type: "user", ID: "ann"}
	run := func(prefetch bool) (*batching, []string) {
		b := &batching{Reader: e.ds.At(r2)}
		ev := New(e.schema, b, Options{Now: prefetchNow})
		ev.cache.batches = prefetch
		ids, _, err := ev.LookupResources(ctx, "doc", "view", ann, "", 1000)
		if err != nil {
			t.Fatal(err)
		}
		return b, ids
	}
	with, got := run(true)
	without, want := run(false)
	if !slices.Equal(got, want) || len(got) == 0 {
		t.Fatalf("with the prefetch got %v, without %v", got, want)
	}
	reach := &batching{Reader: e.ds.At(r2)}
	if err := New(e.schema, reach, Options{Now: prefetchNow}).Reach(ctx, ann, func(tuple.Object, string) {}); err != nil {
		t.Fatal(err)
	}
	walk := reach.queries + reach.batches
	checks := with.queries + with.batches - walk
	unbatched := without.queries + without.batches - walk
	t.Logf("the walk took %d round trips; the checks %d with the prefetch, %d without", walk, checks, unbatched)
	if checks > 5 || unbatched < 10*checks {
		t.Errorf("the checks took %d round trips with the prefetch and %d without", checks, unbatched)
	}

	// Without context every check for cat is conditional, so a page reads
	// chunk after chunk of candidates: each one is prefetched.
	cat := tuple.Subject{Type: "user", ID: "cat"}
	paged := func(prefetch bool) int {
		b := &batching{Reader: e.ds.At(r2)}
		ev := New(e.schema, b, Options{Now: prefetchNow})
		ev.cache.batches = prefetch
		if _, err := pages(func(after string) ([]string, string, error) {
			return ev.LookupResources(ctx, "doc", "view", cat, after, 3)
		}); err != nil {
			t.Fatal(err)
		}
		return b.queries + b.batches
	}
	if with, without := paged(true), paged(false); 2*with > without {
		t.Errorf("pages of three for cat took %d round trips with the prefetch and %d without", with, without)
	}
}

// A walk back from a subject reads a level at a time: through a store that
// batches, it finds what it finds through one that doesn't, in a round trip
// per level rather than one per node.
func TestReachReadsALevelAtATime(t *testing.T) {
	e := newEnv(t, prefetchSchema, "team:t#member@user:u")
	var rels []string
	for i := range 30 {
		f := fmt.Sprintf("folder:f%02d", i)
		rels = append(rels, f+"#viewer@team:t#member")
		for j := range 5 {
			rels = append(rels, fmt.Sprintf("doc:d%02d_%d#parent@%s", i, j, f))
		}
	}
	e.write(datastore.Touch, rels...)
	ctx, u := context.Background(), tuple.Subject{Type: "user", ID: "u"}
	walk := func(r datastore.Reader) map[string]bool {
		found := map[string]bool{}
		if err := New(e.schema, r, Options{Now: prefetchNow}).Reach(ctx, u, func(o tuple.Object, rel string) { found[o.String()+"#"+rel] = true }); err != nil {
			t.Fatal(err)
		}
		return found
	}
	b := &batching{Reader: e.ds.At(e.head())}
	got, want := walk(b), walk(e.ds.At(e.head()))
	if !maps.Equal(got, want) || !got["doc:d29_4#view"] {
		t.Fatalf("through a batching store the walk found %d nodes, through a plain one %d", len(got), len(want))
	}
	trips, filters := b.batches+b.queries, len(b.asked)+b.queries
	t.Logf("%d nodes, %d filters, %d round trips", len(got), filters, trips)
	if filters < 30 || trips > 6 {
		t.Errorf("the walk read %d filters in %d round trips", filters, trips)
	}
}
