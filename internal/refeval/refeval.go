// Package refeval is a deliberately naive evaluator for tests. For one
// subject it computes the well-founded model of the schema over every object
// in a list of relationships, by the alternating fixpoint, rescanning all
// relationships at every step.
package refeval

import (
	"maps"

	"github.com/chandanpasunoori/zbar/schema"
	"github.com/chandanpasunoori/zbar/tuple"
)

// Value is a node's value in the well-founded model.
type Value int

const (
	False Value = iota
	True
	Undefined
)

// Node is an object and one of its type's relations or permissions.
type Node struct {
	Object tuple.Object
	Rel    string
}

// aux is the right side of one exclusion, on one object.
type aux struct {
	obj  tuple.Object
	expr *schema.Exclude
}

type model struct {
	s    *schema.Schema
	rels []tuple.Relationship
	sub  tuple.Subject
}

// Solve returns the value of every node for sub. The objects are those that
// appear in rels plus extra.
func Solve(s *schema.Schema, rels []tuple.Relationship, sub tuple.Subject, extra ...tuple.Object) map[Node]Value {
	m := &model{s: s, rels: rels, sub: sub}
	objects := map[tuple.Object]bool{}
	for _, o := range extra {
		objects[o] = true
	}
	for _, r := range rels {
		objects[r.Resource] = true
		if !r.Subject.IsWildcard() {
			objects[r.Subject.Object()] = true
		}
	}
	if !sub.IsWildcard() {
		objects[sub.Object()] = true
	}
	var nodes []Node
	var auxes []aux
	for o := range objects {
		d := s.Definition(o.Type)
		if d == nil {
			continue
		}
		for _, mem := range d.Members {
			n := Node{o, mem.Name}
			nodes = append(nodes, n)
			if mem.Kind == schema.Permission {
				for _, x := range exclusions(mem.Expr) {
					auxes = append(auxes, aux{o, x})
				}
			}
		}
	}

	// least computes the least model with the right sides of "-" read from neg.
	least := func(neg map[any]bool) map[any]bool {
		x := map[any]bool{}
		for changed := true; changed; {
			changed = false
			for _, n := range nodes {
				if !x[n] && m.node(n, x, neg) {
					x[n], changed = true, true
				}
			}
			for _, a := range auxes {
				if !x[a] && m.expr(a.obj, a.expr.Sub, x, neg) {
					x[a], changed = true, true
				}
			}
		}
		return x
	}
	known := map[any]bool{}
	for {
		next := least(least(known))
		if maps.Equal(next, known) {
			break
		}
		known = next
	}
	possible := least(known)
	out := map[Node]Value{}
	for _, n := range nodes {
		switch {
		case known[n]:
			out[n] = True
		case possible[n]:
			out[n] = Undefined
		default:
			out[n] = False
		}
	}
	return out
}

func exclusions(e schema.Expr) []*schema.Exclude {
	switch e := e.(type) {
	case *schema.Union:
		var out []*schema.Exclude
		for _, x := range e.Items {
			out = append(out, exclusions(x)...)
		}
		return out
	case *schema.Intersect:
		var out []*schema.Exclude
		for _, x := range e.Items {
			out = append(out, exclusions(x)...)
		}
		return out
	case *schema.Exclude:
		return append(append([]*schema.Exclude{e}, exclusions(e.Base)...), exclusions(e.Sub)...)
	}
	return nil
}

func (m *model) node(n Node, x, neg map[any]bool) bool {
	if n.Object.Type == m.sub.Type && n.Object.ID == m.sub.ID && n.Rel == m.sub.Relation {
		return true
	}
	mem := m.s.Member(n.Object.Type, n.Rel)
	if mem == nil {
		return false
	}
	if mem.Kind == schema.Permission {
		return m.expr(n.Object, mem.Expr, x, neg)
	}
	for _, r := range m.rels {
		if r.Resource != n.Object || r.Relation != n.Rel || !mem.Allows(r.Subject) {
			continue
		}
		s := r.Subject
		switch {
		case s == m.sub:
			return true
		case s.IsWildcard() && s.Type == m.sub.Type && m.sub.Relation == "":
			return true
		case s.Relation != "" && x[Node{s.Object(), s.Relation}]:
			return true
		}
	}
	return false
}

func (m *model) expr(o tuple.Object, e schema.Expr, x, neg map[any]bool) bool {
	switch e := e.(type) {
	case *schema.Ref:
		return x[Node{o, e.Name}]
	case *schema.Nil:
		return false
	case *schema.Union:
		for _, it := range e.Items {
			if m.expr(o, it, x, neg) {
				return true
			}
		}
		return false
	case *schema.Intersect:
		for _, it := range e.Items {
			if !m.expr(o, it, x, neg) {
				return false
			}
		}
		return true
	case *schema.Exclude:
		return m.expr(o, e.Base, x, neg) && !neg[aux{o, e}]
	case *schema.Arrow:
		left := m.s.Member(o.Type, e.Left)
		for _, r := range m.rels {
			if r.Resource == o && r.Relation == e.Left && left.Allows(r.Subject) &&
				m.s.Member(r.Subject.Type, e.Right) != nil && x[Node{r.Subject.Object(), e.Right}] {
				return true
			}
		}
		return false
	}
	panic("unknown expression")
}
