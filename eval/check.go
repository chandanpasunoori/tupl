package eval

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/schema"
	"github.com/chandanpasunoori/tupl/tuple"
)

// certain marks an outcome that doesn't depend on an open node.
const certain = math.MaxInt

// errNeedSolve stops the depth-first search when the right side of an
// exclusion depends on a node still being evaluated. The check is then
// solved exactly by solve.
var errNeedSolve = errors.New("needs the fixpoint solver")

// outcome is a node's value. A false outcome with dep < certain is
// provisional: it assumed the open node at path depth dep was false.
type outcome struct {
	ok  bool
	dep int
}

var (
	yes = outcome{ok: true, dep: certain}
	no  = outcome{ok: false, dep: certain}
)

// check is one Check: a depth-first search that treats a node already on the
// path as false, which gives the least fixpoint for +, &, -> and subject
// sets. A false that depends on an open node is not memoised.
type check struct {
	e       *Evaluator
	ctx     context.Context
	sub     tuple.Subject
	explain bool
	path    map[node]int
	stack   []node
	work    int
	solved  int
}

func (c *check) visit(n node) (outcome, *Explanation, error) {
	if n.obj.Type == c.sub.Type && n.obj.ID == c.sub.ID && n.rel == c.sub.Relation {
		return yes, c.leaf(n, KindSelf, true, ""), nil
	}
	key := memoKey{n, c.sub}
	if v, ok := c.e.memo[key]; ok && (v.exp != nil || !c.explain) {
		if v.ok {
			return yes, v.exp, nil
		}
		return no, v.exp, nil
	}
	if d, ok := c.path[n]; ok {
		return outcome{ok: false, dep: d}, c.leaf(n, KindCycle, false, "already being evaluated higher up; counts as no"), nil
	}
	if err := c.ctx.Err(); err != nil {
		return no, nil, err
	}
	depth := len(c.stack) + 1
	if depth > c.e.opts.MaxDepth {
		return no, nil, fmt.Errorf("%w (%d) at %s, path %s", ErrMaxDepth, c.e.opts.MaxDepth, n, c.pathString())
	}
	if c.work++; c.work > c.e.opts.MaxWork {
		return no, nil, fmt.Errorf("%w: visited more than %d nodes", ErrMaxWork, c.e.opts.MaxWork)
	}
	c.path[n] = depth
	c.stack = append(c.stack, n)
	out, exp, err := c.member(n)
	delete(c.path, n)
	c.stack = c.stack[:len(c.stack)-1]
	if err != nil {
		return no, nil, err
	}
	if out.dep >= depth {
		out.dep = certain
	}
	if out.dep == certain {
		c.e.memo[key] = memoVal{ok: out.ok, exp: exp}
	}
	return out, exp, nil
}

func (c *check) pathString() string {
	names := make([]string, 0, 6)
	start := max(0, len(c.stack)-5)
	if start > 0 {
		names = append(names, "...")
	}
	for _, n := range c.stack[start:] {
		names = append(names, n.String())
	}
	return strings.Join(names, " -> ")
}

func (c *check) member(n node) (outcome, *Explanation, error) {
	m := c.e.schema.Member(n.obj.Type, n.rel)
	if m == nil {
		return no, c.leaf(n, KindRelation, false, fmt.Sprintf("%q has no %q", n.obj.Type, n.rel)), nil
	}
	if m.Kind == schema.Relation {
		return c.relation(n, m)
	}
	out, child, err := c.expr(n, m.Expr)
	if err != nil {
		return no, nil, err
	}
	var exp *Explanation
	if c.explain {
		exp = &Explanation{Object: n.obj, Relation: n.rel, Kind: KindPermission, Expr: schema.FormatExprShort(m.Expr, maxExprText), Allowed: out.ok}
		exp.add(child)
	}
	return out, exp, nil
}

