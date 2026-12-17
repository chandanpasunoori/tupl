package eval

import (
	"context"
	"iter"
	"slices"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/schema"
	"github.com/chandanpasunoori/tupl/tuple"
)

// readCache is the reader under an evaluator's expiry. It answers a read
// of a filter that a lookup prefetched with what the prefetch read, at the
// same revision, and passes every other read to the store. Its answers are
// the store's as stored, expired relationships included: the expiry above
// leaves them out, and notes what a check reads, as it does for the store.
type readCache struct {
	r datastore.Reader
	// batches says whether r reads several filters in one round trip;
	// without that a prefetch saves nothing.
	batches bool
	rows    map[datastore.FilterKey][]tuple.Relationship
	held    int
	// limit is how many relationships it may hold before a prefetch
	// stops: maxPrefetched.
	limit int
	// shared is what Prefetch read ahead for a batch of checks at this
	// revision, which every evaluator of the batch reads from.
	shared *Prefetched
}

func (c *readCache) Revision() datastore.Revision { return c.r.Revision() }

func (c *readCache) Schema(ctx context.Context) (datastore.StoredSchema, error) {
	return c.r.Schema(ctx)
}

func (c *readCache) Query(ctx context.Context, f datastore.Filter, p datastore.Page) iter.Seq2[tuple.Relationship, error] {
	if rels, ok := c.get(f); ok && p == (datastore.Page{}) {
		return func(yield func(tuple.Relationship, error) bool) {
			for _, r := range rels {
				if !yield(r, nil) {
					return
				}
			}
		}
	}
	return c.r.Query(ctx, f, p)
}

// QueryEach answers the filters it holds and reads the others from the
// store together.
func (c *readCache) QueryEach(ctx context.Context, fs []datastore.Filter) ([][]tuple.Relationship, error) {
	if len(c.rows) == 0 && c.shared == nil {
		return datastore.QueryEach(ctx, c.r, fs)
	}
	out := make([][]tuple.Relationship, len(fs))
	var miss []int
	var missed []datastore.Filter
	for i, f := range fs {
		if rels, ok := c.get(f); ok {
			out[i] = rels
			continue
		}
		miss = append(miss, i)
		missed = append(missed, f)
	}
	if len(missed) == 0 {
		return out, nil
	}
	got, err := datastore.QueryEach(ctx, c.r, missed)
	if err != nil {
		return nil, err
	}
	for j, i := range miss {
		out[i] = got[j]
	}
	return out, nil
}

func (c *readCache) get(f datastore.Filter) ([]tuple.Relationship, bool) {
	if len(c.rows) == 0 && c.shared == nil {
		return nil, false
	}
	k := f.Key()
	if rels, ok := c.rows[k]; ok {
		return rels, true
	}
	if c.shared != nil {
		rels, ok := c.shared.rows[k]
		return rels, ok
	}
	return nil, false
}

// Prefetched is what Prefetch read ahead for a batch of checks at one
// revision. Evaluators at that revision given it in their Options read
// from it first, as they would from the store, and each still notes what
// it reads. It is read-only once made, so the evaluators of a batch share
// it, one per check, to keep each check's notes its own.
type Prefetched struct {
	rev  datastore.Revision
	rows map[datastore.FilterKey][]tuple.Relationship
}

// Prefetch reads ahead from r what checks of reqs will read, a hop at a
// time in one batched read per hop, for evaluators of s at r's revision to
// share. A request that isn't valid is left out: its check fails anyway.
// It returns nil when r doesn't read several filters at once, so there's
// nothing to save, or when it read nothing.
func Prefetch(ctx context.Context, s *schema.Schema, r datastore.Reader, opts Options, reqs []Request) *Prefetched {
	opts.Prefetched = nil
	e := New(s, r, opts)
	e.prefetchStarts(ctx, e.startsOf(reqs))
	if len(e.cache.rows) == 0 {
		return nil
	}
	return &Prefetched{rev: r.Revision(), rows: e.cache.rows}
}

// startsOf is where checks of reqs begin, leaving out those that aren't
// valid.
func (e *Evaluator) startsOf(reqs []Request) []start {
	var out []start
	for _, q := range reqs {
		if e.validate(q) != nil {
			continue
		}
		context := q.Context
		if context == nil {
			context = e.opts.Context
		}
		k, err := contextKey(context)
		if err != nil {
			continue
		}
		out = append(out, start{node{q.Resource, q.Permission}, q.Subject, k})
	}
	return out
}

func (c *readCache) reset() { c.rows, c.held = nil, 0 }

// maxPrefetched bounds the relationships a read cache holds: once a hop
// takes it to this, prefetching stops, and checks read the rest from the
// store as they need it.
const maxPrefetched = 100_000

