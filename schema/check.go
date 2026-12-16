package schema

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/chandanpasunoori/tupl/tuple"
)

// Schema is a type-checked schema, ready for evaluation.
type Schema struct {
	File     *File
	Warnings Errors
	defs     map[string]*defInfo
	caveats  map[string]*caveatInfo
}

type caveatInfo struct {
	c    *Caveat
	prog CaveatProgram
}

// Caveat returns the caveat named name and its compiled program, or nil.
func (s *Schema) Caveat(name string) (*Caveat, CaveatProgram) {
	if ci := s.caveats[name]; ci != nil {
		return ci.c, ci.prog
	}
	return nil, nil
}

// CaveatProgram is a compiled caveat. Package caveat compiles CEL into one;
// a build that leaves CEL out has no compiler, and refuses caveats.
type CaveatProgram interface {
	// Eval decides the caveat for a context, whose values are as JSON
	// decodes them, with json.Number for numbers. When parameters it needs
	// are missing, it is conditional: allowed is false and missing names
	// them, sorted. A runtime failure, such as going over the cost limit,
	// is an error, never a denial.
	Eval(context map[string]any) (allowed bool, missing []string, err error)
	// CheckContext reports a value that doesn't fit its parameter's type,
	// or one the caveat has no parameter for.
	CheckContext(context map[string]any) error
}

// CaveatCompiler compiles a caveat, and reports problems in its expression.
type CaveatCompiler func(*Caveat) (CaveatProgram, Errors)

var compileCaveat CaveatCompiler

// RegisterCaveatCompiler installs the compiler Check uses for caveats.
// Package caveat registers CEL's when it is linked in.
func RegisterCaveatCompiler(f CaveatCompiler) { compileCaveat = f }

type defInfo struct {
	def     *Definition
	members map[string]*Member
}

// Load parses and type-checks a schema.
func Load(src string) (*Schema, error) {
	f, err := Parse(src)
	if err != nil {
		return nil, err
	}
	return Check(f)
}

// Definition returns the definition named name, or nil.
func (s *Schema) Definition(name string) *Definition {
	if d := s.defs[name]; d != nil {
		return d.def
	}
	return nil
}

// Member returns the relation or permission name on type typ, or nil.
func (s *Schema) Member(typ, name string) *Member {
	if d := s.defs[typ]; d != nil {
		return d.members[name]
	}
	return nil
}

// Text returns the schema in canonical form.
func (s *Schema) Text() string { return Format(s.File) }

// Allows reports whether relation m accepts sub as a subject in some form,
// with or without an expiration or a caveat. A wildcard subject is accepted
// only where m lists type:*, and a subject set only where m lists
// type#relation.
func (m *Member) Allows(sub tuple.Subject) bool {
	if m.Kind != Relation {
		return false
	}
	for _, t := range m.Types {
		if m.allows(sub, t.Expiration, t.Caveat) {
			return true
		}
	}
	return false
}

// AllowsRelationship reports whether relation m accepts a relationship with
// subject sub, that expires or not, under caveat (empty for none): each
// needs a type listed with exactly that "with", so an expiring one needs
// "with expiration", one under caveat c needs "with c", and one with
// neither needs the plain type.
func (m *Member) AllowsRelationship(sub tuple.Subject, expires bool, caveat string) bool {
	return m.allows(sub, expires, caveat)
}

func (m *Member) allows(sub tuple.Subject, expires bool, caveat string) bool {
	if m.Kind != Relation {
		return false
	}
	for _, t := range m.Types {
		if t.Type != sub.Type || t.Expiration != expires || t.Caveat != caveat {
			continue
		}
		switch {
		case t.Wildcard:
			if sub.IsWildcard() {
				return true
			}
		case t.Relation != "":
			if sub.Relation == t.Relation {
				return true
			}
		default:
			if sub.Relation == "" && sub.ID != tuple.Wildcard {
				return true
			}
		}
	}
	return false
}

// Check type-checks a parsed schema and reports every error, sorted by
// position. docs/schema.md lists the rules and the warnings.
func Check(f *File) (*Schema, error) {
	c := &checker{s: &Schema{File: f, defs: map[string]*defInfo{}, caveats: map[string]*caveatInfo{}}}
	c.collect()
	c.caveats()
	c.s.Warnings = append(c.s.Warnings, f.warnings...)
	for _, d := range f.Definitions {
		for _, m := range d.Members {
			if m.Kind == Relation {
				c.relation(d, m)
			} else {
				c.expr(d, m.Expr)
			}
		}
		c.cycles(d)
	}
	if len(c.errs) == 0 {
		c.negativeCycles()
	}
	sortErrors(c.errs)
	sortErrors(c.s.Warnings)
	if len(c.errs) > 0 {
		return nil, c.errs
	}
	return c.s, nil
}

