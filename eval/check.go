package eval

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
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

// outcome is a node's value: allowed (ok); failed, when a caveat it rests
// on failed to evaluate; conditional (cond: it depends on caveat context the
// request lacks, named in missing); or none of these, a denial. Failed and
// conditional are both unknown, and combine as unknowns do: allowed or
// anything is allowed, denied and anything is denied, and failed wins over
// conditional, since no context mends it. These rules don't depend on the
// order operands are met in, so neither does an answer. A value that isn't
// allowed, with dep < certain, is provisional: it assumed the open node at
// path depth dep was false.
type outcome struct {
	ok      bool
	cond    bool
	missing []string
	failed  error
	dep     int
}

var (
	yes = outcome{ok: true, dep: certain}
	no  = outcome{ok: false, dep: certain}
)

func maybe(missing []string) outcome { return outcome{cond: true, missing: missing, dep: certain} }

func (o outcome) denied() bool { return !o.ok && !o.cond && o.failed == nil }

// unknown reports whether o is conditional or failed.
func (o outcome) unknown() bool { return !o.ok && (o.cond || o.failed != nil) }

// orInto folds o, not allowed, into acc for a union: acc becomes
// conditional or failed if o is, and stays provisional while o is.
func orInto(acc, o outcome) outcome {
	if o.cond {
		acc.cond = true
		acc.missing = mergeMissing(acc.missing, o.missing)
	}
	acc.failed = firstFailure(acc.failed, o.failed)
	acc.dep = min(acc.dep, o.dep)
	return acc
}

// firstFailure picks one of two failures the same way whatever the order
// they were met in: the one whose message sorts first.
func firstFailure(a, b error) error {
	switch {
	case a == nil:
		return b
	case b == nil || a.Error() <= b.Error():
		return a
	}
	return b
}

// and is Kleene's: a certain denial on either side decides; allowed and
// allowed is allowed; anything else with a conditional is conditional.
func and(a, b outcome) outcome {
	switch {
	case a.denied() && b.denied():
		if a.dep == certain || b.dep == certain {
			return no
		}
		return outcome{dep: min(a.dep, b.dep)}
	case a.denied():
		return a
	case b.denied():
		return b
	case a.ok && b.ok:
		return yes
	}
	dep := certain
	for _, o := range []outcome{a, b} {
		if !o.ok {
			dep = min(dep, o.dep)
		}
	}
	return outcome{cond: a.cond || b.cond, missing: mergeMissing(a.missing, b.missing), failed: firstFailure(a.failed, b.failed), dep: dep}
}

func mergeMissing(a, b []string) []string {
	if len(b) == 0 {
		return a
	}
	out := slices.Concat(a, b)
	slices.Sort(out)
	return slices.Compact(out)
}

// check is one Check: a depth-first search that treats a node already on the
// path as false, which gives the least fixpoint for +, &, -> and subject
// sets. A value that isn't allowed and depends on an open node is not
// memoised. Operands are evaluated in schema order and relationships in key
// order, each stopping at the first that decides, so which error, if any,
// a check meets doesn't depend on write order: any error met is the answer.
type check struct {
	e       *Evaluator
	ctx     context.Context
	sub     tuple.Subject
	explain bool
	path    map[node]int
	stack   []node
	work    int
	solved  int
	// context supplies caveats' parameters, and ctxKey is it in canonical
	// JSON, for the memo.
	context map[string]any
	ctxKey  string
}

func (c *check) visit(n node) (outcome, *Explanation, error) {
	if n.obj.Type == c.sub.Type && n.obj.ID == c.sub.ID && n.rel == c.sub.Relation {
		return yes, c.leaf(n, KindSelf, true, ""), nil
	}
	key := memoKey{n, c.sub, c.ctxKey}
	if v, ok := c.e.memo[key]; ok && (v.exp != nil || !c.explain) {
		return outcome{ok: v.ok, cond: v.cond, missing: v.missing, failed: v.failed, dep: certain}, v.exp, nil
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
		c.e.memo[key] = memoVal{ok: out.ok, cond: out.cond, missing: out.missing, failed: out.failed, exp: exp}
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
		exp.Note, exp.Conditional = unknownNote(out), out.unknown()
	}
	return out, exp, nil
}

