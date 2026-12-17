// Package tupl is a relationship-based access control engine you can embed.
//
//	z := tupl.New(memory.New())
//	_, err := z.WriteSchema(ctx, schemaText)
//	tok, err := z.Grant(ctx, tupl.User("alice").As("editor").On("document", "readme"))
//	ok, err := z.Using(tupl.AtLeast(tok)).Check(ctx, tupl.User("alice").Can("edit").On("document", "readme"))
//
// The same calls work against a server through the client package; both
// implement API.
package tupl

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"sync"
	"time"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/eval"
	"github.com/chandanpasunoori/tupl/schema"
	"github.com/chandanpasunoori/tupl/tuple"
)

// Revision identifies a committed state of the store.
type Revision = datastore.Revision

// Engine checks permissions and writes relationships and schemas, on top of
// a datastore. It is safe for concurrent use.
type Engine struct {
	*core
	cons Consistency
}

// core is what an engine and its Using views share.
type core struct {
	ds       datastore.Datastore
	opts     eval.Options
	pageSize int
	compare  func(context.Context, Comparison)

	mu     sync.Mutex
	cached *loadedSchema
	tokens *Tokens
}

var _ API = (*Engine)(nil)

type loadedSchema struct {
	rev    Revision
	schema *schema.Schema
}

// Option configures an Engine.
type Option func(*Engine)

// WithLimits sets the depth and work limits of each check.
func WithLimits(maxDepth, maxWork int) Option {
	return func(z *Engine) { z.opts.MaxDepth, z.opts.MaxWork = maxDepth, maxWork }
}

// WithWalkCache keeps lookups' walks between their pages in c, which must
// serve this engine's datastore alone.
func WithWalkCache(c *eval.WalkCache) Option {
	return func(z *Engine) { z.opts.Walks = c }
}

// WithPageSize sets how many results a lookup computes at a time. Default
// 1000.
func WithPageSize(n int) Option {
	return func(z *Engine) {
		if n > 0 {
			z.pageSize = n
		}
	}
}

// New returns an engine over ds.
func New(ds datastore.Datastore, opts ...Option) *Engine {
	z := &Engine{core: &core{ds: ds, pageSize: 1000}}
	for _, o := range opts {
		o(z)
	}
	return z
}

// Using returns a view of the engine whose reads have consistency c. An
// embedded engine has no feed to lag behind, so Latest and AtLeast read at
// the head; the token of AtLeast and Exact must be this store's.
func (z *Engine) Using(c Consistency) API { return &Engine{core: z.core, cons: c} }

// token returns rev's token.
func (z *Engine) token(ctx context.Context, rev Revision) (Token, error) {
	t, err := z.codec(ctx)
	if err != nil {
		return "", err
	}
	return t.Encode(rev), nil
}

func (z *Engine) codec(ctx context.Context) (Tokens, error) {
	z.mu.Lock()
	t := z.tokens
	z.mu.Unlock()
	if t != nil {
		return *t, nil
	}
	id, err := z.ds.ID(ctx)
	if err != nil {
		return Tokens{}, err
	}
	nt := NewTokens(id)
	z.mu.Lock()
	z.tokens = &nt
	z.mu.Unlock()
	return nt, nil
}

// revision returns the revision a read uses, from the view's consistency.
func (z *Engine) revision(ctx context.Context) (Revision, error) {
	head, err := z.ds.Head(ctx)
	if err != nil || z.cons.mode == ModeLatest || z.cons.mode == ModeFull {
		return head, err
	}
	t, err := z.codec(ctx)
	if err != nil {
		return 0, err
	}
	rev, err := t.Decode(z.cons.token)
	if err != nil {
		return 0, err
	}
	if rev > head {
		return 0, fmt.Errorf("%w: it may be forged or from another store", ErrFutureToken)
	}
	if z.cons.mode == ModeExact {
		return rev, nil
	}
	return head, nil
}

