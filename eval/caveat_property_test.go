package eval

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	_ "github.com/chandanpasunoori/tupl/caveat"
	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/datastore/memory"
	"github.com/chandanpasunoori/tupl/datastore/sqlite"
	"github.com/chandanpasunoori/tupl/internal/randgen"
	"github.com/chandanpasunoori/tupl/internal/refeval"
	"github.com/chandanpasunoori/tupl/schema"
	"github.com/chandanpasunoori/tupl/tuple"
)

// propCaveat holds for v = 1, fails for v = 2, errors for v = 0 (a division
// by zero), and is undecided without v.
const propCaveat = "caveat k(v int) { 10 / v > 5 }\n"

var propContexts = []string{`{"v":1}`, `{"v":2}`, `{"v":0}`, ""}

// caveatCase is a random case with caveats: each relation lists, for each
// subject it allows, the plain form, the form "with k", or both; each
// allowed relationship takes a form its relation lists, and a caveat with a
// context that makes it hold, fail, error or stay undecided; and some are
// stored under k where the relation lists only the plain form, which grants
// nothing.
type caveatCase struct {
	text    string
	schema  *schema.Schema
	rels    []tuple.Relationship
	objects []tuple.Object
	r       *randgen.Case
}

func withCaveats(r *rand.Rand, c *randgen.Case) (*caveatCase, error) {
	lines := strings.Split(c.Text, "\n")
	for i, l := range lines {
		rest, ok := strings.CutPrefix(l, "\trelation ")
		if !ok {
			continue
		}
		name, list, _ := strings.Cut(rest, ": ")
		var refs []string
		for _, ref := range strings.Split(list, " | ") {
			switch r.IntN(3) {
			case 0:
				refs = append(refs, ref)
			case 1:
				refs = append(refs, ref+" with k")
			default:
				refs = append(refs, ref, ref+" with k")
			}
		}
		lines[i] = "\trelation " + name + ": " + strings.Join(refs, " | ")
	}
	text := propCaveat + strings.Join(lines, "\n")
	s, err := schema.Load(text)
	if err != nil {
		return nil, err
	}
	out := &caveatCase{text: text, schema: s, objects: c.Objects(), r: c}
	cav := func() tuple.Caveat { return tuple.Caveat{Name: "k", Context: propContexts[r.IntN(len(propContexts))]} }
	for _, rel := range c.Rels {
		m := s.Member(rel.Resource.Type, rel.Relation)
		plain, under := m.AllowsRelationship(rel.Subject, false, ""), m.AllowsRelationship(rel.Subject, false, "k")
		switch {
		case under && (!plain || r.IntN(2) == 0):
			rel.Caveat = cav()
		case plain && !under && r.IntN(5) == 0:
			rel.Caveat = cav() // a form the relation doesn't list
		}
		out.rels = append(out.rels, rel)
	}
	out.rels = append(out.rels, c.Stray...)
	return out, nil
}

// world is what is stored as the two-valued reference sees it: what a
// relation doesn't list in its form left out, caveats that hold kept, those
// that fail dropped, and those undecided or failing kept when open and
// dropped otherwise. reqV is the request's v, "" for none.
func (c *caveatCase) world(open bool, reqV string) []tuple.Relationship {
	var out []tuple.Relationship
	for _, r := range c.rels {
		m := c.schema.Member(r.Resource.Type, r.Relation)
		if m != nil && m.Allows(r.Subject) && !m.AllowsRelationship(r.Subject, false, r.Caveat.Name) {
			continue
		}
		if r.Caveat.Name != "" {
			v := r.Caveat.Context
			if v == "" && reqV != "" {
				v = `{"v":` + reqV + `}`
			}
			switch {
			case v == `{"v":1}`:
			case v == `{"v":2}`:
				continue
			case !open:
				continue
			}
			r.Caveat = tuple.Caveat{}
		}
		out = append(out, r)
	}
	return out
}

func (c *caveatCase) hasExclusion() bool { return strings.Contains(c.text, " - ") }

func (c *caveatCase) errs() bool {
	return slices.ContainsFunc(c.rels, func(r tuple.Relationship) bool { return r.Caveat.Context == `{"v":0}` })
}

// store writes c's relationships to ds and returns a reader of them.
func (c *caveatCase) store(t *testing.T, ds datastore.Datastore) datastore.Reader {
	t.Helper()
	var ups []datastore.Update
	for _, r := range c.rels {
		ups = append(ups, datastore.Update{Op: datastore.Touch, Rel: r})
	}
	rev, err := ds.Write(context.Background(), datastore.WriteRequest{Updates: ups})
	if err != nil {
		t.Fatal(err)
	}
	return ds.At(rev)
}

// decideAll answers every request at r with one evaluator, and returns a
// line for each, what a store must answer alike, and how many needed the
// solver.
func decideAll(c *caveatCase, r datastore.Reader, reqs []Request) ([]Decision, []error, []string, int) {
	ev := New(c.schema, r, Options{MaxDepth: 1000, MaxWork: 10_000_000})
	ds2, errs, lines := make([]Decision, len(reqs)), make([]error, len(reqs)), make([]string, len(reqs))
	for i, req := range reqs {
		ds2[i], errs[i] = ev.Decide(context.Background(), req)
		lines[i] = fmt.Sprintf("%s ctx %v: %v %v %v", req, req.Context, ds2[i].Result, ds2[i].Missing, errs[i])
	}
	return ds2, errs, lines, ev.Stats().Solved
}

