package eval

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/chandanpasunoori/tupl/tuple"
)

// The walk stops with ErrMaxWork once it has found more than reachWork
// times MaxWork nodes, so one lookup can't walk an unbounded graph; a walk
// at the bound runs.
func TestReachWorkLimit(t *testing.T) {
	const src = `definition user {}
definition document {
  relation viewer: user
  permission view = viewer
}
`
	var rels []string
	for i := range 26 {
		rels = append(rels, fmt.Sprintf("document:d%02d#viewer@user:over", i))
		if i < 25 {
			rels = append(rels, fmt.Sprintf("document:d%02d#viewer@user:at", i))
		}
	}
	e := newEnv(t, src, rels...)
	// Each document is two nodes, its viewer and its view: at finds 50,
	// over 52, and the bound is 10 × 5 = 50.
	e.opts = Options{MaxWork: 5}
	ctx := context.Background()
	ids, _, err := e.evaluator().LookupResources(ctx, "document", "view", tuple.Subject{Type: "user", ID: "at"}, "", 100)
	if err != nil || len(ids) != 25 || !slices.IsSorted(ids) {
		t.Fatalf("a walk of 50 nodes, at the bound: %d ids, %v", len(ids), err)
	}
	if _, _, err := e.evaluator().LookupResources(ctx, "document", "view", tuple.Subject{Type: "user", ID: "over"}, "", 100); !errors.Is(err, ErrMaxWork) {
		t.Fatalf("a walk of 52 nodes, past the bound of 50: %v, want ErrMaxWork", err)
	}
	if err := e.evaluator().Reach(ctx, tuple.Subject{Type: "user", ID: "over"}, func(tuple.Object, string) {}); !errors.Is(err, ErrMaxWork) {
		t.Fatalf("Reach itself: %v, want ErrMaxWork", err)
	}
}
