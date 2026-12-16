package eval

import (
	"fmt"
	"strings"

	"github.com/chandanpasunoori/tupl/tuple"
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

// What an explanation lists, so that its size doesn't grow with the square
// of a long expression, or with how often a shared subtree appears in it.
const (
	// maxChildren caps the children listed under one node; the rest are
	// counted in More.
	maxChildren = 10
	// maxNodes caps the nodes of a whole explanation, counted each time a
	// shared subtree appears. The levels nearest the root are kept; what's
	// left out is counted in its parent's More.
	maxNodes = 10000
	// maxExprText caps the expression text of one node, in bytes; a longer
	// one ends in "…".
	maxExprText = 120
)

// Explanation is a tree that shows how a check was decided. For an allowed
// check it is a proof: one granting branch of each union, every branch of an
// intersection. For a denied one it shows where each path stopped.
type Explanation struct {
	Kind    Kind
	Allowed bool
	// Conditional, when not Allowed: neither allowed nor denied, as it rests
	// on a caveat the context leaves undecided, or one that failed; Note
	// says which.
	Conditional bool
	Object      tuple.Object // for permission, relation, self and cycle nodes
	Relation    string
	Expr        string // the expression of a permission or operator
	Tuple       string // for relationship and wildcard nodes
	Note        string
	Children    []*Explanation
	More        int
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

// bound copies the explanation, keeping at most budget nodes, breadth
// first. Each appearance of a shared subtree counts, so the copy is never
// bigger than budget however much the tree shares, and the copy costs no
// more than the nodes it keeps.
func bound(root *Explanation, budget int) *Explanation {
	if root == nil {
		return nil
	}
	cp := func(e *Explanation) *Explanation {
		c := *e
		c.Children = nil
		return &c
	}
	out := cp(root)
	budget--
	type pair struct{ from, to *Explanation }
	queue := []pair{{root, out}}
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		for _, c := range p.from.Children {
			if budget <= 0 {
				p.to.More++
				continue
			}
			budget--
			d := cp(c)
			p.to.Children = append(p.to.Children, d)
			queue = append(queue, pair{c, d})
		}
	}
	return out
}

// String renders the tree, one node per line.
func (e *Explanation) String() string {
	var b strings.Builder
	e.write(&b, "")
	return b.String()
}

func (e *Explanation) write(b *strings.Builder, indent string) {
	mark := "✗"
	switch {
	case e.Allowed:
		mark = "✓"
	case e.Conditional:
		mark = "?"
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
