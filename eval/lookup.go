package eval

import (
	"context"
	"crypto/rand"
	"slices"

	"github.com/chandanpasunoori/tupl/datastore"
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
	for _, id := range candidates[from:] {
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
	known, err := e.KnownSubjects(ctx, subjectType)
	if err != nil {
		return nil, "", err
	}
	for _, id := range known {
		if id <= after {
			continue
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