// snapshot returns the snapshot a read uses.
func (z *Engine) snapshot(ctx context.Context) (*Snapshot, error) {
	rev, err := z.revision(ctx)
	if err != nil {
		return nil, err
	}
	return z.At(ctx, rev)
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

// Evaluator returns a new evaluator at the snapshot, with the engine's limits,
// that judges expirations at the time it is made. Use one per request.
func (s *Snapshot) Evaluator() *eval.Evaluator { return s.EvaluatorAt(time.Time{}) }

// EvaluatorAt is Evaluator judging expirations at now, such as the moment a
// request arrived; the zero time means the time it is made.
func (s *Snapshot) EvaluatorAt(now time.Time) *eval.Evaluator { return s.EvaluatorFor(now, nil) }

// EvaluatorFor is EvaluatorAt with context for caveats' parameters, which
// lookups use, and checks whose request gives none.
func (s *Snapshot) EvaluatorFor(now time.Time, context map[string]any) *eval.Evaluator {
	opts := s.z.opts
	opts.Now, opts.Context = now, context
	return eval.New(s.loaded.schema, s.reader, opts)
}

// Prefetch reads ahead, at the snapshot, what checks of reqs judged at now
// will read, for EvaluatorUsing to share: a hop at a time, in one batched
// read per hop on a datastore that batches. It is nil when there's nothing
// to save.
func (s *Snapshot) Prefetch(ctx context.Context, now time.Time, reqs []eval.Request) *eval.Prefetched {
	opts := s.z.opts
	opts.Now = now
	return eval.Prefetch(ctx, s.loaded.schema, s.reader, opts, reqs)
}

// EvaluatorUsing is EvaluatorAt reading first from pre, which Prefetch made
// at this snapshot. Each check of a batch gets its own, so that what one
// notes, its expirations and caveats, is its own.
func (s *Snapshot) EvaluatorUsing(now time.Time, pre *eval.Prefetched) *eval.Evaluator {
	opts := s.z.opts
	opts.Now, opts.Prefetched = now, pre
	return eval.New(s.loaded.schema, s.reader, opts)
}

type nowKey struct{}

// WithNow returns a context in which the engine judges expirations at now
// instead of the time each call runs: one request, one moment.
func WithNow(ctx context.Context, now time.Time) context.Context {
	return context.WithValue(ctx, nowKey{}, now)
}

// NowOf returns the moment WithNow set in ctx, or the current time.
func NowOf(ctx context.Context) time.Time {
	if t, ok := ctx.Value(nowKey{}).(time.Time); ok {
		return t
	}
	return time.Now()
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
	return z.evaluatorFor(ctx, nil)
}

// evaluatorFor is evaluator with a caveat context for requests that give
// none, as lookups don't.
func (z *Engine) evaluatorFor(ctx context.Context, context map[string]any) (*eval.Evaluator, error) {
	snap, err := z.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	return snap.EvaluatorFor(NowOf(ctx), context), nil
}

// ReadSchema returns the text of the schema and the token of the revision it
// was read at.
func (z *Engine) ReadSchema(ctx context.Context) (string, Token, error) {
	rev, err := z.revision(ctx)
	if err != nil {
		return "", "", err
	}
	stored, err := z.ds.At(rev).Schema(ctx)
	if err == nil && stored.Revision == 0 {
		err = ErrNoSchema
	}
	if err != nil {
		return "", "", err
	}
	tok, err := z.token(ctx, rev)
	return stored.Text, tok, err
}

// Lookup yields the ids of the resources the request's subject has the
// permission on, in id order.
func (z *Engine) Lookup(ctx context.Context, l LookupRequest) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		ev, err := z.evaluatorFor(ctx, l.Context)
		if err != nil {
			yield("", err)
			return
		}
		for after := ""; ; {
			ids, next, err := ev.LookupResources(ctx, l.ResourceType, l.Permission, l.Subject, after, z.pageSize)
			if err != nil {
				yield("", err)
				return
			}
			for _, id := range ids {
				if !yield(id, nil) {
					return
				}
			}
			if next == "" {
				return
			}
			after = next
		}
	}
}

// LookupSubjects yields the subjects of the request's type that have the
// permission on its resource, in id order, among those the store mentions.
// A last subject with id * means every other subject of the type has it too,
// as through a wildcard.
func (z *Engine) LookupSubjects(ctx context.Context, l SubjectsRequest) iter.Seq2[Subject, error] {
	return func(yield func(Subject, error) bool) {
		ev, err := z.evaluatorFor(ctx, l.Context)
		if err != nil {
			yield(Subject{}, err)
			return
		}
		for after := ""; ; {
			ids, next, err := ev.LookupSubjects(ctx, l.Resource, l.Permission, l.SubjectType, after, z.pageSize)
			if err != nil {
				yield(Subject{}, err)
				return
			}
			for _, id := range ids {
				if !yield(Object(l.SubjectType, id), nil) {
					return
				}
			}
			if next == "" {
				break
			}
			after = next
		}
		everyone, err := ev.EveryoneElse(ctx, l.Resource, l.Permission, l.SubjectType)
		if err != nil {
			yield(Subject{}, err)
		} else if everyone {
			yield(Everyone(l.SubjectType), nil)
		}
	}
}

// Check reports whether the request is allowed. On any error it returns
// false.
func (z *Engine) Check(ctx context.Context, c CheckRequest) (bool, error) {
	d, err := z.Decide(ctx, c)
	return err == nil && d.Result == Allowed, err
}

// Decide answers c with Allowed, Denied or Conditional; see API.
func (z *Engine) Decide(ctx context.Context, c CheckRequest) (Decision, error) {
	ev, err := z.evaluator(ctx)
	if err != nil {
		z.compared(ctx, nil, c, false, err)
		return Decision{Result: Denied}, err
	}
	d, err := ev.Decide(ctx, c.request())
	z.compared(ctx, ev, c, err == nil && d.Result == Allowed, err)
	return d, err
}

// CheckAll answers several requests against one snapshot. It fails if any
// request fails.
func (z *Engine) CheckAll(ctx context.Context, cs ...CheckRequest) ([]bool, error) {
	ev, err := z.evaluator(ctx)
	if err != nil {
		for _, c := range cs {
			z.compared(ctx, nil, c, false, err)
		}
		return nil, err
	}
	reqs := make([]eval.Request, len(cs))
	for i, c := range cs {
		reqs[i] = c.request()
	}
	out := make([]bool, len(cs))
	var first error
	for i, o := range ev.BulkCheck(ctx, reqs) {
		out[i] = o.Err == nil && o.Result == eval.Allowed
		z.compared(ctx, ev, cs[i], out[i], o.Err)
		if o.Err != nil && first == nil {
			first = o.Err
		}
	}
	if first != nil {
		return nil, first
	}
	return out, nil
}

// Explain answers a request and says why.
func (z *Engine) Explain(ctx context.Context, c CheckRequest) (bool, *eval.Explanation, error) {
	ev, err := z.evaluator(ctx)
	if err != nil {
		z.compared(ctx, nil, c, false, err)
		return false, nil, err
	}
	res, exp, err := ev.Explain(ctx, c.request())
	ok := err == nil && res == eval.Allowed
	z.compared(ctx, ev, c, ok, err)
	return ok, exp, err
}

// Expand returns the tree of a relation or permission on an object.
func (z *Engine) Expand(ctx context.Context, typ, id, rel string) (*eval.Tree, error) {
	ev, err := z.evaluator(ctx)
	if err != nil {
		return nil, err
	}
	return ev.Expand(ctx, tuple.Object{Type: typ, ID: id}, rel)
}