type checker struct {
	s    *Schema
	errs Errors
}

func (c *checker) errorf(pos Pos, format string, args ...any) {
	c.errs = append(c.errs, &Error{Pos: pos, Msg: fmt.Sprintf(format, args...)})
}

func (c *checker) warnf(pos Pos, format string, args ...any) {
	c.s.Warnings = append(c.s.Warnings, &Error{Pos: pos, Msg: fmt.Sprintf(format, args...)})
}

func (c *checker) collect() {
	for _, d := range c.s.File.Definitions {
		if prev := c.s.defs[d.Name]; prev != nil {
			c.errorf(d.Pos, "definition %q is already defined at %s", d.Name, prev.def.Pos)
			continue
		}
		info := &defInfo{def: d, members: map[string]*Member{}}
		c.s.defs[d.Name] = info
		for _, m := range d.Members {
			if prev := info.members[m.Name]; prev != nil {
				c.errorf(m.Pos, "%q is already defined in %q at %s", m.Name, d.Name, prev.Pos)
				continue
			}
			info.members[m.Name] = m
		}
	}
}

func (c *checker) relation(d *Definition, m *Member) {
	seen := map[string]bool{}
	for _, t := range m.Types {
		if seen[t.String()] {
			c.errorf(t.Pos, "%s is listed twice in relation %q", t, m.Name)
			continue
		}
		seen[t.String()] = true
		if t.Expiration && !c.s.File.UseExpiration {
			c.errorf(t.Pos, "%s in relation %s#%s needs \"use expiration\" at the top of the schema", t, d.Name, m.Name)
		}
		if t.Caveat != "" && c.s.caveats[t.Caveat] == nil {
			c.errorf(t.Pos, "unknown caveat %q in relation %s#%s", t.Caveat, d.Name, m.Name)
		}
		target := c.s.defs[t.Type]
		if target == nil {
			c.errorf(t.Pos, "unknown type %q in relation %s#%s", t.Type, d.Name, m.Name)
			continue
		}
		if t.Relation != "" && target.members[t.Relation] == nil {
			c.errorf(t.Pos, "type %q has no relation or permission %q", t.Type, t.Relation)
		}
	}
}

func (c *checker) expr(d *Definition, e Expr) {
	info := c.s.defs[d.Name]
	switch e := e.(type) {
	case *Union:
		for _, x := range e.Items {
			c.expr(d, x)
		}
	case *Intersect:
		for _, x := range e.Items {
			c.expr(d, x)
		}
	case *Exclude:
		c.expr(d, e.Base)
		c.expr(d, e.Sub)
	case *Ref:
		if info.members[e.Name] == nil {
			c.errorf(e.Pos, "%q has no relation or permission %q", d.Name, e.Name)
		}
	case *Arrow:
		c.arrow(d, info, e)
	}
}

func (c *checker) arrow(d *Definition, info *defInfo, a *Arrow) {
	left := info.members[a.Left]
	if left == nil {
		c.errorf(a.Pos, "%q has no relation %q", d.Name, a.Left)
		return
	}
	if left.Kind == Permission {
		c.errorf(a.Pos, "the left side of %s->%s must be a relation, but %q is a permission", a.Left, a.Right, a.Left)
		return
	}
	bad := false
	for _, t := range left.Types {
		switch {
		case t.Wildcard:
			c.errorf(a.Pos, "%s->%s walks relation %q, which allows the wildcard %s; wildcards can't be used on the left side of an arrow", a.Left, a.Right, a.Left, t)
			bad = true
		case c.s.defs[t.Type] == nil:
			bad = true
		case t.Relation != "":
			if via := c.wildcardVia(t.Type, t.Relation, map[string]bool{}); via != "" {
				c.errorf(a.Pos, "%s->%s walks relation %q, which reaches a wildcard through %s (%s); wildcards can't be used on the left side of an arrow", a.Left, a.Right, a.Left, t, via)
				bad = true
				continue
			}
			c.warnf(a.Pos, "%s->%s walks relation %q, which allows the subject set %s; the arrow goes to the %s object and ignores #%s", a.Left, a.Right, a.Left, t, t.Type, t.Relation)
		}
	}
	if bad {
		return
	}
	var missing []string
	for _, t := range left.Types {
		if c.s.defs[t.Type].members[a.Right] == nil && !slices.Contains(missing, t.Type) {
			missing = append(missing, t.Type)
		}
	}
	if len(missing) == len(typeNames(left.Types)) {
		c.errorf(a.RightPos, "%s->%s: none of the types of %q (%s) has a relation or permission %q", a.Left, a.Right, a.Left, strings.Join(missing, ", "), a.Right)
		return
	}
	for _, t := range missing {
		c.warnf(a.RightPos, "%s->%s grants nothing through %q, which has no %q", a.Left, a.Right, t, a.Right)
	}
}

