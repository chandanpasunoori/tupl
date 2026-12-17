package eval

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/datastore/memory"
	"github.com/chandanpasunoori/tupl/internal/randgen"
	"github.com/chandanpasunoori/tupl/internal/refeval"
	"github.com/chandanpasunoori/tupl/tuple"
)

// pages collects every page of a lookup, two ids at a time, so cursors are
// exercised.
func pages(fetch func(after string) ([]string, string, error)) ([]string, error) {
	var all []string
	after := ""
	for range 10_000 {
		ids, next, err := fetch(after)
		if err != nil {
			return nil, err
		}
		all = append(all, ids...)
		if next == "" {
			return all, nil
		}
		after = next
	}
	panic("lookup paging doesn't end")
}

// TestLookupsMatchReference compares LookupResources, LookupSubjects and
// EveryoneElse with the reference evaluator on random cases.
func TestLookupsMatchReference(t *testing.T) {
	ctx := context.Background()
	cases := max(*propCases/2, 1)
	undefined := 0
	for i := range cases {
		seed := *propSeed + uint64(i)
		r := rand.New(rand.NewPCG(seed, seed))
		c := randgen.New(r)
		ds := memory.New()
		all := append(append([]tuple.Relationship{}, c.Rels...), c.Stray...)
		var ups []datastore.Update
		for _, rel := range all {
			ups = append(ups, datastore.Update{Op: datastore.Touch, Rel: rel})
		}
		rev, err := ds.Write(ctx, datastore.WriteRequest{Updates: ups})
		if err != nil {
			t.Fatal(err)
		}
		ev := New(c.Schema, ds.At(rev), Options{MaxDepth: 1000, MaxWork: 10_000_000})
		// A store that batches, so the lookups prefetch.
		evb := New(c.Schema, &batching{Reader: ds.At(rev)}, Options{MaxDepth: 1000, MaxWork: 10_000_000})
		fail := func(format string, args ...any) {
			t.Helper()
			args = append([]any{seed, seed}, args...)
			t.Fatalf("seed %d (rerun: go test ./eval -run TestLookupsMatchReference -seed=%d -cases=1): "+format, args...)
		}

		// LookupResources: every type and member, for a sample of subjects.
		for _, sub := range c.Subjects(r, 6) {
			model := refeval.Solve(c.Schema, all, sub, c.Objects()...)
			for _, d := range c.Schema.File.Definitions {
				for _, m := range d.Members {
					var want []string
					undef := false
					for _, o := range c.Objects() {
						if o.Type != d.Name {
							continue
						}
						switch model[refeval.Node{Object: o, Rel: m.Name}] {
						case refeval.True:
							want = append(want, o.ID)
						case refeval.Undefined:
							undef = true
						}
					}
					slices.Sort(want)
					for _, l := range []struct {
						ev    *Evaluator
						limit int
					}{{ev, 2}, {evb, 3}} {
						got, err := pages(func(after string) ([]string, string, error) {
							return l.ev.LookupResources(ctx, d.Name, m.Name, sub, after, l.limit)
						})
						if undef {
							if !errors.Is(err, ErrCycle) {
								fail("LookupResources(%s, %s, %s), limit %d: got %v, %v; want ErrCycle", sub, m.Name, d.Name, l.limit, got, err)
							}
							continue
						}
						if err != nil || !slices.Equal(got, want) {
							fail("LookupResources(%s, %s, %s), limit %d: got %v, %v; want %v", sub, m.Name, d.Name, l.limit, got, err, want)
						}
					}
					if undef {
						undefined++
					}
				}
			}
		}

		// LookupSubjects and EveryoneElse: a sample of resources, every
		// subject type.
		mentioned := map[string]map[string]bool{}
		mention := func(typ, id string) {
			if id == tuple.Wildcard {
				return
			}
			if mentioned[typ] == nil {
				mentioned[typ] = map[string]bool{}
			}
			mentioned[typ][id] = true
		}
		for _, rel := range all {
			mention(rel.Resource.Type, rel.Resource.ID)
			mention(rel.Subject.Type, rel.Subject.ID)
		}
		models := map[tuple.Subject]map[refeval.Node]refeval.Value{}
		model := func(s tuple.Subject) map[refeval.Node]refeval.Value {
			if models[s] == nil {
				models[s] = refeval.Solve(c.Schema, all, s, c.Objects()...)
			}
			return models[s]
		}
		objects := c.Objects()
		for range 6 {
			o := objects[r.IntN(len(objects))]
			for _, m := range c.Schema.Definition(o.Type).Members {
				for _, d := range c.Schema.File.Definitions {
					node := refeval.Node{Object: o, Rel: m.Name}
					var want []string
					undef := false
					for id := range mentioned[d.Name] {
						switch model(tuple.Subject{Type: d.Name, ID: id})[node] {
						case refeval.True:
							want = append(want, id)
						case refeval.Undefined:
							undef = true
						}
					}
					slices.Sort(want)
					for _, l := range []struct {
						ev    *Evaluator
						limit int
					}{{ev, 2}, {evb, 3}} {
						got, err := pages(func(after string) ([]string, string, error) {
							return l.ev.LookupSubjects(ctx, o, m.Name, d.Name, after, l.limit)
						})
						if undef {
							if !errors.Is(err, ErrCycle) {
								fail("LookupSubjects(%s#%s, %s), limit %d: got %v, %v; want ErrCycle", o, m.Name, d.Name, l.limit, got, err)
							}
						} else if err != nil || !slices.Equal(got, want) {
							fail("LookupSubjects(%s#%s, %s), limit %d: got %v, %v; want %v", o, m.Name, d.Name, l.limit, got, err, want)
						}
					}
					if undef {
						undefined++
					}
					fresh := model(tuple.Subject{Type: d.Name, ID: "never-mentioned"})[node]
					everyone, err := ev.EveryoneElse(ctx, o, m.Name, d.Name)
					switch fresh {
					case refeval.Undefined:
						if !errors.Is(err, ErrCycle) {
							fail("EveryoneElse(%s#%s, %s): got %v, %v; want ErrCycle", o, m.Name, d.Name, everyone, err)
						}
					default:
						if err != nil || everyone != (fresh == refeval.True) {
							fail("EveryoneElse(%s#%s, %s): got %v, %v; want %v", o, m.Name, d.Name, everyone, err, fresh == refeval.True)
						}
					}
				}
			}
		}
	}
	t.Logf("%d cases; %d lookups were undefined", cases, undefined)
}