func conditionalNote(missing []string) string {
	return "conditional: the context lacks " + strings.Join(missing, ", ")
}

// unknownNote says why o is unknown, or nothing if it isn't.
func unknownNote(o outcome) string {
	switch {
	case o.ok:
		return ""
	case o.failed != nil:
		return "failed: " + o.failed.Error()
	case o.cond:
		return conditionalNote(o.missing)
	}
	return ""
}

func (c *check) relation(n node, m *schema.Member) (outcome, *Explanation, error) {
	var exp *Explanation
	if c.explain {
		exp = &Explanation{Object: n.obj, Relation: n.rel, Kind: KindRelation}
	}
	acc := no
	d, err := c.direct(n, m)
	if err != nil {
		return no, nil, err
	}
	grants := func(kind Kind, rels []tuple.Relationship) (bool, error) {
		for _, r := range rels {
			cv, err := c.caveat(r)
			if err != nil {
				return false, err
			}
			if cv.ok {
				c.granted(exp, n, kind, r)
				return true, nil
			}
			acc = orInto(acc, cv)
			exp.add(c.tupleNode(n, r, cv, nil))
		}
		return false, nil
	}
	if ok, err := grants(KindTuple, d.exact); ok || err != nil {
		return yes, exp, err
	}
	if ok, err := grants(KindWildcard, d.wild); ok || err != nil {
		return yes, exp, err
	}
	for _, rels := range d.sets {
		for _, r := range rels {
			cv, err := c.caveat(r)
			if err != nil {
				return no, nil, err
			}
			if cv.denied() {
				exp.add(c.tupleNode(n, r, cv, nil))
				continue
			}
			o, child, err := c.visit(node{r.Subject.Object(), r.Subject.Relation})
			if err != nil {
				return no, nil, err
			}
			v := and(cv, o)
			if v.ok {
				if exp != nil {
					exp.Allowed = true
					exp.Children, exp.More, exp.Note = nil, 0, ""
					exp.add(c.tupleNode(n, r, v, child))
				}
				return yes, exp, nil
			}
			acc = orInto(acc, v)
			exp.add(c.tupleNode(n, r, v, child))
		}
	}
	if exp != nil {
		switch {
		case acc.unknown():
			exp.Note, exp.Conditional = unknownNote(acc), true
		case len(exp.Children) == 0 && exp.More == 0:
			exp.Note = "no relationship grants " + c.sub.String()
		}
	}
	return acc, exp, nil
}

// granted records, in exp, the relationship r that grants n.
func (c *check) granted(exp *Explanation, n node, kind Kind, r tuple.Relationship) {
	if exp != nil {
		exp.Allowed = true
		exp.Children, exp.More, exp.Note = nil, 0, ""
		node := c.tupleNode(n, r, yes, nil)
		node.Kind = kind
		exp.add(node)
	}
}