func typeNames(ts []*TypeRef) []string {
	var out []string
	for _, t := range ts {
		if !slices.Contains(out, t.Type) {
			out = append(out, t.Type)
		}
	}
	return out
}

// wildcardVia returns the wildcard that relation typ#rel allows, directly or
// through the subject sets it allows, or "".
func (c *checker) wildcardVia(typ, rel string, seen map[string]bool) string {
	key := typ + "#" + rel
	if seen[key] {
		return ""
	}
	seen[key] = true
	info := c.s.defs[typ]
	if info == nil {
		return ""
	}
	m := info.members[rel]
	if m == nil || m.Kind != Relation {
		return ""
	}
	for _, t := range m.Types {
		switch {
		case t.Wildcard:
			return key + " allows " + t.String()
		case t.Relation != "":
			if via := c.wildcardVia(t.Type, t.Relation, seen); via != "" {
				return via
			}
		}
	}
	return ""
}

// cycles reports permissions that refer to themselves through members of the
// same object, which no relationship could ever satisfy.
func (c *checker) cycles(d *Definition) {
	info := c.s.defs[d.Name]
	if info == nil || info.def != d {
		return
	}
	const (
		unvisited = iota
		active
		done
	)
	state := map[string]int{}
	var path []string
	var visit func(m *Member) bool
	visit = func(m *Member) bool {
		switch state[m.Name] {
		case active:
			i := slices.Index(path, m.Name)
			cycle := append(slices.Clone(path[i:]), m.Name)
			first := info.members[path[i]]
			c.errorf(first.Pos, "permission %q refers to itself: %s", first.Name, strings.Join(cycle, " -> "))
			return true
		case done:
			return false
		}
		state[m.Name] = active
		path = append(path, m.Name)
		found := false
		if m.Kind == Permission {
			for _, name := range refs(m.Expr, nil) {
				if next := info.members[name]; next != nil && visit(next) {
					found = true
					break
				}
			}
		}
		path = path[:len(path)-1]
		state[m.Name] = done
		return found
	}
	for _, m := range d.Members {
		if state[m.Name] == unvisited {
			visit(m)
		}
	}
}

func refs(e Expr, out []string) []string {
	switch e := e.(type) {
	case *Union:
		for _, x := range e.Items {
			out = refs(x, out)
		}
	case *Intersect:
		for _, x := range e.Items {
			out = refs(x, out)
		}
	case *Exclude:
		out = refs(e.Base, out)
		out = refs(e.Sub, out)
	case *Ref:
		out = append(out, e.Name)
	}
	return out
}

func sortErrors(es Errors) {
	slices.SortStableFunc(es, func(a, b *Error) int {
		if n := cmp.Compare(a.Pos.Line, b.Pos.Line); n != 0 {
			return n
		}
		return cmp.Compare(a.Pos.Col, b.Pos.Col)
	})
}

