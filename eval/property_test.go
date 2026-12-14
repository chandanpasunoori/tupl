package eval

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/chandanpasunoori/zbar/datastore"
	"github.com/chandanpasunoori/zbar/datastore/memory"
	"github.com/chandanpasunoori/zbar/datastore/mongo"
	"github.com/chandanpasunoori/zbar/datastore/postgres"
	"github.com/chandanpasunoori/zbar/datastore/redis"
	"github.com/chandanpasunoori/zbar/datastore/sqlite"
	"github.com/chandanpasunoori/zbar/internal/randgen"
	"github.com/chandanpasunoori/zbar/internal/refeval"
	"github.com/chandanpasunoori/zbar/tuple"
)

var (
	propSeed  = flag.Uint64("seed", 1, "seed of the first property test case")
	propCases = flag.Int("cases", 300, "number of property test cases")
)

// TestMatchesReference compares Check, BulkCheck and Explain with the naive
// reference evaluator on random schemas and relationships, including
// relationships the schema doesn't allow. Case i uses seed -seed+i.
func TestMatchesReference(t *testing.T) {
	matchReference(t, *propCases, func(*testing.T) datastore.Datastore { return memory.New() })
}

// TestMatchesReferenceSQLite runs a sample of the same cases on SQLite, so
// the evaluator's queries are checked against SQL too.
func TestMatchesReferenceSQLite(t *testing.T) {
	matchReference(t, max(*propCases/10, 1), func(t *testing.T) datastore.Datastore {
		s, err := sqlite.Open(filepath.Join(t.TempDir(), "p.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	})
}

// TestMatchesReferencePostgres runs a sample on PostgreSQL when
// ZBAR_TEST_POSTGRES names a test server.
func TestMatchesReferencePostgres(t *testing.T) {
	dsn := os.Getenv("ZBAR_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("ZBAR_TEST_POSTGRES is not set")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.Close() }()
	if err := admin.Ping(); err != nil {
		t.Fatalf("ZBAR_TEST_POSTGRES is set but the server doesn't answer: %v", err)
	}
	matchReference(t, max(*propCases/10, 1), func(t *testing.T) datastore.Datastore {
		name := fmt.Sprintf("zbar_p_%d", rand.Uint64())
		if _, err := admin.Exec("CREATE SCHEMA " + name); err != nil {
			t.Fatal(err)
		}
		s, err := postgres.Open(context.Background(), dsn+" search_path="+name)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = s.Close()
			_, _ = admin.Exec("DROP SCHEMA " + name + " CASCADE")
		})
		return s
	})
}

// TestMatchesReferenceMongo runs a sample on MongoDB when ZBAR_TEST_MONGO
// names a test server.
func TestMatchesReferenceMongo(t *testing.T) {
	uri := os.Getenv("ZBAR_TEST_MONGO")
	if uri == "" {
		t.Skip("ZBAR_TEST_MONGO is not set")
	}
	matchReference(t, max(*propCases/20, 1), func(t *testing.T) datastore.Datastore {
		name := fmt.Sprintf("zbar_p_%d", rand.Uint64())
		s, err := mongo.Open(context.Background(), uri, mongo.WithDatabase(name))
		if err != nil {
			t.Fatalf("ZBAR_TEST_MONGO is set but Open failed: %v", err)
		}
		t.Cleanup(func() {
			_ = s.Drop(context.Background())
			_ = s.Close()
		})
		return s
	})
}

// TestMatchesReferenceRedis runs a sample on Redis when ZBAR_TEST_REDIS
// names a test server.
func TestMatchesReferenceRedis(t *testing.T) {
	url := os.Getenv("ZBAR_TEST_REDIS")
	if url == "" {
		t.Skip("ZBAR_TEST_REDIS is not set")
	}
	matchReference(t, max(*propCases/10, 1), func(t *testing.T) datastore.Datastore {
		s, err := redis.Open(context.Background(), url, redis.WithPrefix(fmt.Sprintf("p_%d", rand.Uint64())))
		if err != nil {
			t.Fatalf("ZBAR_TEST_REDIS is set but Open failed: %v", err)
		}
		t.Cleanup(func() {
			_ = s.Drop(context.Background())
			_ = s.Close()
		})
		return s
	})
}

func matchReference(t *testing.T, cases int, open func(*testing.T) datastore.Datastore) {
	ctx := context.Background()
	solverCases, undefined, checks, reached, lookups := 0, 0, 0, 0, 0
	var walkHits, walkEvictions int64
	for i := range cases {
		seed := *propSeed + uint64(i)
		r := rand.New(rand.NewPCG(seed, seed))
		c := randgen.New(r)
		ds := open(t)
		all := append(append([]tuple.Relationship{}, c.Rels...), c.Stray...)
		var ups []datastore.Update
		for _, rel := range all {
			ups = append(ups, datastore.Update{Op: datastore.Touch, Rel: rel})
		}
		rev, err := ds.Write(ctx, datastore.WriteRequest{Updates: ups})
		if err != nil {
			t.Fatal(err)
		}
		reader := ds.At(rev)
		opts := Options{MaxDepth: 1000, MaxWork: 10_000_000}
		// Paged lookups go through a small walk cache, one per store, so
		// that walks are kept between pages and dropped partway.
		paged := opts
		paged.Walks = NewWalkCache(2 << 10)
		shared := New(c.Schema, reader, opts)
		fail := func(req Request, got Result, gotErr error, want refeval.Value) {
			var rels []string
			for _, rel := range c.Rels {
				rels = append(rels, rel.String())
			}
			var stray []string
			for _, rel := range c.Stray {
				stray = append(stray, rel.String())
			}
			t.Fatalf("seed %d: rerun with go test ./eval -run TestMatchesReference -seed=%d -cases=1\n%s\nrelationships:\n  %s\nstray:\n  %s\ncheck %s: got %v (error %v), reference %v",
				seed, seed, c.Text, strings.Join(rels, "\n  "), strings.Join(stray, "\n  "), req, got, gotErr, want)
		}
		subjects := c.Subjects(r, 12)
		var reqs []Request
		var wants []refeval.Value
		models := make([]map[refeval.Node]refeval.Value, len(subjects))
		for si, sub := range subjects {
			model := refeval.Solve(c.Schema, all, sub, c.Objects()...)
			models[si] = model
			for _, obj := range c.Objects() {
				for _, m := range c.Schema.Definition(obj.Type).Members {
					reqs = append(reqs, Request{Resource: obj, Permission: m.Name, Subject: sub})
					wants = append(wants, model[refeval.Node{Object: obj, Rel: m.Name}])
				}
			}
		}
		for j, out := range shared.BulkCheck(ctx, reqs) {
			checkAgainst(reqs[j], out.Result, out.Err, wants[j], fail)
			if wants[j] == refeval.Undefined {
				undefined++
			}
		}
		checks += len(reqs)
		// Walking back from a subject finds everything it has, or may have.
		for si, sub := range subjects {
			found := map[refeval.Node]bool{}
			if err := New(c.Schema, reader, opts).Reach(ctx, sub, func(o tuple.Object, rel string) {
				found[refeval.Node{Object: o, Rel: rel}] = true
			}); err != nil {
				t.Fatalf("seed %d: reach from %s: %v", seed, sub, err)
			}
			for n, v := range models[si] {
				if v != refeval.False && !found[n] {
					t.Fatalf("seed %d: rerun with go test ./eval -run TestMatchesReference -seed=%d -cases=1\n%s\nreach from %s missed %s#%s, which is %v",
						seed, seed, c.Text, sub, n.Object, n.Rel, v)
				}
			}
			reached += len(found)
			// Lookups give exactly the allowed objects, whole or in pages,
			// and fail when one they meet is undefined.
			for _, d := range c.Schema.File.Definitions {
				for _, m := range d.Members {
					var want []string
					undef := false
					for n, v := range models[si] {
						if n.Object.Type != d.Name || n.Rel != m.Name {
							continue
						}
						switch v {
						case refeval.True:
							want = append(want, n.Object.ID)
						case refeval.Undefined:
							undef = true
						}
					}
					slices.Sort(want)
					var got []string
					after, pages := "", 0
					var err error
					for {
						var ids []string
						ids, after, err = New(c.Schema, reader, paged).LookupResources(ctx, d.Name, m.Name, sub, after, 2)
						got = append(got, ids...)
						pages++
						if err != nil || after == "" {
							break
						}
					}
					whole, _, wholeErr := New(c.Schema, reader, opts).LookupResources(ctx, d.Name, m.Name, sub, "", 1_000_000)
					switch {
					case errors.Is(wholeErr, datastore.ErrInvalid):
						// A subject the permission can't have: both ways refuse it.
						if !errors.Is(err, datastore.ErrInvalid) {
							t.Fatalf("seed %d: lookup %s#%s for %s: whole refused (%v), pages gave %v", seed, d.Name, m.Name, sub, wholeErr, err)
						}
					case undef:
						if !errors.Is(wholeErr, ErrCycle) {
							t.Fatalf("seed %d: lookup %s#%s for %s meets an undefined object but gave %v, %v", seed, d.Name, m.Name, sub, whole, wholeErr)
						}
					case wholeErr != nil || err != nil || !slices.Equal(whole, want) || !slices.Equal(got, want):
						t.Fatalf("seed %d: rerun with go test ./eval -run TestMatchesReference -args -seed=%d -cases=1\n%s\nlookup %s#%s for %s: whole %v (%v), in pages of 2 %v (%v), reference %v",
							seed, seed, c.Text, d.Name, m.Name, sub, whole, wholeErr, got, err, want)
					}
					lookups++
				}
			}
		}
		walkHits += paged.Walks.Stats().Hits
		walkEvictions += paged.Walks.Stats().Evictions
		if shared.Stats().Solved > 0 {
			solverCases++
		}
		// A fresh evaluator per request, with Explain, on a sample.
		for range 40 {
			j := r.IntN(len(reqs))
			fresh := New(c.Schema, reader, opts)
			got, exp, err := fresh.Explain(ctx, reqs[j])
			checkAgainst(reqs[j], got, err, wants[j], fail)
			if err == nil {
				if msg := validProof(exp, got == Allowed, all, c); msg != "" {
					t.Fatalf("seed %d: explanation of %s: %s\n%s", seed, reqs[j], msg, exp)
				}
			}
		}
	}
	t.Logf("%d cases, %d checks; the fixpoint solver ran in %d cases; %d checks were undefined; reach found %d nodes; %d lookups; the walk cache hit %d times and evicted %d", cases, checks, solverCases, undefined, reached, lookups, walkHits, walkEvictions)
	if cases >= 20 && (walkHits == 0 || walkEvictions == 0) {
		t.Fatalf("the walk cache was never used, or never full: %d hits, %d evictions", walkHits, walkEvictions)
	}
	if cases >= 20 && (solverCases == 0 || undefined == 0) {
		t.Fatalf("the generator never reached the fixpoint solver or an undefined answer")
	}
}

func checkAgainst(req Request, got Result, err error, want refeval.Value, fail func(Request, Result, error, refeval.Value)) {
	switch want {
	case refeval.Undefined:
		if !errors.Is(err, ErrCycle) || got != Denied {
			fail(req, got, err, want)
		}
	case refeval.True:
		if err != nil || got != Allowed {
			fail(req, got, err, want)
		}
	default:
		if err != nil || got != Denied {
			fail(req, got, err, want)
		}
	}
}

// validProof checks that an explanation agrees with the result, and that
// every relationship an allowed explanation relies on is stored and allowed
// by the schema.
func validProof(e *Explanation, allowed bool, rels []tuple.Relationship, c *randgen.Case) string {
	if e == nil {
		return "no explanation"
	}
	if e.Allowed != allowed {
		return fmt.Sprintf("root says allowed=%v, result %v", e.Allowed, allowed)
	}
	if !allowed || e.Kind == KindFixpoint {
		return ""
	}
	stored := map[string]bool{}
	for _, r := range rels {
		stored[r.String()] = true
	}
	var walk func(n *Explanation) string
	walk = func(n *Explanation) string {
		if !n.Allowed {
			if n.Kind == KindRelation || n.Kind == KindPermission || n.Kind == KindTuple {
				return ""
			}
		}
		if n.Kind == KindTuple || n.Kind == KindWildcard {
			if !stored[n.Tuple] {
				return "relies on " + n.Tuple + ", which isn't stored"
			}
			r := tuple.MustParse(n.Tuple)
			if m := c.Schema.Member(r.Resource.Type, r.Relation); m == nil || !m.Allows(r.Subject) {
				return "relies on " + n.Tuple + ", which the schema doesn't allow"
			}
		}
		for _, ch := range n.Children {
			if msg := walk(ch); msg != "" {
				return msg
			}
		}
		return ""
	}
	return walk(e)
}
