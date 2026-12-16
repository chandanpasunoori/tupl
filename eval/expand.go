package eval

import (
	"context"
	"fmt"
	"strings"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/schema"
	"github.com/chandanpasunoori/tupl/tuple"
)

// Tree is the expansion of a relation or permission. A relation is a leaf
// listing its stored subjects (subject sets are listed, not expanded). A
// permission has one child, its expression; operators have their operands as
// children, and an arrow has one child per object it reaches.
type Tree struct {
	Kind     Kind
	Object   tuple.Object
	Relation string
	Expr     string
	Subjects []tuple.Subject
	Children []*Tree
}

// Expand returns the tree of obj#rel. Children are in expression order and
// subjects and arrow targets in key order.
func (e *Evaluator) Expand(ctx context.Context, obj tuple.Object, rel string) (*Tree, error) {
	if err := obj.Validate(); err != nil {
		return nil, datastore.Invalid("object %s: %v", obj, err)
	}
	if e.schema.Member(obj.Type, rel) == nil {
		return nil, datastore.Invalid("%q has no relation or permission %q", obj.Type, rel)
	}
	x := &expander{e: e, ctx: ctx, path: map[node]int{}}
	t, err := x.node(node{obj, rel})
	if err != nil {
		return nil, fmt.Errorf("expand %s#%s: %w", obj, rel, err)
	}
	return t, nil
}

// maxTreeNodes caps the operator and permission nodes of an expansion.
// Unlike an explanation, a tree has nowhere to say what it left out, so an
// expansion past it fails instead.
const maxTreeNodes = 100000

type expander struct {
	check
	nodes int
}

func (x *expander) node(n node) (*Tree, error) {
	if _, ok := x.path[n]; ok {
		return &Tree{Kind: KindCycle, Object: n.obj, Relation: n.rel}, nil
	}
	if err := x.ctx.Err(); err != nil {
		return nil, err
	}
	if len(x.stack) >= x.e.opts.MaxDepth {
		return nil, fmt.Errorf("%w (%d) at %s, path %s", ErrMaxDepth, x.e.opts.MaxDepth, n, x.pathString())
	}
	if x.work++; x.work > x.e.opts.MaxWork {
		return nil, fmt.Errorf("%w: visited more than %d nodes", ErrMaxWork, x.e.opts.MaxWork)
	}
	x.path[n] = len(x.stack) + 1
	x.stack = append(x.stack, n)
	defer func() {
		delete(x.path, n)
		x.stack = x.stack[:len(x.stack)-1]
	}()
	m := x.e.schema.Member(n.obj.Type, n.rel)
	if m.Kind == schema.Relation {
		subs, err := x.subjectsOf(n, nil)
		if err != nil {
			return nil, err
		}
		t := &Tree{Kind: KindRelation, Object: n.obj, Relation: n.rel}
		for _, s := range subs {
			if m.Allows(s) {
				t.Subjects = append(t.Subjects, s)
			}
		}
		return t, nil
	}
	child, err := x.expr(n, m.Expr)
	if err != nil {
		return nil, err
	}
	if err := x.grow(); err != nil {
		return nil, err
	}
	return &Tree{Kind: KindPermission, Object: n.obj, Relation: n.rel, Expr: schema.FormatExprShort(m.Expr, maxExprText), Children: []*Tree{child}}, nil
}

// grow counts a node of the tree, and fails past maxTreeNodes.
func (x *expander) grow() error {
	if x.nodes++; x.nodes > maxTreeNodes {
		return fmt.Errorf("%w: the tree has more than %d nodes; expand a narrower relation", ErrMaxWork, maxTreeNodes)
	}
	return nil
}

func (x *expander) expr(n node, e schema.Expr) (*Tree, error) {
	if _, ok := e.(*schema.Ref); !ok {
		if err := x.grow(); err != nil {
			return nil, err
		}
	}
	t := &Tree{Expr: schema.FormatExprShort(e, maxExprText)}
	var items []schema.Expr
	switch e := e.(type) {
	case *schema.Ref:
		return x.node(node{n.obj, e.Name})
	case *schema.Nil:
		t.Kind = KindNil
		return t, nil
	case *schema.Union:
		t.Kind, items = KindUnion, e.Items
	case *schema.Intersect:
		t.Kind, items = KindIntersection, e.Items
	case *schema.Exclude:
		t.Kind, items = KindExclusion, []schema.Expr{e.Base, e.Sub}
	case *schema.Arrow:
		t.Kind = KindArrow
		left := x.e.schema.Member(n.obj.Type, e.Left)
		subs, err := x.subjectsOf(node{n.obj, e.Left}, nil)
		if err != nil {
			return nil, err
		}
		seen := map[tuple.Object]bool{}
		for _, s := range subs {
			if !left.Allows(s) || seen[s.Object()] || x.e.schema.Member(s.Type, e.Right) == nil {
				continue
			}
			seen[s.Object()] = true
			child, err := x.node(node{s.Object(), e.Right})
			if err != nil {
				return nil, err
			}
			t.Children = append(t.Children, child)
		}
		return t, nil
	default:
		return nil, fmt.Errorf("unknown expression %T", e)
	}
	for _, item := range items {
		child, err := x.expr(n, item)
		if err != nil {
			return nil, err
		}
		t.Children = append(t.Children, child)
	}
	return t, nil
}

// String renders the tree, one node per line.
func (t *Tree) String() string {
	var b strings.Builder
	t.write(&b, "")
	return b.String()
}

func (t *Tree) write(b *strings.Builder, indent string) {
	b.WriteString(indent)
	switch t.Kind {
	case KindRelation:
		subs := make([]string, len(t.Subjects))
		for i, s := range t.Subjects {
			subs[i] = s.String()
		}
		fmt.Fprintf(b, "%s#%s: [%s]\n", t.Object, t.Relation, strings.Join(subs, ", "))
	case KindPermission:
		fmt.Fprintf(b, "%s#%s = %s\n", t.Object, t.Relation, t.Expr)
	case KindCycle:
		fmt.Fprintf(b, "%s#%s (cycle)\n", t.Object, t.Relation)
	default:
		fmt.Fprintf(b, "%s: %s\n", t.Kind, t.Expr)
	}
	for _, c := range t.Children {
		c.write(b, indent+"  ")
	}
}