// negativeCycles warns about permissions that can reach themselves through the
// right side of an exclusion, across objects. Such a permission has no defined
// value when relationships form that cycle.
func (c *checker) negativeCycles() {
	type edge struct {
		to  string
		neg bool
	}
	graph := map[string][]edge{}
	members := map[string]*Member{}
	var order []string
	for _, d := range c.s.File.Definitions {
		for _, m := range d.Members {
			key := d.Name + "#" + m.Name
			members[key] = m
			order = append(order, key)
			if m.Kind == Relation {
				for _, t := range m.Types {
					if t.Relation != "" {
						graph[key] = append(graph[key], edge{t.Type + "#" + t.Relation, false})
					}
				}
				continue
			}
			info := c.s.defs[d.Name]
			var walk func(e Expr, neg bool)
			walk = func(e Expr, neg bool) {
				switch e := e.(type) {
				case *Union:
					for _, x := range e.Items {
						walk(x, neg)
					}
				case *Intersect:
					for _, x := range e.Items {
						walk(x, neg)
					}
				case *Exclude:
					walk(e.Base, neg)
					walk(e.Sub, true)
				case *Ref:
					graph[key] = append(graph[key], edge{d.Name + "#" + e.Name, neg})
				case *Arrow:
					for _, t := range info.members[e.Left].Types {
						if c.s.defs[t.Type].members[e.Right] != nil {
							graph[key] = append(graph[key], edge{t.Type + "#" + e.Right, neg})
						}
					}
				}
			}
			walk(m.Expr, false)
		}
	}

	index, low, comp := map[string]int{}, map[string]int{}, map[string]int{}
	var stack []string
	onStack := map[string]bool{}
	next, ncomp := 0, 0
	var strong func(v string)
	strong = func(v string) {
		index[v], low[v] = next, next
		next++
		stack = append(stack, v)
		onStack[v] = true
		for _, e := range graph[v] {
			if _, seen := index[e.to]; !seen {
				strong(e.to)
				low[v] = min(low[v], low[e.to])
			} else if onStack[e.to] {
				low[v] = min(low[v], index[e.to])
			}
		}
		if low[v] == index[v] {
			for {
				w := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				onStack[w] = false
				comp[w] = ncomp
				if w == v {
					break
				}
			}
			ncomp++
		}
	}
	for _, v := range order {
		if _, seen := index[v]; !seen {
			strong(v)
		}
	}
	for _, v := range order {
		for _, e := range graph[v] {
			if e.neg && comp[e.to] == comp[v] {
				m := members[v]
				c.warnf(m.Pos, "permission %q can depend on itself through the right side of \"-\"; if relationships form that cycle, Check returns an error", m.Name)
				break
			}
		}
	}
}

// paramTypes are the caveat parameter types, with how many type arguments
// each takes.
var paramTypes = map[string]int{
	"int": 0, "uint": 0, "bool": 0, "string": 0, "double": 0, "bytes": 0,
	"duration": 0, "timestamp": 0, "ipaddress": 0, "any": 0, "list": 1, "map": 1,
}

func (c *checker) paramType(pos Pos, t *ParamType) bool {
	n, ok := paramTypes[t.Name]
	if !ok {
		c.errorf(pos, "unknown parameter type %q: use int, uint, bool, string, double, bytes, duration, timestamp, ipaddress, any, list<T> or map<T>", t.Name)
		return false
	}
	if len(t.Args) != n {
		c.errorf(pos, "%s takes %d type arguments, not %d", t.Name, n, len(t.Args))
		return false
	}
	for _, a := range t.Args {
		if !c.paramType(pos, a) {
			return false
		}
	}
	return true
}

// caveats checks each caveat's name and parameters, then compiles it.
func (c *checker) caveats() {
	for _, cv := range c.s.File.Caveats {
		if prev := c.s.caveats[cv.Name]; prev != nil {
			c.errorf(cv.Pos, "caveat %q is already defined at %s", cv.Name, prev.c.Pos)
			continue
		}
		if c.s.defs[cv.Name] != nil {
			c.errorf(cv.Pos, "caveat %q has the name of a definition", cv.Name)
			continue
		}
		ci := &caveatInfo{c: cv}
		c.s.caveats[cv.Name] = ci
		ok := true
		seen := map[string]bool{}
		for _, p := range cv.Params {
			if seen[p.Name] {
				c.errorf(p.Pos, "parameter %q is listed twice in caveat %s", p.Name, cv.Name)
				ok = false
			}
			seen[p.Name] = true
			ok = c.paramType(p.Pos, p.Type) && ok
		}
		if !ok {
			continue
		}
		if compileCaveat == nil {
			c.errs = append(c.errs, &Error{Pos: cv.Pos, Code: CodeNeedsCEL,
				Msg: fmt.Sprintf("caveat %s needs tupl's CEL engine, which this build leaves out", cv.Name)})
			continue
		}
		prog, errs := compileCaveat(cv)
		c.errs = append(c.errs, errs...)
		ci.prog = prog
	}
}