// tupleNode explains relationship r on n's relation, with its value v and
// the subject's explanation, child, when it is a subject set.
func (c *check) tupleNode(n node, r tuple.Relationship, v outcome, child *Explanation) *Explanation {
	if !c.explain {
		return nil
	}
	e := &Explanation{Kind: KindTuple, Tuple: tupleString(n, r.Subject), Allowed: v.ok}
	if child != nil {
		e.Children = []*Explanation{child}
	}
	if r.Caveat.Name != "" {
		switch {
		case v.unknown():
			e.Note, e.Conditional = "caveat "+r.Caveat.Name+": "+unknownNote(v), true
		case v.denied() && child == nil:
			e.Note = "caveat " + r.Caveat.Name + ": false"
		default:
			e.Note = "caveat " + r.Caveat.Name + ": true"
		}
	}
	return e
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
		acc := no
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
			acc = orInto(acc, o)
			exp.add(child)
		}
		if exp != nil {
			exp.Conditional = acc.unknown()
		}
		return acc, exp, nil
	case *schema.Intersect:
		exp := c.op(KindIntersection, e, true)
		acc := yes
		for _, x := range e.Items {
			o, child, err := c.expr(n, x)
			if err != nil {
				return no, nil, err
			}
			if o.denied() {
				// The terms it had stay listed before the one it lacked,
				// so a denial shows how close it came.
				if exp != nil {
					exp.Allowed = false
					exp.add(child)
				}
				return o, exp, nil
			}
			acc = and(acc, o)
			exp.add(child)
		}
		if exp != nil {
			exp.Allowed, exp.Conditional = acc.ok, acc.unknown()
		}
		return acc, exp, nil
	case *schema.Exclude:
		exp := c.op(KindExclusion, e, false)
		base, bexp, err := c.expr(n, e.Base)
		if err != nil {
			return no, nil, err
		}
		exp.add(bexp)
		if base.denied() {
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
		case sub.unknown():
			// Taken away only if the caveat holds: unknown.
			if exp != nil {
				exp.Conditional = true
			}
			return outcome{cond: base.cond || sub.cond, missing: mergeMissing(base.missing, sub.missing),
				failed: firstFailure(base.failed, sub.failed), dep: base.dep}, exp, nil
		}
		if exp != nil {
			exp.Allowed = base.ok
		}
		return base, exp, nil
	case *schema.Arrow:
		return c.arrow(n, e)
	}
	return no, nil, fmt.Errorf("unknown expression %T", e)
}

