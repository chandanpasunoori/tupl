// Package schema parses, formats and type-checks tupl schemas.
//
// The language follows SpiceDB's: definitions hold relations, which list the
// subject types they allow, and permissions, which combine relations with
// union (+), intersection (&), exclusion (-) and arrows (->). Comments are kept,
// so formatting never drops them. See docs/schema.md.
package schema

import (
	"fmt"
	"strings"
)

// Pos is a 1-based line and column (in characters).
type Pos struct {
	Line int
	Col  int
}

func (p Pos) String() string { return fmt.Sprintf("%d:%d", p.Line, p.Col) }

// Error is a parse or type error at a position.
type Error struct {
	Pos Pos
	Msg string
	// Code names a kind of problem a program may act on; empty for most.
	Code string
}

// CodeNeedsCEL marks a caveat in a schema loaded by a build of tupl that
// leaves out the CEL engine, such as the browser playground's default one.
const CodeNeedsCEL = "needs-cel"

func (e *Error) Error() string { return e.Pos.String() + ": " + e.Msg }

// Errors is a list of errors, sorted by position.
type Errors []*Error

func (es Errors) Error() string {
	lines := make([]string, len(es))
	for i, e := range es {
		lines[i] = e.Error()
	}
	return strings.Join(lines, "\n")
}

// File is a parsed schema.
//
// Comment lists hold each comment's source text. An empty string stands for a
// blank line, so formatting keeps paragraph breaks.
type File struct {
	// UseExpiration is set by "use expiration" at the top, which a relation
	// needs before it can allow "type with expiration".
	UseExpiration bool
	// Caveats are the named conditions relationships may hold under.
	Caveats     []*Caveat
	Definitions []*Definition
	EndComments []string
	warnings    Errors
}

// Definition is an object type and its relations and permissions.
type Definition struct {
	Name     string
	Members  []*Member
	Pos      Pos
	Comments []string // before the definition
	Trailing []string // on the line of the closing brace
	End      []string // after the last member, before the closing brace
}

// Kind tells relations from permissions.
type Kind int

const (
	Relation Kind = iota
	Permission
)

func (k Kind) String() string {
	if k == Permission {
		return "permission"
	}
	return "relation"
}

// Member is a relation or a permission.
type Member struct {
	Kind     Kind
	Name     string
	Types    []*TypeRef // relations: the subject types allowed
	Expr     Expr       // permissions: how the permission is computed
	Pos      Pos
	Comments []string
	Trailing []string
}

// TypeRef is one allowed subject type: user, user:* or team#member, each
// optionally "with expiration".
type TypeRef struct {
	Type     string
	Relation string
	Wildcard bool
	// Expiration means the type is allowed only on relationships that
	// expire, and the plain type only on those that don't.
	Expiration bool
	// Caveat, when set, means the type is allowed only on relationships
	// under that caveat, as Expiration does for expirations.
	Caveat string
	Pos    Pos
}

func (t *TypeRef) String() string {
	s := t.Type
	switch {
	case t.Wildcard:
		s += ":*"
	case t.Relation != "":
		s += "#" + t.Relation
	}
	switch {
	case t.Caveat != "" && t.Expiration:
		s += " with " + t.Caveat + " and expiration"
	case t.Caveat != "":
		s += " with " + t.Caveat
	case t.Expiration:
		s += " with expiration"
	}
	return s
}

// Caveat is a named condition: typed parameters, and a CEL expression over
// them that decides whether a relationship under it counts.
type Caveat struct {
	Name   string
	Params []*Param
	// Expr is the CEL expression as written, trimmed, and ExprPos where it
	// starts in the source.
	Expr     string
	ExprPos  Pos
	Pos      Pos
	Comments []string
}

// Param is one of a caveat's parameters.
type Param struct {
	Name string
	Type *ParamType
	Pos  Pos
}

// ParamType is a parameter's type: int, uint, bool, string, double, bytes,
// duration, timestamp, ipaddress or any, or list<T> or map<T>, whose keys
// are strings.
type ParamType struct {
	Name string
	Args []*ParamType
}

func (t *ParamType) String() string {
	if len(t.Args) == 0 {
		return t.Name
	}
	args := make([]string, len(t.Args))
	for i, a := range t.Args {
		args[i] = a.String()
	}
	return t.Name + "<" + strings.Join(args, ", ") + ">"
}

// Expr is a permission expression: *Union, *Intersect, *Exclude, *Ref, *Arrow
// or *Nil.
type Expr interface {
	Position() Pos
	expr()
}

// Union is a + b + ...
type Union struct {
	Items []Expr
	Pos   Pos
}

// Intersect is a & b & ...
type Intersect struct {
	Items []Expr
	Pos   Pos
}

// Exclude is Base - Sub.
type Exclude struct {
	Base Expr
	Sub  Expr
	Pos  Pos
}

// Ref names a relation or permission on the same definition.
type Ref struct {
	Name string
	Pos  Pos
}

// Arrow is Left->Right: Right evaluated on each object that Left points to.
type Arrow struct {
	Left     string
	Right    string
	Pos      Pos
	RightPos Pos
}

// Nil is the empty set.
type Nil struct {
	Pos Pos
}

func (e *Union) Position() Pos     { return e.Pos }
func (e *Intersect) Position() Pos { return e.Pos }
func (e *Exclude) Position() Pos   { return e.Pos }
func (e *Ref) Position() Pos       { return e.Pos }
func (e *Arrow) Position() Pos     { return e.Pos }
func (e *Nil) Position() Pos       { return e.Pos }

func (*Union) expr()     {}
func (*Intersect) expr() {}
func (*Exclude) expr()   {}
func (*Ref) expr()       {}
func (*Arrow) expr()     {}
func (*Nil) expr()       {}
