package schema

import (
	"errors"
	"fmt"
	"strings"

	"github.com/chandanpasunoori/tupl/tuple"
)

// Parse parses a schema. It stops at the first syntax error.
func Parse(src string) (*File, error) {
	toks, comments, lexErr := lex(src)
	p := &parser{toks: toks, comments: comments, grouped: map[Expr]bool{}}
	f, err := p.file()
	if lexErr != nil {
		// The parser stops at the token before a lexing error, so a construct
		// that isn't supported yet is reported as such, not as a bad character.
		var pe *Error
		if errors.As(err, &pe) && before(pe.Pos, lexErr.Pos) {
			return nil, err
		}
		return nil, lexErr
	}
	if err != nil {
		return nil, err
	}
	f.warnings = p.warnings
	return f, nil
}

func before(a, b Pos) bool {
	return a.Line < b.Line || a.Line == b.Line && a.Col < b.Col
}

// Limits on one permission's expression. Real schemas come nowhere near
// them. They keep a schema from making the parser recurse without end, and
// keep the work of checking, formatting and explaining it bounded. The lexer
// enforces the depth, so a schema of nothing but "(" stops after 33 tokens.
const (
	MaxExprDepth = 32  // parentheses inside parentheses
	MaxExprTerms = 256 // relations, arrows and nils
)

type parser struct {
	toks     []token
	i        int
	comments []comment
	ci       int
	lastLine int
	grouped  map[Expr]bool
	warnings Errors
	terms    int // in the expression being parsed
}

func (p *parser) cur() token { return p.toks[p.i] }

func (p *parser) next() token {
	t := p.toks[p.i]
	if t.kind != tEOF {
		p.i++
	}
	p.lastLine = t.pos.Line
	return t
}

func (p *parser) isPunct(s string) bool {
	t := p.cur()
	return t.kind == tPunct && t.text == s
}

func (p *parser) isKeyword(s string) bool {
	t := p.cur()
	return t.kind == tKeyword && t.text == s
}

func describe(t token) string {
	switch t.kind {
	case tEOF:
		return "end of file"
	case tIdent:
		return fmt.Sprintf("name %q", t.text)
	case tKeyword:
		return fmt.Sprintf("keyword %q", t.text)
	}
	return fmt.Sprintf("%q", t.text)
}

func errAt(t token, format string, args ...any) error {
	return &Error{Pos: t.pos, Msg: fmt.Sprintf(format, args...)}
}

func (p *parser) expectPunct(s string) (token, error) {
	t := p.cur()
	if t.kind != tPunct || t.text != s {
		return t, errAt(t, "expected %q, found %s", s, describe(t))
	}
	return p.next(), nil
}

func (p *parser) expectName(what string) (token, error) {
	t := p.cur()
	if t.kind == tKeyword {
		return t, errAt(t, "expected %s, found keyword %q (keywords can't be used as names)", what, t.text)
	}
	if t.kind != tIdent {
		return t, errAt(t, "expected %s, found %s", what, describe(t))
	}
	if !tuple.IsName(t.text) {
		return t, errAt(t, "%q is not a valid name: use lowercase letters, digits and _, starting with a letter, at most 64 characters", t.text)
	}
	return p.next(), nil
}

func (p *parser) expectType() (token, error) {
	t := p.cur()
	if t.kind == tKeyword {
		return t, errAt(t, "expected a type name, found keyword %q", t.text)
	}
	if t.kind != tIdent {
		return t, errAt(t, "expected a type name, found %s", describe(t))
	}
	if err := tuple.ValidateType(t.text); err != nil {
		return t, errAt(t, "%v", err)
	}
	return p.next(), nil
}