func (c *check) arrow(n node, a *schema.Arrow) (outcome, *Explanation, error) {
	exp := c.op(KindArrow, a, false)
	rels, err := c.rels(node{n.obj, a.Left}, nil)
	if err != nil {
		return no, nil, err
	}
	acc := no
	for _, r := range rels {
		s := r.Subject
		if c.e.schema.Member(s.Type, a.Right) == nil {
			continue
		}
		cv, err := c.caveat(r)
		if err != nil {
			return no, nil, err
		}
		if cv.denied() {
			exp.add(c.tupleNode(node{n.obj, a.Left}, r, cv, nil))
			continue
		}
		o, child, err := c.visit(node{s.Object(), a.Right})
		if err != nil {
			return no, nil, err
		}
		v := and(cv, o)
		link := c.tupleNode(node{n.obj, a.Left}, r, v, child)
		if v.ok {
			if exp != nil {
				exp.Allowed = true
				exp.Children, exp.More = nil, 0
				exp.add(link)
			}
			return yes, exp, nil
		}
		acc = orInto(acc, v)
		exp.add(link)
	}
	if exp != nil && len(exp.Children) == 0 {
		exp.Note = "no " + a.Left + " relationships"
	}
	if exp != nil {
		exp.Conditional = acc.unknown()
	}
	return acc, exp, nil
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

// directRels is what relation node n holds for the check's subject
// directly: its relationship with the subject itself, the one with the
// subject type's wildcard, and those with each subject set the relation
// names, in subjectSets order. Each holds only what n's relation allows:
// expiring only where it lists the type "with expiration", and under a
// caveat only where it lists "with" that caveat. An expired relationship
// isn't there at all.
type directRels struct {
	exact, wild []tuple.Relationship // at most one each
	sets        [][]tuple.Relationship
}

// direct reads n's directRels, in one round trip where the store can.
func (c *check) direct(n node, m *schema.Member) (directRels, error) {
	fs, exact, wild, first := directFilters(n, m, c.sub)
	var d directRels
	if len(fs) == 0 {
		return d, nil
	}
	got, err := c.e.reader.QueryEach(c.ctx, fs)
	if err != nil {
		return d, err
	}
	keep := func(rels []tuple.Relationship) []tuple.Relationship {
		var out []tuple.Relationship
		for _, r := range rels {
			if c.allowed(n, r) {
				out = append(out, r)
			}
		}
		return out
	}
	if exact >= 0 {
		d.exact = keep(got[exact])
	}
	if wild >= 0 {
		d.wild = keep(got[wild])
	}
	d.sets = make([][]tuple.Relationship, len(fs)-first)
	for i := range d.sets {
		d.sets[i] = keep(got[first+i])
	}
	return d, nil
}

// directFilters returns the filters direct reads for relation node n and
// subject sub: the subject's, at index exact, its type's wildcard's, at
// wild, each -1 when the relation can't hold it, and one for each subject
// set of subjectSets(m), from index first on.
func directFilters(n node, m *schema.Member, sub tuple.Subject) (fs []datastore.Filter, exact, wild, first int) {
	add := func(sf datastore.SubjectFilter) int {
		fs = append(fs, relFilter(n, &sf))
		return len(fs) - 1
	}
	exact, wild = -1, -1
	if m.Allows(sub) {
		exact = add(datastore.SubjectFilter{Type: sub.Type, ID: sub.ID, Relation: new(sub.Relation)})
	}
	if w := (tuple.Subject{Type: sub.Type, ID: tuple.Wildcard}); sub.Relation == "" && m.Allows(w) {
		wild = add(datastore.SubjectFilter{Type: w.Type, ID: w.ID, Relation: new("")})
	}
	first = len(fs)
	for _, t := range subjectSets(m) {
		add(datastore.SubjectFilter{Type: t.Type, Relation: new(t.Relation)})
	}
	return fs, exact, wild, first
}

// relFilter is the filter for n's relationships, with subjects sf selects:
// all of them when sf is nil.
func relFilter(n node, sf *datastore.SubjectFilter) datastore.Filter {
	return datastore.Filter{ResourceType: n.obj.Type, ResourceID: n.obj.ID, Relation: n.rel, Subject: sf}
}

// rels returns n's relationships that its relation allows, in key order.
func (c *check) rels(n node, sf *datastore.SubjectFilter) ([]tuple.Relationship, error) {
	var out []tuple.Relationship
	for r, err := range c.e.reader.Query(c.ctx, relFilter(n, sf), datastore.Page{}) {
		if err != nil {
			return nil, err
		}
		if c.allowed(n, r) {
			out = append(out, r)
		}
	}
	return out, nil
}

// subjectsOf returns the subjects of n's relationships that its relation
// allows, in key order, whatever their caveats: Expand lists them all.
func (c *check) subjectsOf(n node, sf *datastore.SubjectFilter) ([]tuple.Subject, error) {
	rels, err := c.rels(n, sf)
	if err != nil {
		return nil, err
	}
	out := make([]tuple.Subject, len(rels))
	for i, r := range rels {
		out[i] = r.Subject
	}
	return out, nil
}

// allowed reports whether n's relation allows r as stored: its subject,
// whether it expires, and its caveat.
func (c *check) allowed(n node, r tuple.Relationship) bool {
	m := c.e.schema.Member(n.obj.Type, n.rel)
	return m != nil && m.AllowsRelationship(r.Subject, r.Expiration != 0, r.Caveat.Name)
}

// caveat decides r's caveat: allowed without one; otherwise its program on
// the request's context with r's stored context over it, so the stored
// value wins where both set one.
func (c *check) caveat(r tuple.Relationship) (outcome, error) {
	if r.Caveat.Name == "" {
		return yes, nil
	}
	_, prog := c.e.schema.Caveat(r.Caveat.Name)
	if prog == nil {
		return no, fmt.Errorf("%s: caveat %s isn't in the schema", r.Full(), r.Caveat.Name)
	}
	stored, err := r.Caveat.ContextMap()
	if err != nil {
		return no, fmt.Errorf("%s: %w", r.Full(), err)
	}
	merged := make(map[string]any, len(c.context)+len(stored))
	maps.Copy(merged, c.context)
	maps.Copy(merged, stored)
	ok, missing, err := prog.Eval(merged)
	switch {
	case err != nil:
		// A failure is a value, not an abort: the answer may not rest on it.
		return outcome{failed: fmt.Errorf("%s: %w", r.Full(), err), dep: certain}, nil
	case ok:
		return yes, nil
	case len(missing) > 0:
		return maybe(missing), nil
	}
	return no, nil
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