func (c *check) relation(n node, m *schema.Member) (outcome, *Explanation, error) {
	var exp *Explanation
	if c.explain {
		exp = &Explanation{Object: n.obj, Relation: n.rel, Kind: KindRelation}
	}
	if m.Allows(c.sub) {
		found, err := c.exists(n, c.sub)
		if err != nil {
			return no, nil, err
		}
		if found {
			return c.granted(exp, n, KindTuple, c.sub), exp, nil
		}
	}
	if c.sub.Relation == "" {
		wild := tuple.Subject{Type: c.sub.Type, ID: tuple.Wildcard}
		if m.Allows(wild) {
			found, err := c.exists(n, wild)
			if err != nil {
				return no, nil, err
			}
			if found {
				return c.granted(exp, n, KindWildcard, wild), exp, nil
			}
		}
	}
	out := no
	for _, t := range subjectSets(m) {
		subs, err := c.subjects(n, &datastore.SubjectFilter{Type: t.Type, Relation: new(t.Relation)})
		if err != nil {
			return no, nil, err
		}
		for _, s := range subs {
			o, child, err := c.visit(node{s.Object(), s.Relation})
			if err != nil {
				return no, nil, err
			}
			if o.ok {
				if exp != nil {
					exp.Allowed = true
					exp.Children = nil
					exp.add(&Explanation{Kind: KindTuple, Tuple: tupleString(n, s), Allowed: true, Children: []*Explanation{child}})
				}
				return yes, exp, nil
			}
			out.dep = min(out.dep, o.dep)
			if exp != nil {
				exp.add(&Explanation{Kind: KindTuple, Tuple: tupleString(n, s), Children: []*Explanation{child}})
			}
		}
	}
	if exp != nil && len(exp.Children) == 0 && exp.More == 0 {
		exp.Note = "no relationship grants " + c.sub.String()
	}
	return out, exp, nil
}

func (c *check) granted(exp *Explanation, n node, kind Kind, s tuple.Subject) outcome {
	if exp != nil {
		exp.Allowed = true
		exp.add(&Explanation{Kind: kind, Tuple: tupleString(n, s), Allowed: true})
	}
	return yes
}

func tupleString(n node, s tuple.Subject) string { return n.String() + "@" + s.String() }

func (c *check) expr(n node, e schema.Expr) (outcome, *Explanation, error) {
	switch e := e.(type) {
	case *schema.Ref:
		return c.visit(node{n.obj, e.Name})
	case *schema.Nil:
		return no, c.op(KindNil, e, false), nil
	case *schema.Union:
		exp := c.op(KindUnion, e, false)
		out := no
		for _, x := range e.Items {
			o, child, err := c.expr(n, x)
			if err != nil {
				return no, nil, err
			}
			if o.ok {
				if exp != nil {
					exp.Allowed = true
					exp.Children, exp.More = nil, 0
					exp.add(child)
				}
				return yes, exp, nil
			}
			out.dep = min(out.dep, o.dep)
			exp.add(child)
		}
		return out, exp, nil
	case *schema.Intersect:
		exp := c.op(KindIntersection, e, true)
		for _, x := range e.Items {
			o, child, err := c.expr(n, x)
			if err != nil {
				return no, nil, err
			}
			if !o.ok {
				// The terms it had stay listed before the one it lacked,
				// so a denial shows how close it came.
				if exp != nil {
					exp.Allowed = false
					exp.add(child)
				}
				return o, exp, nil
			}
			exp.add(child)
		}
		return yes, exp, nil
	case *schema.Exclude:
		exp := c.op(KindExclusion, e, false)
		base, bexp, err := c.expr(n, e.Base)
		if err != nil {
			return no, nil, err
		}
		exp.add(bexp)
		if !base.ok {
			return base, exp, nil
		}
		sub, sexp, err := c.expr(n, e.Sub)
		if err != nil {
			return no, nil, err
		}
		exp.add(sexp)
		switch {
		case sub.ok:
			return no, exp, nil
		case sub.dep != certain:
			return no, nil, errNeedSolve
		}
		if exp != nil {
			exp.Allowed = true
		}
		return yes, exp, nil
	case *schema.Arrow:
		return c.arrow(n, e)
	}
	return no, nil, fmt.Errorf("unknown expression %T", e)
}

