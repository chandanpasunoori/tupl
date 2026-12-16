// Package eval answers permission checks against a schema and a datastore
// snapshot: Check, BulkCheck, Explain and Expand.
//
// An answer is the relation's value in the well-founded model of the schema
// and relationships, so it doesn't depend on evaluation order. When that value
// is undefined, which only happens when relationships form a cycle through
// the right side of "-", Check returns ErrCycle. docs/schema.md has the
// details.
package eval

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/schema"
	"github.com/chandanpasunoori/tupl/tuple"
)

// Result is the outcome of a check.
type Result int

const (
	Denied Result = iota
	Allowed
	// Conditional means the answer depends on caveat context. Caveats are not
	// supported yet, so no check returns it.
	Conditional
)

func (r Result) String() string {
	switch r {
	case Allowed:
		return "HAS_PERMISSION"
	case Conditional:
		return "CONDITIONAL"
	}
	return "NO_PERMISSION"
}

// Request asks whether Subject has Permission on Resource. Permission may
// name a relation or a permission. Subject may be a subject set such as
// team:eng#member, but not a wildcard.
type Request struct {
	Resource   tuple.Object
	Permission string
	Subject    tuple.Subject
}

func (r Request) String() string {
	return r.Resource.String() + "#" + r.Permission + "@" + r.Subject.String()
}

// Options bound the work one check may do.
type Options struct {
	// MaxDepth limits how many relations deep a check may go. Default 50.
	MaxDepth int
	// MaxWork limits how many (object, relation) nodes one check may visit.
	// Default 100000.
	MaxWork int
	// Walks, if set, keeps lookups' walks between their pages. It must
	// belong to the store the evaluator reads.
	Walks *WalkCache
	// Now is the moment the request is answered at: a relationship that
	// has expired by then counts as absent. The zero time means the time
	// New is called. One request uses one now throughout.
	Now time.Time
}

const (
	DefaultMaxDepth = 50
	DefaultMaxWork  = 100_000
)

var (
	// ErrMaxDepth is returned when a check goes deeper than MaxDepth.
	ErrMaxDepth = errors.New("maximum depth exceeded")
	// ErrMaxWork is returned when a check visits more nodes than MaxWork.
	ErrMaxWork = errors.New("work limit exceeded")
	// ErrCycle is returned when the answer is undefined because relationships
	// form a cycle through the right side of an exclusion.
	ErrCycle = errors.New("the answer is undefined: relationships form a cycle through the right side of \"-\"")
)

// Evaluator evaluates requests against one schema and one snapshot. Create one
// per request: it memoises results, and isn't safe for concurrent use.
type Evaluator struct {
	schema *schema.Schema
	reader *datastore.Unexpired
	opts   Options
	memo   map[memoKey]memoVal
	stats  Stats
	// uses is built from schema the first time Reach needs it.
	uses *uses
}

// Stats counts an evaluator's work.
type Stats struct {
	// Visited counts (object, relation) nodes evaluated.
	Visited int
	// Solved counts checks that needed the fixpoint solver.
	Solved int
}

// Stats returns the work done so far.
func (e *Evaluator) Stats() Stats { return e.stats }

type node struct {
	obj tuple.Object
	rel string
}

func (n node) String() string { return n.obj.String() + "#" + n.rel }

type memoKey struct {
	node
	sub tuple.Subject
}

type memoVal struct {
	ok  bool
	exp *Explanation
}

// New returns an evaluator for s at the snapshot r.
func New(s *schema.Schema, r datastore.Reader, opts Options) *Evaluator {
	if opts.MaxDepth <= 0 {
		opts.MaxDepth = DefaultMaxDepth
	}
	if opts.MaxWork <= 0 {
		opts.MaxWork = DefaultMaxWork
	}
	if opts.Now.IsZero() {
		opts.Now = time.Now()
	}
	return &Evaluator{schema: s, reader: datastore.Live(r, opts.Now), opts: opts, memo: map[memoKey]memoVal{}}
}

