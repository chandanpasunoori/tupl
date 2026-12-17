package eval

import (
	"context"
	"crypto/rand"
	"slices"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/schema"
	"github.com/chandanpasunoori/tupl/tuple"
)

// LookupResources returns the ids of objects of type typ on which sub has
// permission, in id order, after the id after, at most limit of them. next
// is the last id returned when the page is full, and "" when there are no
// more. Its candidates are what Reach finds walking back from sub, so its
// cost grows with what sub can reach, not with how many objects of typ
// there are; each candidate is then checked. A candidate whose answer is
// undefined fails the whole lookup with ErrCycle, as Check would.
func (e *Evaluator) LookupResources(ctx context.Context, typ, permission string, sub tuple.Subject, after string, limit int) (ids []string, next string, err error) {
	if err := e.validateLookup(typ, permission, sub, limit); err != nil {
		return nil, "", err
	}
	candidates, err := e.candidates(ctx, typ, permission, sub)
	if err != nil {
		return nil, "", err
	}
	from, _ := slices.BinarySearch(candidates, after)
	if from < len(candidates) && after != "" && candidates[from] == after {
		from++
	}
	// Each chunk of candidates, as many as the limit up to maxChunk, is
	// prefetched, so its checks find most of what they read in the read
	// cache.
	ctxKey, kerr := contextKey(e.opts.Context)
	defer e.cache.reset()
	rest := candidates[from:]
	size := min(limit, maxChunk)
	for i, id := range rest {
		if i%size == 0 && kerr == nil {
			chunk := rest[i:min(i+size, len(rest))]
			objs := make([]tuple.Object, len(chunk))
			for j, id := range chunk {
				objs[j] = tuple.Object{Type: typ, ID: id}
			}
			e.prefetch(ctx, objs, permission, sub, ctxKey)
		}
		res, err := e.Check(ctx, Request{Resource: tuple.Object{Type: typ, ID: id}, Permission: permission, Subject: sub})
		if err != nil {
			return ids, pageEnd(ids, limit), err
		}
		if res != Allowed {
			continue
		}
		ids = append(ids, id)
		if len(ids) == limit {
			break
		}
	}
	return ids, pageEnd(ids, limit), nil
}