// TestCaveatsMatchReference checks three-valued answers against the
// two-valued reference in two worlds: one where every caveat that is
// undecided or fails holds, and one where none does. An allowed answer must
// be allowed in both, a denied one denied in both; a conditional one names
// v, and where the schema has no exclusion, so that strong Kleene logic is
// exact, the worlds must disagree. A caveat that fails is unknown, as an
// undecided one is, and an answer that rests on it is an error; so each
// answer is the same with one evaluator for all requests or one for each,
// and in SQLite as in memory, errors included.
func TestCaveatsMatchReference(t *testing.T) {
	// A third of the cases: each asks every request twice over, and alone.
	cases := max(*propCases/3, 1)
	stats := map[string]int{}
	for i := range cases {
		seed := *propSeed + uint64(i)
		r := rand.New(rand.NewPCG(seed, seed^0xca7ea7))
		c, err := withCaveats(r, randgen.New(r))
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		subjects := c.r.Subjects(r, 8)
		for _, reqV := range []string{"", "1"} {
			var reqCtx map[string]any
			if reqV != "" {
				reqCtx = map[string]any{"v": 1}
			}
			var reqs []Request
			for _, sub := range subjects {
				for _, obj := range c.objects {
					for _, m := range c.schema.Definition(obj.Type).Members {
						reqs = append(reqs, Request{Resource: obj, Permission: m.Name, Subject: sub, Context: reqCtx})
					}
				}
			}
			mem := c.store(t, memory.New())
			got, errs, lines, _ := decideAll(c, mem, reqs)
			fail := func(i int, msg string) {
				var rels []string
				for _, rel := range c.rels {
					rels = append(rels, rel.Full())
				}
				t.Fatalf("seed %d: rerun with go test ./eval -run TestCaveatsMatchReference -seed=%d -cases=1\n%s\nrelationships:\n  %s\n%s: %s",
					seed, seed, c.text, strings.Join(rels, "\n  "), lines[i], msg)
			}
			// One evaluator for each request: the same answers, errors
			// aside. Where both fail, which failure each meets may differ;
			// and where one answers and the other fails, the one that fails
			// went through the solver: it works in two values, so it fails
			// on an unknown in a cycle through an exclusion that the memo
			// spared the other. The answer it gave is checked below.
			for i, req := range reqs {
				_, e1, l1, solved := decideAll(c, mem, []Request{req})
				switch {
				case e1[0] == nil && errs[i] == nil && l1[0] != lines[i]:
					fail(i, "alone: "+l1[0])
				case e1[0] != nil && errs[i] == nil && solved == 0:
					fail(i, "alone, without the solver: "+l1[0])
				case e1[0] == nil && errs[i] != nil:
					stats["fails with others only"]++
				}
			}
			tWorld, fWorld := c.world(true, reqV), c.world(false, reqV)
			models := map[tuple.Subject][2]map[refeval.Node]refeval.Value{}
			for _, sub := range subjects {
				models[sub] = [2]map[refeval.Node]refeval.Value{
					refeval.Solve(c.schema, tWorld, sub, c.objects...), refeval.Solve(c.schema, fWorld, sub, c.objects...)}
			}
			for i, req := range reqs {
				ms := models[req.Subject]
				n := refeval.Node{Object: req.Resource, Rel: req.Permission}
				wt, wf := ms[0][n], ms[1][n]
				d, err := got[i], errs[i]
				if wt == refeval.Undefined || wf == refeval.Undefined {
					stats["undefined"]++
					continue
				}
				switch {
				case err != nil && strings.Contains(err.Error(), "division by zero"):
					if !c.errs() {
						fail(i, "a caveat error, with no caveat that fails")
					}
					stats["error"]++
				case errors.Is(err, errConditionalCycle):
					stats["conditional cycle"]++
				case err != nil:
					fail(i, fmt.Sprintf("an error, where the reference has %v and %v", wt, wf))
				case d.Result == Allowed:
					if wt != refeval.True || wf != refeval.True || len(d.Missing) != 0 {
						fail(i, fmt.Sprintf("allowed, but the reference has %v and %v", wt, wf))
					}
					stats["allowed"]++
				case d.Result == Denied:
					if wt != refeval.False || wf != refeval.False || len(d.Missing) != 0 {
						fail(i, fmt.Sprintf("denied, but the reference has %v and %v", wt, wf))
					}
					stats["denied"]++
				default:
					if !slices.Equal(d.Missing, []string{"v"}) {
						fail(i, "conditional, but not on v")
					}
					if !c.hasExclusion() && (wt != refeval.True || wf != refeval.False) {
						fail(i, fmt.Sprintf("conditional, but the reference has %v and %v, and there is no exclusion", wt, wf))
					}
					stats["conditional"]++
				}
			}
			// SQLite, for a sample: the same answers, errors included.
			if i%10 == 0 {
				st, err := sqlite.Open(filepath.Join(t.TempDir(), "c.db"))
				if err != nil {
					t.Fatal(err)
				}
				_, _, sl, _ := decideAll(c, c.store(t, st), reqs)
				_ = st.Close()
				for j := range lines {
					if sl[j] != lines[j] {
						fail(j, "SQLite: "+sl[j])
					}
				}
				stats["sqlite"]++
			}
		}
	}
	t.Logf("%v", stats)
	for _, k := range []string{"allowed", "denied", "conditional", "error", "sqlite"} {
		if cases >= 50 && stats[k] == 0 {
			t.Errorf("the generator never reached a %s answer: %v", k, stats)
		}
	}
}