// leading takes the comments that start before off. prev is the line the
// previous element ended on; line is the line of the element that follows,
// or 0 when the comments close a block. Blank lines become "".
func (p *parser) leading(off, prev, line int, first bool) []string {
	var out []string
	for p.ci < len(p.comments) && p.comments[p.ci].off < off {
		c := p.comments[p.ci]
		if c.pos.Line > prev+1 {
			out = append(out, "")
		}
		out = append(out, c.text)
		prev = c.endLine
		p.ci++
	}
	if line > prev+1 {
		out = append(out, "")
	}
	if first && len(out) > 0 && out[0] == "" {
		out = out[1:]
	}
	if line == 0 && len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// inner takes comments inside an element, before off.
func (p *parser) inner(off int) []string {
	var out []string
	for p.ci < len(p.comments) && p.comments[p.ci].off < off {
		out = append(out, p.comments[p.ci].text)
		p.ci++
	}
	return out
}

// trailing takes the comments that start on line.
func (p *parser) trailing(line int) []string {
	var out []string
	for p.ci < len(p.comments) && p.comments[p.ci].pos.Line == line {
		c := p.comments[p.ci]
		out = append(out, c.text)
		p.lastLine = c.endLine
		p.ci++
	}
	return out
}

func (p *parser) file() (*File, error) {
	f := &File{}
	for {
		t := p.cur()
		switch {
		case t.kind == tEOF:
			f.EndComments = p.leading(t.off+1, p.lastLine, 0, len(f.Definitions) == 0)
			return f, nil
		case p.isKeyword("definition"):
			d, err := p.definition()
			if err != nil {
				return nil, err
			}
			f.Definitions = append(f.Definitions, d)
		case p.isKeyword("caveat"):
			c, err := p.caveat()
			if err != nil {
				return nil, err
			}
			f.Caveats = append(f.Caveats, c)
		case p.isKeyword("use"):
			p.next()
			n := p.cur()
			if n.kind != tIdent || n.text != "expiration" {
				return nil, errAt(n, "expected \"expiration\" after \"use\", found %s: use expiration is the only directive", describe(n))
			}
			if len(f.Definitions) > 0 {
				return nil, errAt(t, "\"use expiration\" must come before the first definition")
			}
			if f.UseExpiration {
				return nil, errAt(t, "\"use expiration\" is given twice")
			}
			p.next()
			f.UseExpiration = true
		case p.isKeyword("import"), p.isKeyword("partial"):
			return nil, errAt(t, "%q is not supported yet", t.text)
		default:
			return nil, errAt(t, "expected \"definition\", found %s", describe(t))
		}
	}
}

func (p *parser) definition() (*Definition, error) {
	kw := p.cur()
	d := &Definition{Pos: kw.pos}
	d.Comments = p.leading(kw.off, p.lastLine, kw.pos.Line, true)
	p.next()
	name, err := p.expectType()
	if err != nil {
		return nil, err
	}
	d.Name = name.text
	open, err := p.expectPunct("{")
	if err != nil {
		return nil, err
	}
	d.Comments = append(d.Comments, p.inner(open.off)...)
	for {
		t := p.cur()
		switch {
		case p.isPunct("}"):
			d.End = p.leading(t.off, p.lastLine, 0, len(d.Members) == 0)
			p.next()
			d.Trailing = p.trailing(t.pos.Line)
			return d, nil
		case p.isKeyword("relation"), p.isKeyword("permission"):
			m, err := p.member(len(d.Members) == 0)
			if err != nil {
				return nil, err
			}
			d.Members = append(d.Members, m)
		case t.kind == tEOF:
			return nil, errAt(t, "definition %q is missing its closing \"}\"", d.Name)
		default:
			return nil, errAt(t, "expected \"relation\", \"permission\" or \"}\", found %s", describe(t))
		}
	}
}

func (p *parser) member(first bool) (*Member, error) {
	kw := p.cur()
	m := &Member{Pos: kw.pos}
	m.Comments = p.leading(kw.off, p.lastLine, kw.pos.Line, first)
	p.next()
	name, err := p.expectName("a " + kw.text + " name")
	if err != nil {
		return nil, err
	}
	m.Name = name.text
	if kw.text == "relation" {
		m.Kind = Relation
		if _, err := p.expectPunct(":"); err != nil {
			return nil, err
		}
		for {
			ref, err := p.typeRef()
			if err != nil {
				return nil, err
			}
			m.Types = append(m.Types, ref)
			if !p.isPunct("|") {
				break
			}
			p.next()
		}
	} else {
		m.Kind = Permission
		if p.isPunct(":") {
			return nil, errAt(p.cur(), "permissions are defined with \"=\", not \":\"")
		}
		if _, err := p.expectPunct("="); err != nil {
			return nil, err
		}
		p.terms = 0
		e, err := p.exclude()
		if err != nil {
			return nil, err
		}
		m.Expr = e
		if p.mixed(e) {
			p.warnings = append(p.warnings, &Error{Pos: m.Pos, Msg: fmt.Sprintf(
				"permission %q mixes operators without parentheses; it means %s", m.Name, FormatExpr(e))})
		}
	}
	last := p.toks[p.i-1]
	m.Comments = append(m.Comments, p.inner(last.end)...)
	m.Trailing = p.trailing(last.pos.Line)
	return m, nil
}

func (p *parser) typeRef() (*TypeRef, error) {
	t, err := p.expectType()
	if err != nil {
		return nil, err
	}
	ref := &TypeRef{Type: t.text, Pos: t.pos}
	switch {
	case p.isPunct(":"):
		p.next()
		if _, err := p.expectPunct("*"); err != nil {
			return nil, err
		}
		ref.Wildcard = true
	case p.isPunct("#"):
		p.next()
		if p.isPunct(".") {
			for range 3 {
				if _, err := p.expectPunct("."); err != nil {
					return nil, err
				}
			}
			break
		}
		rel, err := p.expectName("a relation name after #")
		if err != nil {
			return nil, err
		}
		ref.Relation = rel.text
	}
	if p.isKeyword("with") {
		p.next()
		// "with" names a caveat, expiration, or both joined by "and", in
		// either order.
		for {
			n := p.cur()
			if n.kind != tIdent {
				return nil, errAt(n, "expected a caveat name or expiration after %q, found %s", "with", describe(n))
			}
			switch {
			case n.text == "expiration" && !ref.Expiration:
				ref.Expiration = true
			case n.text == "expiration":
				return nil, errAt(n, "expiration is given twice")
			case ref.Caveat != "":
				return nil, errAt(n, "%s and %s: a type takes at most one caveat", ref.Caveat, n.text)
			default:
				if err := tuple.ValidateType(n.text); err != nil {
					return nil, errAt(n, "caveat %v", err)
				}
				ref.Caveat = n.text
			}
			p.next()
			if c := p.cur(); c.kind != tIdent || c.text != "and" {
				break
			}
			p.next()
		}
	}
	return ref, nil
}

// Precedence follows SpiceDB: -> binds tightest, then +, then &, then -.
// All binary operators are left-associative.
func (p *parser) exclude() (Expr, error) {
	e, err := p.intersect()
	if err != nil {
		return nil, err
	}
	for p.isPunct("-") {
		op := p.next()
		sub, err := p.intersect()
		if err != nil {
			return nil, err
		}
		e = &Exclude{Base: e, Sub: sub, Pos: op.pos}
	}
	return e, nil
}

func (p *parser) intersect() (Expr, error) {
	first, err := p.union()
	if err != nil {
		return nil, err
	}
	if !p.isPunct("&") {
		return first, nil
	}
	x := &Intersect{Pos: first.Position()}
	x.Items = appendFlat(x.Items, first, false)
	for p.isPunct("&") {
		p.next()
		e, err := p.union()
		if err != nil {
			return nil, err
		}
		x.Items = appendFlat(x.Items, e, false)
	}
	return x, nil
}

func (p *parser) union() (Expr, error) {
	first, err := p.arrow()
	if err != nil {
		return nil, err
	}
	if !p.isPunct("+") {
		return first, nil
	}
	u := &Union{Pos: first.Position()}
	u.Items = appendFlat(u.Items, first, true)
	for p.isPunct("+") {
		p.next()
		e, err := p.arrow()
		if err != nil {
			return nil, err
		}
		u.Items = appendFlat(u.Items, e, true)
	}
	return u, nil
}

func appendFlat(items []Expr, e Expr, union bool) []Expr {
	if u, ok := e.(*Union); ok && union {
		return append(items, u.Items...)
	}
	if x, ok := e.(*Intersect); ok && !union {
		return append(items, x.Items...)
	}
	return append(items, e)
}

// mixed reports whether e nests different operators without parentheses.
func (p *parser) mixed(e Expr) bool {
	var kids []Expr
	switch e := e.(type) {
	case *Union:
		kids = e.Items
	case *Intersect:
		kids = e.Items
	case *Exclude:
		kids = []Expr{e.Base, e.Sub}
	default:
		return false
	}
	for _, k := range kids {
		if isBinary(k) && !p.grouped[k] && !sameOp(e, k) {
			return true
		}
		if p.mixed(k) {
			return true
		}
	}
	return false
}

func isBinary(e Expr) bool {
	switch e.(type) {
	case *Union, *Intersect, *Exclude:
		return true
	}
	return false
}

func sameOp(a, b Expr) bool {
	switch a.(type) {
	case *Union:
		_, ok := b.(*Union)
		return ok
	case *Intersect:
		_, ok := b.(*Intersect)
		return ok
	case *Exclude:
		_, ok := b.(*Exclude)
		return ok
	}
	return false
}

func (p *parser) arrow() (Expr, error) {
	t := p.cur()
	if t.kind == tIdent || p.isKeyword("nil") {
		if p.terms++; p.terms > MaxExprTerms {
			return nil, errAt(t, "the expression has more than %d terms; split it into permissions that use each other", MaxExprTerms)
		}
	}
	switch {
	case p.isPunct("("):
		p.next()
		e, err := p.exclude()
		if err != nil {
			return nil, err
		}
		if _, err := p.expectPunct(")"); err != nil {
			return nil, err
		}
		p.grouped[e] = true
		if p.isPunct("->") {
			return nil, errAt(p.cur(), "the left side of -> must be a relation name, not an expression")
		}
		return e, nil
	case p.isKeyword("nil"):
		p.next()
		if p.isPunct("->") {
			return nil, errAt(p.cur(), "the left side of -> must be a relation name, not nil")
		}
		return &Nil{Pos: t.pos}, nil
	case t.kind == tIdent:
		name, err := p.expectName("a relation or permission name")
		if err != nil {
			return nil, err
		}
		if p.isPunct(".") {
			dot := p.next()
			if n := p.cur(); n.kind == tIdent && (n.text == "any" || n.text == "all") {
				return nil, errAt(dot, "arrow functions (.any, .all) are not supported yet; use %s->name", name.text)
			}
			return nil, errAt(dot, "unexpected \".\"")
		}
		if !p.isPunct("->") {
			return &Ref{Name: name.text, Pos: name.pos}, nil
		}
		p.next()
		right, err := p.expectName("a relation or permission name after ->")
		if err != nil {
			return nil, err
		}
		if p.isPunct("->") {
			return nil, errAt(p.cur(), "nested arrows (a->b->c) are not supported yet; point the arrow at a permission on the next type instead")
		}
		if p.isPunct(".") {
			return nil, errAt(p.cur(), "unexpected \".\"")
		}
		return &Arrow{Left: name.text, Right: right.text, Pos: name.pos, RightPos: right.pos}, nil
	case t.kind == tKeyword && (t.text == "relation" || t.text == "permission" || t.text == "definition"):
		return nil, errAt(t, "expected an expression, found %q", t.text)
	}
	return nil, errAt(t, "expected a relation, permission, nil or \"(\", found %s", describe(t))
}

// MaxCaveatExprBytes bounds a caveat's CEL expression.
const MaxCaveatExprBytes = 4096

// caveat parses caveat name(param type, ...) { expression }.
func (p *parser) caveat() (*Caveat, error) {
	kw := p.cur()
	c := &Caveat{Pos: kw.pos}
	c.Comments = p.leading(kw.off, p.lastLine, kw.pos.Line, true)
	p.next()
	name, err := p.expectType()
	if err != nil {
		return nil, err
	}
	c.Name = name.text
	if _, err := p.expectPunct("("); err != nil {
		return nil, err
	}
	for !p.isPunct(")") {
		if len(c.Params) > 0 {
			if _, err := p.expectPunct(","); err != nil {
				return nil, err
			}
		}
		pn, err := p.expectName("a parameter name")
		if err != nil {
			return nil, err
		}
		pt, err := p.paramType()
		if err != nil {
			return nil, err
		}
		c.Params = append(c.Params, &Param{Name: pn.text, Type: pt, Pos: pn.pos})
	}
	p.next()
	if _, err := p.expectPunct("{"); err != nil {
		return nil, err
	}
	body := p.cur()
	if body.kind != tCEL {
		return nil, errAt(body, "expected the caveat's CEL expression, found %s", describe(body))
	}
	p.next()
	if _, err := p.expectPunct("}"); err != nil {
		return nil, err
	}
	c.Expr = strings.TrimSpace(body.text)
	if len(c.Expr) > MaxCaveatExprBytes {
		return nil, errAt(body, "caveat %s's expression has %d bytes; the limit is %d", c.Name, len(c.Expr), MaxCaveatExprBytes)
	}
	if c.Expr == "" {
		return nil, errAt(body, "caveat %s has no expression", c.Name)
	}
	// Point at the expression's first character, past leading space.
	c.ExprPos = body.pos
	for _, ch := range body.text[:len(body.text)-len(strings.TrimLeft(body.text, " \t\r\n"))] {
		if ch == '\n' {
			c.ExprPos.Line++
			c.ExprPos.Col = 1
		} else {
			c.ExprPos.Col++
		}
	}
	return c, nil
}

// paramType parses a type: a name, or list<T> or map<T>.
func (p *parser) paramType() (*ParamType, error) {
	n := p.cur()
	if n.kind != tIdent {
		return nil, errAt(n, "expected a parameter type, found %s", describe(n))
	}
	p.next()
	t := &ParamType{Name: n.text}
	if p.isPunct("<") {
		p.next()
		for {
			a, err := p.paramType()
			if err != nil {
				return nil, err
			}
			t.Args = append(t.Args, a)
			if !p.isPunct(",") {
				break
			}
			p.next()
		}
		if _, err := p.expectPunct(">"); err != nil {
			return nil, err
		}
	}
	return t, nil
}
