package eval

import (
	"context"
	"iter"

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
	if len(c.rows) == 0 {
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
	if len(c.rows) == 0 {
		return nil, false
	}
	rels, ok := c.rows[f.Key()]
	return rels, ok
}

func (c *readCache) reset() { c.rows, c.held = nil, 0 }

// maxPrefetched bounds the relationships a read cache holds: once a hop
// takes it to this, prefetching stops, and checks read the rest from the
// store as they need it.
const maxPrefetched = 100_000

// prefetch empties the read cache and fills it with what checks of
// permission on objs for sub will read, as far as it can tell without
// deciding caveats or stopping where a check would: one hop from object to
// object at a time, each hop's reads in one QueryEach, which a store that
// batches answers in a round trip or a few. It reads the same filters a
// check does, so a check finds them; what it didn't read, a check reads
// from the store as it would have. A failed read only ends the prefetch: a
// check that needs that read meets the failure itself. ctxKey is the
// checks' context, for the memo: a node a check has already decided needs
// no reads.
func (e *Evaluator) prefetch(ctx context.Context, objs []tuple.Object, permission string, sub tuple.Subject, ctxKey string) {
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
		from  node
		right string
	}
	seen := map[node]bool{}
	wave := make([]node, len(objs))
	for i, o := range objs {
		wave[i] = node{o, permission}
	}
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
		var visit func(n node)
		var walk func(obj tuple.Object, x schema.Expr)
		visit = func(n node) {
			if seen[n] || n.obj.Type == sub.Type && n.obj.ID == sub.ID && n.rel == sub.Relation {
				return
			}
			seen[n] = true
			if _, ok := e.memo[memoKey{n, sub, ctxKey}]; ok {
				return
			}
			m := e.schema.Member(n.obj.Type, n.rel)
			switch {
			case m == nil:
				return
			case m.Kind == schema.Permission:
				walk(n.obj, m.Expr)
				return
			}
			dfs, _, _, first := directFilters(n, m, sub)
			for i, f := range dfs {
				if k := read(f); i >= first {
					follows = append(follows, follow{key: k, from: n})
				}
			}
		}
		walk = func(obj tuple.Object, x schema.Expr) {
			switch x := x.(type) {
			case *schema.Ref:
				visit(node{obj, x.Name})
			case *schema.Union:
				for _, it := range x.Items {
					walk(obj, it)
				}
			case *schema.Intersect:
				for _, it := range x.Items {
					walk(obj, it)
				}
			case *schema.Exclude:
				walk(obj, x.Base)
				walk(obj, x.Sub)
			case *schema.Arrow:
				from := node{obj, x.Left}
				follows = append(follows, follow{key: read(relFilter(from, nil)), from: from, right: x.Right})
			}
		}
		for _, n := range wave {
			visit(n)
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
			m := e.schema.Member(fl.from.obj.Type, fl.from.rel)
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
				if !seen[next] {
					wave = append(wave, next)
				}
			}
		}
	}
}
