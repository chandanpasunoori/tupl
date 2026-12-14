package migrate

import (
	"github.com/chandanpasunoori/zbar/schema"
	"github.com/chandanpasunoori/zbar/tuple"
)

// ImportOrder orders relationships for writing in batches so that what can
// take access away is written first. A relationship comes first when its
// relation feeds the subtracted side of an exclusion: directly, through the
// permissions that side uses, through the relations an arrow there
// follows and reaches, or through the subject sets those relations take.
// The rest only ever add access, so once the first part is written, every
// state on the way to the end is a subset of the end state. It returns the
// relationships in that order, keeping file order within each part, and
// how many come first.
//
// While the first part is being written, states can still differ from
// both ends: a relationship there may also add access, and an exclusion
// nested in a subtracted side reverses again. A first part that fits in
// one batch is written at once, with no state in between.
func ImportOrder(s *schema.Schema, rels []tuple.Relationship) ([]tuple.Relationship, int) {
	takes := subtracting(s)
	out := make([]tuple.Relationship, 0, len(rels))
	for _, r := range rels {
		if takes[member{r.Resource.Type, r.Relation}] {
			out = append(out, r)
		}
	}
	first := len(out)
	for _, r := range rels {
		if !takes[member{r.Resource.Type, r.Relation}] {
			out = append(out, r)
		}
	}
	return out, first
}

// member names a relation or permission of a type.
type member struct{ typ, name string }

// subtracting returns every relation and permission whose value the
// subtracted side of some exclusion depends on.
func subtracting(s *schema.Schema) map[member]bool {
	marked := map[member]bool{}
	// all marks m and everything its value depends on.
	var all func(m member)
	var deps func(typ string, e schema.Expr)
	all = func(m member) {
		if marked[m] {
			return
		}
		mem := s.Member(m.typ, m.name)
		if mem == nil {
			return
		}
		marked[m] = true
		if mem.Kind == schema.Relation {
			for _, t := range mem.Types {
				if t.Relation != "" {
					all(member{t.Type, t.Relation})
				}
			}
			return
		}
		deps(m.typ, mem.Expr)
	}
	deps = func(typ string, e schema.Expr) {
		switch e := e.(type) {
		case *schema.Ref:
			all(member{typ, e.Name})
		case *schema.Arrow:
			all(member{typ, e.Left})
			if left := s.Member(typ, e.Left); left != nil {
				for _, t := range left.Types {
					if !t.Wildcard {
						all(member{t.Type, e.Right})
					}
				}
			}
		case *schema.Union:
			for _, x := range e.Items {
				deps(typ, x)
			}
		case *schema.Intersect:
			for _, x := range e.Items {
				deps(typ, x)
			}
		case *schema.Exclude:
			deps(typ, e.Base)
			deps(typ, e.Sub)
		}
	}
	// Find each exclusion, and mark what its subtracted side depends on.
	var find func(typ string, e schema.Expr)
	find = func(typ string, e schema.Expr) {
		switch e := e.(type) {
		case *schema.Union:
			for _, x := range e.Items {
				find(typ, x)
			}
		case *schema.Intersect:
			for _, x := range e.Items {
				find(typ, x)
			}
		case *schema.Exclude:
			find(typ, e.Base)
			find(typ, e.Sub)
			deps(typ, e.Sub)
		}
	}
	for _, d := range s.File.Definitions {
		for _, m := range d.Members {
			if m.Kind == schema.Permission && m.Expr != nil {
				find(d.Name, m.Expr)
			}
		}
	}
	return marked
}