// start is where a prefetch begins for one check: its node, subject and
// context, as the memo keys them.
type start struct {
	n      node
	sub    tuple.Subject
	ctxKey string
}

// prefetch empties the read cache and fills it with what checks of
// permission on objs for sub will read; see prefetchStarts.
func (e *Evaluator) prefetch(ctx context.Context, objs []tuple.Object, permission string, sub tuple.Subject, ctxKey string) {
	starts := make([]start, len(objs))
	for i, o := range objs {
		starts[i] = start{node{o, permission}, sub, ctxKey}
	}
	e.prefetchStarts(ctx, starts)
}

// prefetchStarts empties the read cache and fills it with what checks from
// starts will read, as far as it can tell without deciding caveats or
// stopping where a check would: one hop from object to object at a time,
// each hop's reads in one QueryEach, which a store that batches answers in
// a round trip or a few. It reads the same filters a check does, so a check
// finds them; what it didn't read, a check reads from the store as it would
// have. A failed read only ends the prefetch: a check that needs that read
// meets the failure itself. A node a check has already decided, in the
// memo, needs no reads.
func (e *Evaluator) prefetchStarts(ctx context.Context, starts []start) {
	c := e.cache
	c.reset()
	if !c.batches {
		return
	}
	// follow finds the next hop's nodes in the answer to a filter, read
	// for relation node from: with right "", each subject set's node, else,
	// for an arrow, right on each subject.
	type follow struct {
		key   datastore.FilterKey
		from  start
		right string
	}
	type at struct {
		n   node
		sub tuple.Subject
	}
	seen := map[at]bool{}
	wave := slices.Clone(starts)
	for hop := 0; len(wave) > 0 && hop < e.opts.MaxDepth && c.held < c.limit; hop++ {
		var fs []datastore.Filter
		var follows []follow
		queued := map[datastore.FilterKey]bool{}
		read := func(f datastore.Filter) datastore.FilterKey {
			k := f.Key()
			if _, ok := c.rows[k]; !ok && !queued[k] {
				queued[k] = true
				fs = append(fs, f)
			}
			return k
		}
		var visit func(s start)
		var walk func(s start, x schema.Expr)
		visit = func(s start) {
			n, sub := s.n, s.sub
			if seen[at{n, sub}] || n.obj.Type == sub.Type && n.obj.ID == sub.ID && n.rel == sub.Relation {
				return
			}
			seen[at{n, sub}] = true
			if _, ok := e.memo[memoKey{n, sub, s.ctxKey}]; ok {
				return
			}
			m := e.schema.Member(n.obj.Type, n.rel)
			switch {
			case m == nil:
				return
			case m.Kind == schema.Permission:
				walk(s, m.Expr)
				return
			}
			dfs, _, _, first := directFilters(n, m, sub)
			for i, f := range dfs {
				if k := read(f); i >= first {
					follows = append(follows, follow{key: k, from: s})
				}
			}
		}
		walk = func(s start, x schema.Expr) {
			obj := s.n.obj
			switch x := x.(type) {
			case *schema.Ref:
				visit(start{node{obj, x.Name}, s.sub, s.ctxKey})
			case *schema.Union:
				for _, it := range x.Items {
					walk(s, it)
				}
			case *schema.Intersect:
				for _, it := range x.Items {
					walk(s, it)
				}
			case *schema.Exclude:
				walk(s, x.Base)
				walk(s, x.Sub)
			case *schema.Arrow:
				from := start{node{obj, x.Left}, s.sub, s.ctxKey}
				follows = append(follows, follow{key: read(relFilter(from.n, nil)), from: from, right: x.Right})
			}
		}
		for _, s := range wave {
			visit(s)
		}
		if len(fs) > 0 {
			got, err := datastore.QueryEach(ctx, c.r, fs)
			if err != nil {
				return
			}
			if c.rows == nil {
				c.rows = make(map[datastore.FilterKey][]tuple.Relationship, len(fs))
			}
			for i, f := range fs {
				c.rows[f.Key()] = got[i]
				c.held += len(got[i])
			}
		}
		wave = wave[:0]
		for _, fl := range follows {
			m := e.schema.Member(fl.from.n.obj.Type, fl.from.n.rel)
			if m == nil {
				continue
			}
			for _, r := range c.rows[fl.key] {
				if r.Expiration.Expired(e.opts.Now) || !m.AllowsRelationship(r.Subject, r.Expiration != 0, r.Caveat.Name) {
					continue
				}
				next := node{r.Subject.Object(), r.Subject.Relation}
				if fl.right != "" {
					if e.schema.Member(r.Subject.Type, fl.right) == nil {
						continue
					}
					next.rel = fl.right
				}
				if !seen[at{next, fl.from.sub}] {
					wave = append(wave, start{next, fl.from.sub, fl.from.ctxKey})
				}
			}
		}
	}
}