// candidates returns the ids of objects of type typ that the walk back
// from sub finds with permission, sorted: from the walk cache when it holds
// them for this revision, else from a walk, which it then keeps.
func (e *Evaluator) candidates(ctx context.Context, typ, permission string, sub tuple.Subject) ([]string, error) {
	k := walkKey{rev: e.reader.Revision(), sub: sub, typ: typ, perm: permission}
	if c := e.opts.Walks; c != nil {
		if ids, ok := c.get(k, e.opts.Now); ok {
			return ids, nil
		}
	}
	var ids []string
	err := e.Reach(ctx, sub, func(o tuple.Object, rel string) {
		if o.Type == typ && rel == permission {
			ids = append(ids, o.ID)
		}
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(ids)
	if c := e.opts.Walks; c != nil {
		c.put(k, ids, e.opts.Now)
	}
	return ids, nil
}

// maxChunk bounds the candidates one prefetch reads for.
const maxChunk = 1000

func pageEnd(ids []string, limit int) string {
	if len(ids) == limit && limit > 0 {
		return ids[len(ids)-1]
	}
	return ""
}

func (e *Evaluator) validateLookup(typ, permission string, sub tuple.Subject, limit int) error {
	if limit <= 0 {
		return datastore.Invalid("limit must be positive")
	}
	if e.schema.Definition(typ) == nil {
		return datastore.Invalid("unknown resource type %q", typ)
	}
	return e.validate(Request{Resource: tuple.Object{Type: typ, ID: "x"}, Permission: permission, Subject: sub})
}

// LookupSubjects returns the ids of the subjects of type subjectType, among
// those the store mentions, that have permission on res, in id order, after
// the id after, at most limit of them. Subjects the store never mentions are
// all allowed or all denied; see EveryoneElse.
func (e *Evaluator) LookupSubjects(ctx context.Context, res tuple.Object, permission, subjectType string, after string, limit int) (ids []string, next string, err error) {
	if err := e.validateLookup(res.Type, permission, tuple.Subject{Type: subjectType, ID: "x"}, limit); err != nil {
		return nil, "", err
	}
	if err := res.Validate(); err != nil {
		return nil, "", datastore.Invalid("resource %s: %v", res, err)
	}
	known, err := e.subjectCandidates(ctx, res, permission, subjectType)
	if err != nil {
		return nil, "", err
	}
	from, _ := slices.BinarySearch(known, after)
	if from < len(known) && known[from] == after {
		from++
	}
	// Each chunk of candidates, as many as the limit up to maxChunk, is
	// prefetched: one start per subject, on res.
	ctxKey, kerr := contextKey(e.opts.Context)
	defer e.cache.reset()
	rest := known[from:]
	size := min(limit, maxChunk)
	for i, id := range rest {
		if i%size == 0 && kerr == nil {
			chunk := rest[i:min(i+size, len(rest))]
			starts := make([]start, len(chunk))
			for j, sid := range chunk {
				starts[j] = start{node{res, permission}, tuple.Subject{Type: subjectType, ID: sid}, ctxKey}
			}
			e.prefetchStarts(ctx, starts)
		}
		r, err := e.Check(ctx, Request{Resource: res, Permission: permission, Subject: tuple.Subject{Type: subjectType, ID: id}})
		if err != nil {
			return nil, "", err
		}
		if r == Allowed {
			if ids = append(ids, id); len(ids) == limit {
				return ids, id, nil
			}
		}
	}
	return ids, "", nil
}

// subjectCandidates returns, sorted, the ids of type subjectType that could
// have permission on res: those named by a relationship on a node a walk
// forward from res#permission reaches, through computed relations, subject
// sets and arrows, leaving out the subtracted side of each exclusion, which
// only takes away. Every subject a check allows is among them, so each is
// then checked. The walk reads a level at a time, in one QueryEach. A
// wildcard of the type on the way means everyone, and a walk past reachWork
// times MaxWork nodes stops; either way it falls back to every known
// subject, which is always enough.
func (e *Evaluator) subjectCandidates(ctx context.Context, res tuple.Object, permission, subjectType string) ([]string, error) {
	type node struct {
		obj tuple.Object
		rel string
	}
	seen := map[node]bool{}
	ids := map[string]bool{}
	everyone := false
	// enter marks n seen, and says whether to walk it: not when it was
	// seen already, nor once the walk means everyone.
	enter := func(n node) bool {
		if everyone || seen[n] {
			return false
		}
		if len(seen) >= reachWork*e.opts.MaxWork {
			everyone = true
			return false
		}
		seen[n] = true
		return true
	}
	var next []node
	push := func(n node) {
		if enter(n) {
			next = append(next, n)
		}
	}
	// A level's reads: each filter, and what to do with each relationship
	// it finds.
	var fs []datastore.Filter
	var fns []func(tuple.Relationship)
	read := func(f datastore.Filter, fn func(tuple.Relationship)) {
		fs = append(fs, f)
		fns = append(fns, fn)
	}
	var visit func(n node)
	var walk func(obj tuple.Object, x schema.Expr)
	visit = func(n node) {
		m := e.schema.Member(n.obj.Type, n.rel)
		switch {
		case m == nil:
			return
		case m.Kind == schema.Permission:
			walk(n.obj, m.Expr)
			return
		}
		read(datastore.Filter{ResourceType: n.obj.Type, ResourceID: n.obj.ID, Relation: n.rel}, func(r tuple.Relationship) {
			s := r.Subject
			switch {
			case s.Relation != "":
				push(node{s.Object(), s.Relation})
			case s.Type != subjectType:
			case s.IsWildcard():
				everyone = true
			default:
				ids[s.ID] = true
			}
		})
	}
	walk = func(obj tuple.Object, x schema.Expr) {
		switch x := x.(type) {
		case *schema.Ref:
			// The same object: walked now, in this level.
			if n := (node{obj, x.Name}); enter(n) {
				visit(n)
			}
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
		case *schema.Arrow:
			right := x.Right
			read(datastore.Filter{ResourceType: obj.Type, ResourceID: obj.ID, Relation: x.Left}, func(r tuple.Relationship) {
				if r.Subject.IsWildcard() || e.schema.Member(r.Subject.Type, right) == nil {
					return
				}
				push(node{r.Subject.Object(), right})
			})
		}
	}
	push(node{res, permission})
	for len(next) > 0 && !everyone {
		level := next
		next = nil
		for _, n := range level {
			visit(n)
		}
		if len(fs) > 0 {
			got, err := e.reader.QueryEach(ctx, fs)
			if err != nil {
				return nil, err
			}
			for i, rels := range got {
				for _, r := range rels {
					fns[i](r)
				}
			}
		}
		fs, fns = nil, nil
	}
	if everyone {
		return e.KnownSubjects(ctx, subjectType)
	}
	out := make([]string, 0, len(ids))
	for id := range ids {
		out = append(out, id)
	}
	slices.Sort(out)
	return out, nil
}

// KnownSubjects returns, sorted, every id of type typ the store mentions as
// a subject or a resource.
func (e *Evaluator) KnownSubjects(ctx context.Context, typ string) ([]string, error) {
	seen := map[string]bool{}
	for r, err := range e.reader.Query(ctx, datastore.Filter{Subject: &datastore.SubjectFilter{Type: typ, NonWildcard: true}}, datastore.Page{}) {
		if err != nil {
			return nil, err
		}
		seen[r.Subject.ID] = true
	}
	for r, err := range e.reader.Query(ctx, datastore.Filter{ResourceType: typ}, datastore.Page{}) {
		if err != nil {
			return nil, err
		}
		seen[r.Resource.ID] = true
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, nil
}

// EveryoneElse reports whether a subject of type subjectType that the store
// never mentions, such as a user created after this revision, has permission
// on res. It is true when a wildcard grants it.
func (e *Evaluator) EveryoneElse(ctx context.Context, res tuple.Object, permission, subjectType string) (bool, error) {
	d, err := e.EveryoneElseDecision(ctx, res, permission, subjectType)
	return d.Result == Allowed, err
}

// EveryoneElseDecision is EveryoneElse's answer in full: Conditional when a
// wildcard grants it under a caveat the context doesn't decide.
func (e *Evaluator) EveryoneElseDecision(ctx context.Context, res tuple.Object, permission, subjectType string) (Decision, error) {
	if err := e.validateLookup(res.Type, permission, tuple.Subject{Type: subjectType, ID: "x"}, 1); err != nil {
		return Decision{Result: Denied}, err
	}
	// A fresh random id stands for every subject the store doesn't mention.
	id := "tupl-unseen-" + rand.Text()
	return e.Decide(ctx, Request{Resource: res, Permission: permission, Subject: tuple.Subject{Type: subjectType, ID: id}})
}
