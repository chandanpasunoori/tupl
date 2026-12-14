package eval

import (
	"math/rand/v2"
	"testing"

	"github.com/chandanpasunoori/zbar/internal/randgen"
	"github.com/chandanpasunoori/zbar/internal/refeval"
	"github.com/chandanpasunoori/zbar/schema"
	"github.com/chandanpasunoori/zbar/tuple"
)

// TestGeneratorCoverage measures how often each kind of edge that Reach
// must walk back along decides an answer in the property test's cases, and
// fails if one is too rare to test it there. An edge decides when the
// reference gives a subject access that, without the relationships that
// form the edge, it doesn't have.
func TestGeneratorCoverage(t *testing.T) {
	const cases, floor = 300, 0.05
	kinds := []string{
		"a wildcard gives access to a subject no relationship names",
		"a wildcard decides access",
		"a subject set looked up has access through relationships",
		"a subject set has a permission on its own object (self)",
		"a subject set on the path decides access",
		"an arrow whose tupleset holds a subject set decides access",
		"an arrow two steps deep decides access",
		"a cycle leaves an answer undefined",
	}
	count := map[string]int{}
	for i := range cases {
		seed := *propSeed + uint64(i)
		r := rand.New(rand.NewPCG(seed, seed))
		c := randgen.New(r)
		all := append(append([]tuple.Relationship{}, c.Rels...), c.Stray...)
		has := map[string]bool{}
		models := map[tuple.Subject]map[refeval.Node]refeval.Value{}
		var users []tuple.Subject
		for _, sub := range c.Subjects(r, 12) {
			m := refeval.Solve(c.Schema, all, sub, c.Objects()...)
			models[sub] = m
			if sub.Type == "user" && sub.ID != "nobody" {
				users = append(users, sub)
			}
			for n, v := range m {
				switch {
				case v == refeval.Undefined:
					has[kinds[7]] = true
				case v != refeval.True:
				case sub.ID == "nobody":
					has[kinds[0]] = true
				case sub.Relation != "" && n.Object == sub.Object() && n.Rel != sub.Relation:
					has[kinds[3]] = true
				case sub.Relation != "" && n.Object != sub.Object():
					has[kinds[2]] = true
				}
			}
		}
		decides := func(kind string, drop func(tuple.Relationship) bool) {
			var kept []tuple.Relationship
			for _, rel := range all {
				if !drop(rel) {
					kept = append(kept, rel)
				}
			}
			if len(kept) == len(all) {
				return
			}
			for _, sub := range users {
				without := refeval.Solve(c.Schema, kept, sub, c.Objects()...)
				for n, v := range models[sub] {
					if v == refeval.True && without[n] != refeval.True {
						has[kind] = true
						return
					}
				}
			}
		}
		lefts := arrowLefts(c.Schema)
		decides(kinds[1], func(rel tuple.Relationship) bool { return rel.Subject.IsWildcard() })
		decides(kinds[4], func(rel tuple.Relationship) bool { return rel.Subject.Relation != "" })
		decides(kinds[5], func(rel tuple.Relationship) bool {
			return rel.Subject.Relation != "" && lefts[[2]string{rel.Resource.Type, rel.Relation}]
		})
		// The second step of an arrow: a tupleset relationship whose
		// resource is the subject of another tupleset relationship.
		second := map[tuple.Object]bool{}
		for _, rel := range all {
			if lefts[[2]string{rel.Resource.Type, rel.Relation}] {
				second[rel.Subject.Object()] = true
			}
		}
		decides(kinds[6], func(rel tuple.Relationship) bool {
			return lefts[[2]string{rel.Resource.Type, rel.Relation}] && second[rel.Resource]
		})
		for k := range has {
			count[k]++
		}
	}
	for _, k := range kinds {
		share := float64(count[k]) / cases
		t.Logf("%5.1f%%  %s", 100*share, k)
		if share < floor {
			t.Errorf("only %d of %d cases have this; the property test can't be trusted to catch a walk that misses it: %s", count[k], cases, k)
		}
	}
}

// arrowLefts returns the type and relation pairs that are the left side of
// some arrow in s.
func arrowLefts(s *schema.Schema) map[[2]string]bool {
	out := map[[2]string]bool{}
	for _, d := range s.File.Definitions {
		for _, m := range d.Members {
			var walk func(schema.Expr)
			walk = func(e schema.Expr) {
				switch e := e.(type) {
				case *schema.Arrow:
					out[[2]string{d.Name, e.Left}] = true
				case *schema.Union:
					for _, x := range e.Items {
						walk(x)
					}
				case *schema.Intersect:
					for _, x := range e.Items {
						walk(x)
					}
				case *schema.Exclude:
					walk(e.Base)
					walk(e.Sub)
				}
			}
			if m.Expr != nil {
				walk(m.Expr)
			}
		}
	}
	return out
}