func TestLookupResourcesSubjectSet(t *testing.T) {
	e := newEnv(t, sampleSchema, "team:all#member@team:eng#member", "document:d#viewer@team:all#member")
	ev := e.evaluator()
	ctx := context.Background()
	got, _, err := ev.LookupResources(ctx, "team", "member", tuple.Subject{Type: "team", ID: "eng", Relation: "member"}, "", 10)
	if err != nil || !slices.Equal(got, []string{"all", "eng"}) {
		t.Fatalf("got %v, %v; want all (stored) and eng (the subject set itself)", got, err)
	}
	if _, _, err := ev.LookupResources(ctx, "team", "member", tuple.Subject{Type: "user", ID: "a"}, "", 0); !errors.Is(err, datastore.ErrInvalid) {
		t.Fatalf("limit 0: %v", err)
	}
	if _, _, err := ev.LookupResources(ctx, "nope", "member", tuple.Subject{Type: "user", ID: "a"}, "", 1); !errors.Is(err, datastore.ErrInvalid) {
		t.Fatalf("unknown type: %v", err)
	}
	if _, err := ev.EveryoneElse(ctx, tuple.Object{Type: "folder", ID: "f"}, "view", "nope"); !errors.Is(err, datastore.ErrInvalid) {
		t.Fatalf("unknown subject type: %v", err)
	}
}

func TestEveryoneElseWithWildcard(t *testing.T) {
	e := newEnv(t, sampleSchema, "folder:pub#viewer@user:*", "folder:priv#viewer@user:alice")
	ev := e.evaluator()
	ctx := context.Background()
	for _, c := range []struct {
		folder string
		want   bool
	}{{"pub", true}, {"priv", false}} {
		got, err := ev.EveryoneElse(ctx, tuple.Object{Type: "folder", ID: c.folder}, "view", "user")
		if err != nil || got != c.want {
			t.Fatalf("%s: %v %v", c.folder, got, err)
		}
	}
	ids, _, err := ev.LookupSubjects(ctx, tuple.Object{Type: "folder", ID: "pub"}, "view", "user", "", 10)
	if err != nil || !slices.Equal(ids, []string{"alice"}) {
		t.Fatalf("known subjects with a wildcard: %v %v", ids, err)
	}
}