func (c *check) arrow(n node, a *schema.Arrow) (outcome, *Explanation, error) {
	exp := c.op(KindArrow, a, false)
	left := c.e.schema.Member(n.obj.Type, a.Left)
	subs, err := c.subjects(node{n.obj, a.Left}, nil)
	if err != nil {
		return no, nil, err
	}
	seen := map[tuple.Object]bool{}
	out := no
	for _, s := range subs {
		if !left.Allows(s) || seen[s.Object()] || c.e.schema.Member(s.Type, a.Right) == nil {
			continue
		}
		seen[s.Object()] = true
		o, child, err := c.visit(node{s.Object(), a.Right})
		if err != nil {
			return no, nil, err
		}
		link := &Explanation{Kind: KindTuple, Tuple: tupleString(node{n.obj, a.Left}, s), Allowed: o.ok, Children: []*Explanation{child}}
		if o.ok {
			if exp != nil {
				exp.Allowed = true
				exp.Children, exp.More = nil, 0
				exp.add(link)
			}
			return yes, exp, nil
		}
		out.dep = min(out.dep, o.dep)
		exp.add(link)
	}
	if exp != nil && len(exp.Children) == 0 {
		exp.Note = "no " + a.Left + " relationships"
	}
	return out, exp, nil
}

func (c *check) op(kind Kind, e schema.Expr, allowed bool) *Explanation {
	if !c.explain {
		return nil
	}
	return &Explanation{Kind: kind, Expr: schema.FormatExprShort(e, maxExprText), Allowed: allowed}
}

func (c *check) leaf(n node, kind Kind, allowed bool, note string) *Explanation {
	if !c.explain {
		return nil
	}
	return &Explanation{Object: n.obj, Relation: n.rel, Kind: kind, Allowed: allowed, Note: note}
}

// exists reports whether n has the relationship with exactly subject s, in
// a form n's relation allows: expiring only where it lists the type "with
// expiration". An expired relationship isn't there at all.
func (c *check) exists(n node, s tuple.Subject) (bool, error) {
	f := datastore.Filter{
		ResourceType: n.obj.Type, ResourceID: n.obj.ID, Relation: n.rel,
		Subject: &datastore.SubjectFilter{Type: s.Type, ID: s.ID, Relation: new(s.Relation)},
	}
	for r, err := range c.e.reader.Query(c.ctx, f, datastore.Page{Limit: 1}) {
		if err != nil {
			return false, err
		}
		return c.allowed(n, r), nil
	}
	return false, nil
}

// subjects returns the subjects of n's relationships that its relation
// allows, in key order.
func (c *check) subjects(n node, sf *datastore.SubjectFilter) ([]tuple.Subject, error) {
	f := datastore.Filter{ResourceType: n.obj.Type, ResourceID: n.obj.ID, Relation: n.rel, Subject: sf}
	var out []tuple.Subject
	for r, err := range c.e.reader.Query(c.ctx, f, datastore.Page{}) {
		if err != nil {
			return nil, err
		}
		if c.allowed(n, r) {
			out = append(out, r.Subject)
		}
	}
	return out, nil
}

// allowed reports whether n's relation allows r as stored: its subject, and
// whether it expires.
func (c *check) allowed(n node, r tuple.Relationship) bool {
	m := c.e.schema.Member(n.obj.Type, n.rel)
	return m != nil && m.AllowsRelationship(r.Subject, r.Expiration != 0)
}

// subjectSets returns the subject sets m lists, each once: a relation may
// list team#member both plain and "with expiration".
func subjectSets(m *schema.Member) []*schema.TypeRef {
	var out []*schema.TypeRef
	seen := map[string]bool{}
	for _, t := range m.Types {
		if k := t.Type + "#" + t.Relation; t.Relation != "" && !seen[k] {
			seen[k] = true
			out = append(out, t)
		}
	}
	return out
}
