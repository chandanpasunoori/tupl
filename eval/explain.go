package eval

import (
	"fmt"
	"strings"

	"example.com/zbar/tuple"
)

// Kind is what an explanation node stands for.
type Kind string

const (
	KindPermission   Kind = "permission"   // object#permission and its expression
	KindRelation     Kind = "relation"     // object#relation
	KindUnion        Kind = "union"        // a + b
	KindIntersection Kind = "intersection" // a & b
	KindExclusion    Kind = "exclusion"    // a - b
	KindArrow        Kind = "arrow"        // a->b
	KindNil          Kind = "nil"
	KindTuple        Kind = "relationship" // a stored relationship
	KindWildcard     Kind = "wildcard"     // a stored type:* relationship
	KindSelf         Kind = "self"         // the subject is this object#relation
	KindCycle        Kind = "cycle"        // already being evaluated higher up
	KindFixpoint     Kind = "fixpoint"     // solved by the fixpoint solver
)

// maxChildren caps the children listed under one node; the rest are counted
// in More.
const maxChildren = 10

// Explanation is a tree that shows how a check was decided. For an allowed
// check it is a proof: one granting branch of each union, every branch of an
// intersection. For a denied one it shows where each path stopped.
type Explanation struct {
	Kind     Kind
	Allowed  bool
	Object   tuple.Object // for permission, relation, self and cycle nodes
	Relation string
	Expr     string // the expression of a permission or operator
	Tuple    string // for relationship and wildcard nodes
	Note     string
	Children []*Explanation
	More     int
}

func (e *Explanation) add(child *Explanation) {
	if e == nil || child == nil {
		return
	}
	if len(e.Children) >= maxChildren {
		e.More++
		return
	}
	e.Children = append(e.Children, child)
}

// String renders the tree, one node per line.
func (e *Explanation) String() string {
	var b strings.Builder
	e.write(&b, "")
	return b.String()
}

func (e *Explanation) write(b *strings.Builder, indent string) {
	mark := "✗"
	if e.Allowed {
		mark = "✓"
	}
	b.WriteString(indent + mark + " " + e.label())
	if e.Note != "" {
		b.WriteString(" (" + e.Note + ")")
	}
	b.WriteString("\n")
	for _, c := range e.Children {
		c.write(b, indent+"  ")
	}
	if e.More > 0 {
		fmt.Fprintf(b, "%s  … %d more\n", indent, e.More)
	}
}

func (e *Explanation) label() string {
	switch e.Kind {
	case KindPermission:
		return e.Object.String() + "#" + e.Relation + " = " + e.Expr
	case KindRelation, KindFixpoint:
		return e.Object.String() + "#" + e.Relation
	case KindSelf:
		return e.Object.String() + "#" + e.Relation + " is the subject"
	case KindCycle:
		return e.Object.String() + "#" + e.Relation
	case KindTuple, KindWildcard:
		return e.Tuple
	}
	return e.Expr
}
