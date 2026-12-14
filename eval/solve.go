package eval

import (
	"fmt"
	"slices"

	"github.com/chandanpasunoori/zbar/datastore"
	"github.com/chandanpasunoori/zbar/schema"
	"github.com/chandanpasunoori/zbar/tuple"
)

type fop int

const (
	fConst fop = iota
	fAtom
	fNot
	fOr
	fAnd
)

// formula is a node's definition in terms of other nodes ("atoms"). fNot
// applies only to atoms; each right side of "-" gets an atom of its own.
type formula struct {
	op   fop
	val  bool
	atom int
	kids []formula
}

type auxKey struct {
	node
	expr schema.Expr
}

// solver builds the formulas of every node reachable from the root.
type solver struct {
	c     *check
	index map[any]int
	nodes []node // the ground node of each atom; zero for auxiliary atoms
	isAux []bool
	defs  []formula
	todo  []func() (formula, error)
}

// solve returns root's value in the well-founded model of the nodes
// reachable from it, computed by the alternating fixpoint. An undefined value
// is ErrCycle.
func (c *check) solve(root node) (bool, error) {
	s := &solver{c: c, index: map[any]int{}}
	rootAtom := s.atom(root)
	for i := 0; i < len(s.todo); i++ {
		if err := c.ctx.Err(); err != nil {
			return false, err
		}
		if len(s.todo) > c.e.opts.MaxWork {
			return false, fmt.Errorf("%w: visited more than %d nodes", ErrMaxWork, c.e.opts.MaxWork)
		}
		f, err := s.todo[i]()
		if err != nil {
			return false, err
		}
		s.defs[i] = f
	}
	c.solved = len(s.defs)

	n := len(s.defs)
	least := func(neg []bool) ([]bool, error) {
		x := make([]bool, n)
		for changed := true; changed; {
			if err := c.ctx.Err(); err != nil {
				return nil, err
			}
			changed = false
			for i, f := range s.defs {
				if !x[i] && f.eval(x, neg) {
					x[i], changed = true, true
				}
			}
		}
		return x, nil
	}
	known := make([]bool, n)
	var possible []bool
	for {
		var err error
		if possible, err = least(known); err != nil {
			return false, err
		}
		next, err := least(possible)
		if err != nil {
			return false, err
		}
		if slices.Equal(next, known) {
			break
		}
		known = next
	}
	for i, nd := range s.nodes {
		if !s.isAux[i] && known[i] == possible[i] {
			c.e.memo[memoKey{nd, c.sub}] = memoVal{ok: known[i]}
		}
	}
	switch {
	case known[rootAtom]:
		return true, nil
	case !possible[rootAtom]:
		return false, nil
	}
	return false, ErrCycle
}

func (f formula) eval(x, neg []bool) bool {
	switch f.op {
	case fConst:
		return f.val
	case fAtom:
		return x[f.atom]
	case fNot:
		return !neg[f.atom]
	case fOr:
		for _, k := range f.kids {
			if k.eval(x, neg) {
				return true
			}
		}
		return false
	case fAnd:
		for _, k := range f.kids {
			if !k.eval(x, neg) {
				return false
			}
		}
		return true
	}
	return false
}

func (s *solver) newAtom(key any, n node, aux bool, build func() (formula, error)) int {
	if i, ok := s.index[key]; ok {
		return i
	}
	i := len(s.defs)
	s.index[key] = i
	s.nodes = append(s.nodes, n)
	s.isAux = append(s.isAux, aux)
	s.defs = append(s.defs, formula{})
	s.todo = append(s.todo, build)
	return i
}

func (s *solver) atom(n node) int {
	return s.newAtom(n, n, false, func() (formula, error) { return s.define(n) })
}

func constant(v bool) formula { return formula{op: fConst, val: v} }

func (s *solver) define(n node) (formula, error) {
	c := s.c
	if n.obj.Type == c.sub.Type && n.obj.ID == c.sub.ID && n.rel == c.sub.Relation {
		return constant(true), nil
	}
	if v, ok := c.e.memo[memoKey{n, c.sub}]; ok {
		return constant(v.ok), nil
	}
	m := c.e.schema.Member(n.obj.Type, n.rel)
	if m == nil {
		return constant(false), nil
	}
	if m.Kind == schema.Permission {
		return s.expr(n, m.Expr)
	}
	or := formula{op: fOr}
	if m.Allows(c.sub) {
		found, err := c.exists(n, c.sub)
		if err != nil {
			return formula{}, err
		}
		or.kids = append(or.kids, constant(found))
	}
	if wild := (tuple.Subject{Type: c.sub.Type, ID: tuple.Wildcard}); c.sub.Relation == "" && m.Allows(wild) {
		found, err := c.exists(n, wild)
		if err != nil {
			return formula{}, err
		}
		or.kids = append(or.kids, constant(found))
	}
	for _, t := range m.Types {
		if t.Relation == "" {
			continue
		}
		subs, err := c.subjects(n, &datastore.SubjectFilter{Type: t.Type, Relation: new(t.Relation)})
		if err != nil {
			return formula{}, err
		}
		for _, sub := range subs {
			or.kids = append(or.kids, formula{op: fAtom, atom: s.atom(node{sub.Object(), sub.Relation})})
		}
	}
	return or, nil
}

func (s *solver) expr(n node, e schema.Expr) (formula, error) {
	switch e := e.(type) {
	case *schema.Ref:
		return formula{op: fAtom, atom: s.atom(node{n.obj, e.Name})}, nil
	case *schema.Nil:
		return constant(false), nil
	case *schema.Union, *schema.Intersect:
		f := formula{op: fOr}
		items := []schema.Expr(nil)
		if u, ok := e.(*schema.Union); ok {
			items = u.Items
		} else {
			f.op = fAnd
			items = e.(*schema.Intersect).Items
		}
		for _, x := range items {
			k, err := s.expr(n, x)
			if err != nil {
				return formula{}, err
			}
			f.kids = append(f.kids, k)
		}
		return f, nil
	case *schema.Exclude:
		base, err := s.expr(n, e.Base)
		if err != nil {
			return formula{}, err
		}
		sub := s.newAtom(auxKey{n, e.Sub}, node{}, true, func() (formula, error) { return s.expr(n, e.Sub) })
		return formula{op: fAnd, kids: []formula{base, {op: fNot, atom: sub}}}, nil
	case *schema.Arrow:
		left := s.c.e.schema.Member(n.obj.Type, e.Left)
		subs, err := s.c.subjects(node{n.obj, e.Left}, nil)
		if err != nil {
			return formula{}, err
		}
		f := formula{op: fOr}
		for _, sub := range subs {
			if left.Allows(sub) && s.c.e.schema.Member(sub.Type, e.Right) != nil {
				f.kids = append(f.kids, formula{op: fAtom, atom: s.atom(node{sub.Object(), e.Right})})
			}
		}
		return f, nil
	}
	return formula{}, fmt.Errorf("unknown expression %T", e)
}