// Now returns the moment the evaluator answers at.
func (e *Evaluator) Now() time.Time { return e.opts.Now }

// Until returns how long the answers given so far hold: until the earliest
// expiration still to come among every relationship read for them. Zero
// means they hold for good at this revision.
func (e *Evaluator) Until() tuple.Expiration { return e.reader.Next() }

// Check answers one request. On any error the result is Denied.
func (e *Evaluator) Check(ctx context.Context, req Request) (Result, error) {
	ok, _, err := e.run(ctx, req, false)
	if err != nil || !ok {
		return Denied, err
	}
	return Allowed, nil
}

// Explain answers a request and says why: the relationships that grant
// access, or where each path to it stops.
func (e *Evaluator) Explain(ctx context.Context, req Request) (Result, *Explanation, error) {
	ok, exp, err := e.run(ctx, req, true)
	if err != nil {
		return Denied, nil, err
	}
	if !ok {
		return Denied, exp, nil
	}
	return Allowed, exp, nil
}

// Outcome is one answer of a BulkCheck.
type Outcome struct {
	Result Result
	Err    error
}

// BulkCheck answers many requests. They share the evaluator's memo, and each
// has its own error.
func (e *Evaluator) BulkCheck(ctx context.Context, reqs []Request) []Outcome {
	out := make([]Outcome, len(reqs))
	for i, r := range reqs {
		out[i].Result, out[i].Err = e.Check(ctx, r)
	}
	return out
}

func (e *Evaluator) validate(req Request) error {
	if err := req.Resource.Validate(); err != nil {
		return datastore.Invalid("resource %s: %v", req.Resource, err)
	}
	if e.schema.Definition(req.Resource.Type) == nil {
		return datastore.Invalid("unknown resource type %q", req.Resource.Type)
	}
	if e.schema.Member(req.Resource.Type, req.Permission) == nil {
		return datastore.Invalid("%q has no relation or permission %q", req.Resource.Type, req.Permission)
	}
	if req.Subject.IsWildcard() {
		return datastore.Invalid("can't check a wildcard subject (%s)", req.Subject)
	}
	if err := req.Subject.Validate(); err != nil {
		return datastore.Invalid("subject %s: %v", req.Subject, err)
	}
	if e.schema.Definition(req.Subject.Type) == nil {
		return datastore.Invalid("unknown subject type %q", req.Subject.Type)
	}
	if req.Subject.Relation != "" && e.schema.Member(req.Subject.Type, req.Subject.Relation) == nil {
		return datastore.Invalid("subject type %q has no relation or permission %q", req.Subject.Type, req.Subject.Relation)
	}
	return nil
}

func (e *Evaluator) run(ctx context.Context, req Request, explain bool) (bool, *Explanation, error) {
	if err := e.validate(req); err != nil {
		return false, nil, err
	}
	root := node{req.Resource, req.Permission}
	c := &check{e: e, ctx: ctx, sub: req.Subject, explain: explain, path: map[node]int{}}
	out, exp, err := c.visit(root)
	defer func() { e.stats.Visited += c.work + c.solved }()
	if errors.Is(err, errNeedSolve) {
		e.stats.Solved++
		var ok bool
		ok, err = c.solve(root)
		if err != nil {
			return false, nil, fmt.Errorf("check %s: %w", req, err)
		}
		if explain {
			exp = &Explanation{Object: root.obj, Relation: root.rel, Kind: KindFixpoint, Allowed: ok,
				Note: fmt.Sprintf("relationships form a cycle through an exclusion; solved exactly over %d nodes", c.solved)}
		}
		return ok, exp, nil
	}
	if err != nil {
		return false, nil, fmt.Errorf("check %s: %w", req, err)
	}
	return out.ok, bound(exp, maxNodes), nil
}
