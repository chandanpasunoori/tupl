// Package zbar is a relationship-based access control engine you can embed.
//
//	z := zbar.New(memory.New())
//	_, err := z.WriteSchema(ctx, schemaText)
//	err = z.Grant(ctx, zbar.User("alice").As("editor").On("document", "readme"))
//	ok, err := z.Check(ctx, zbar.User("alice").Can("edit").On("document", "readme"))
package zbar

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"example.com/zbar/datastore"
	"example.com/zbar/eval"
	"example.com/zbar/schema"
	"example.com/zbar/tuple"
)

// Revision identifies a committed state of the store.
type Revision = datastore.Revision

// Engine checks permissions and writes relationships and schemas, on top of
// a datastore. It is safe for concurrent use.
type Engine struct {
	ds   datastore.Datastore
	opts eval.Options

	mu     sync.Mutex
	cached *loadedSchema
}

type loadedSchema struct {
	rev    Revision
	schema *schema.Schema
}

// Option configures an Engine.
type Option func(*Engine)

// WithLimits sets the depth and work limits of each check.
func WithLimits(maxDepth, maxWork int) Option {
	return func(z *Engine) { z.opts = eval.Options{MaxDepth: maxDepth, MaxWork: maxWork} }
}

// New returns an engine over ds.
func New(ds datastore.Datastore, opts ...Option) *Engine {
	z := &Engine{ds: ds}
	for _, o := range opts {
		o(z)
	}
	return z
}

// Datastore returns the engine's datastore.
func (z *Engine) Datastore() datastore.Datastore { return z.ds }

// ErrNoSchema is returned when an operation needs a schema and none has been
// written.
var ErrNoSchema = errors.New("no schema has been written")

// Snapshot is a read-only view of the store at one revision, with the schema
// in effect there.
type Snapshot struct {
	z      *Engine
	reader datastore.Reader
	loaded *loadedSchema
}

// Head returns a snapshot at the latest revision.
func (z *Engine) Head(ctx context.Context) (*Snapshot, error) {
	head, err := z.ds.Head(ctx)
	if err != nil {
		return nil, err
	}
	return z.At(ctx, head)
}

// At returns a snapshot at rev. It fails with ErrRevisionUnavailable outside
// the store's history and with ErrNoSchema before the first schema.
func (z *Engine) At(ctx context.Context, rev Revision) (*Snapshot, error) {
	r := z.ds.At(rev)
	s, err := z.schemaOf(ctx, r)
	if err != nil {
		return nil, err
	}
	return &Snapshot{z: z, reader: r, loaded: s}, nil
}

// Revision returns the snapshot's revision.
func (s *Snapshot) Revision() Revision { return s.reader.Revision() }

// Schema returns the schema in effect at the snapshot.
func (s *Snapshot) Schema() *schema.Schema { return s.loaded.schema }

// SchemaRevision returns the revision that wrote the snapshot's schema.
func (s *Snapshot) SchemaRevision() Revision { return s.loaded.rev }

// Reader returns the datastore reader at the snapshot.
func (s *Snapshot) Reader() datastore.Reader { return s.reader }

// Evaluator returns a new evaluator at the snapshot, with the engine's limits.
// Use one per request.
func (s *Snapshot) Evaluator() *eval.Evaluator {
	return eval.New(s.loaded.schema, s.reader, s.z.opts)
}

func (z *Engine) schemaOf(ctx context.Context, r datastore.Reader) (*loadedSchema, error) {
	stored, err := r.Schema(ctx)
	if err != nil {
		return nil, err
	}
	if stored.Revision == 0 {
		return nil, ErrNoSchema
	}
	z.mu.Lock()
	defer z.mu.Unlock()
	if z.cached != nil && z.cached.rev == stored.Revision {
		return z.cached, nil
	}
	s, err := schema.Load(stored.Text)
	if err != nil {
		return nil, fmt.Errorf("stored schema of revision %d doesn't load: %w", stored.Revision, err)
	}
	z.cached = &loadedSchema{rev: stored.Revision, schema: s}
	return z.cached, nil
}

// Schema returns the current schema.
func (z *Engine) Schema(ctx context.Context) (*schema.Schema, Revision, error) {
	snap, err := z.Head(ctx)
	if err != nil {
		return nil, 0, err
	}
	return snap.Schema(), snap.SchemaRevision(), nil
}

func (z *Engine) evaluator(ctx context.Context) (*eval.Evaluator, error) {
	snap, err := z.Head(ctx)
	if err != nil {
		return nil, err
	}
	return snap.Evaluator(), nil
}

// Check reports whether the request is allowed. On any error it returns
// false.
func (z *Engine) Check(ctx context.Context, c CheckRequest) (bool, error) {
	ev, err := z.evaluator(ctx)
	if err != nil {
		return false, err
	}
	res, err := ev.Check(ctx, c.request())
	return err == nil && res == eval.Allowed, err
}

// CheckAll answers several requests against one snapshot. It fails if any
// request fails.
func (z *Engine) CheckAll(ctx context.Context, cs ...CheckRequest) ([]bool, error) {
	ev, err := z.evaluator(ctx)
	if err != nil {
		return nil, err
	}
	reqs := make([]eval.Request, len(cs))
	for i, c := range cs {
		reqs[i] = c.request()
	}
	out := make([]bool, len(cs))
	for i, o := range ev.BulkCheck(ctx, reqs) {
		if o.Err != nil {
			return nil, o.Err
		}
		out[i] = o.Result == eval.Allowed
	}
	return out, nil
}

// Explain answers a request and says why.
func (z *Engine) Explain(ctx context.Context, c CheckRequest) (bool, *eval.Explanation, error) {
	ev, err := z.evaluator(ctx)
	if err != nil {
		return false, nil, err
	}
	res, exp, err := ev.Explain(ctx, c.request())
	return err == nil && res == eval.Allowed, exp, err
}

// Expand returns the tree of a relation or permission on an object.
func (z *Engine) Expand(ctx context.Context, typ, id, rel string) (*eval.Tree, error) {
	ev, err := z.evaluator(ctx)
	if err != nil {
		return nil, err
	}
	return ev.Expand(ctx, tuple.Object{Type: typ, ID: id}, rel)
}
