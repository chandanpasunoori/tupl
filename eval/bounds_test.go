package eval

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/chandanpasunoori/zbar/schema"
)

// count is the nodes of an explanation, each appearance of a shared
// subtree counted, as a reply would carry them.
func count(e *Explanation) int {
	n := 1
	for _, c := range e.Children {
		n += count(c)
	}
	return n
}

// The longest exclusion chain a schema may hold explains quickly and in a
// size that grows with it, not with its square.
func TestLongChainExplainsSmall(t *testing.T) {
	chain := "viewer" + strings.Repeat(" - viewer", schema.MaxExprTerms-1)
	e := newEnv(t, "definition user {}\ndefinition doc {\n relation viewer: user\n permission view = "+chain+"\n}",
		"doc:d#viewer@user:alice")
	for _, who := range []string{"alice", "bob"} {
		start := time.Now()
		_, exp, err := e.evaluator().Explain(context.Background(), req("doc:d#view@user:"+who))
		if err != nil {
			t.Fatal(err)
		}
		text := exp.String()
		if took := time.Since(start); took > 100*time.Millisecond {
			t.Errorf("%s: %v to explain", who, took)
		}
		if len(text) > 1<<20 {
			t.Errorf("%s: %d bytes of explanation", who, len(text))
		}
		var long int
		var walk func(*Explanation)
		walk = func(x *Explanation) {
			long = max(long, len(x.Expr))
			for _, c := range x.Children {
				walk(c)
			}
		}
		walk(exp)
		if long > maxExprText+len("…") {
			t.Errorf("%s: a node's expression is %d bytes", who, long)
		}
	}
}

// Shared subtrees: each folder is evaluated once, but its explanation
// appears under every folder that points at it. Ten folders on each of five
// levels, each pointing at all ten below, would print over 100,000 nodes;
// the explanation keeps 10,000 and counts the rest.
func TestSharedSubtreesAreCounted(t *testing.T) {
	const width, levels = 10, 5
	var rels []string
	for l := range levels - 1 {
		for i := range width {
			for j := range width {
				rels = append(rels, fmt.Sprintf("folder:f%d_%d#parent@folder:f%d_%d", l, i, l+1, j))
			}
		}
	}
	for i := range width {
		rels = append(rels, fmt.Sprintf("doc:d#parent@folder:f0_%d", i))
	}
	e := newEnv(t, `definition user {}
definition folder {
 relation parent: folder
 relation viewer: user
 permission view = viewer + parent->view
}
definition doc {
 relation parent: folder
 permission view = parent->view
}`, rels...)
	start := time.Now()
	ok, exp, err := e.evaluator().Explain(context.Background(), req("doc:d#view@user:alice"))
	if err != nil || ok != Denied {
		t.Fatalf("%v %v", ok, err)
	}
	if n := count(exp); n > maxNodes {
		t.Errorf("%d nodes", n)
	}
	var more int
	var walk func(*Explanation)
	walk = func(x *Explanation) {
		more += x.More
		for _, c := range x.Children {
			walk(c)
		}
	}
	walk(exp)
	if more == 0 {
		t.Error("nothing was counted as left out")
	}
	if lines := strings.Count(exp.String(), "\n"); lines > maxNodes*2 {
		t.Errorf("%d lines", lines)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("%v", took)
	}
}

func TestBound(t *testing.T) {
	leaf := &Explanation{Kind: KindTuple, Tuple: "x"}
	shared := &Explanation{Kind: KindUnion, Children: []*Explanation{leaf, leaf, leaf}}
	root := &Explanation{Kind: KindPermission, Children: []*Explanation{shared, shared}, More: 2}
	got := bound(root, 4)
	if count(got) != 4 || got.More != 2 || len(got.Children) != 2 || len(got.Children[0].Children) != 1 || got.Children[0].More != 2 || got.Children[1].More != 3 {
		t.Errorf("%s", got)
	}
	if count(root) != 9 || root.More != 2 || shared.More != 0 {
		t.Error("bound changed what it copied")
	}
	if bound(root, 100).String() != root.String() {
		t.Error("under the budget the copy is the same")
	}
	if bound(nil, 5) != nil {
		t.Error("nil")
	}
}

// Expand's expression text is capped too, and a tree past its node limit
// fails rather than growing without end.
func TestExpandBounds(t *testing.T) {
	chain := "viewer" + strings.Repeat(" - viewer", schema.MaxExprTerms-1)
	e := newEnv(t, "definition user {}\ndefinition doc {\n relation viewer: user\n permission view = "+chain+"\n}",
		"doc:d#viewer@user:alice")
	tree, err := e.evaluator().Expand(context.Background(), req("doc:d#view@user:x").Resource, "view")
	if err != nil {
		t.Fatal(err)
	}
	if len(tree.Expr) > maxExprText+len("…") || len(tree.String()) > 1<<20 {
		t.Errorf("%d bytes of expression, %d of tree", len(tree.Expr), len(tree.String()))
	}
	x := &expander{e: &Evaluator{}}
	x.nodes = maxTreeNodes
	if err := x.grow(); err == nil || !strings.Contains(err.Error(), "more than 100000 nodes") {
		t.Errorf("%v", err)
	}
}
