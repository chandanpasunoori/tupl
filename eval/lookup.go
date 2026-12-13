package eval

import (
	"context"
	"crypto/rand"
	"slices"

	"example.com/zbar/datastore"
	"example.com/zbar/tuple"
)

// Lookups are correct before they are fast: they enumerate candidates from
// the store and check each one. A candidate whose answer is undefined fails
// the whole lookup with ErrCycle, as Check would.

// LookupResources returns the ids of objects of type typ on which sub has
// permission, in id order, after the id after, at most limit of them. next
// is the last id returned when the page is full, and "" when there are no
// more.
func (e *Evaluator) LookupResources(ctx context.Context, typ, permission string, sub tuple.Subject, after string, limit int) (ids []string, next string, err error) {
	if err := e.validateLookup(typ, permission, sub, limit); err != nil {
		return nil, "", err
	}
	// The subject's own object is a candidate even without relationships: a
	// subject set has the relation it names.
	extra := ""
	if sub.Type == typ && sub.Relation != "" && sub.ID > after {
		extra = sub.ID
	}
	check := func(id string) (bool, error) {
		res, err := e.Check(ctx, Request{Resource: tuple.Object{Type: typ, ID: id}, Permission: permission, Subject: sub})
		return res == Allowed, err
	}
	take := func(id string) (bool, error) {
		ok, err := check(id)
		if err != nil || !ok {
			return false, err
		}
		ids = append(ids, id)
		return len(ids) == limit, nil
	}
	start := ""
	if after != "" {
		// Skip every key of the object after: '#' ends an id, and no
		// relation contains a character above '~'.
		start = typ + ":" + after + "#\x7f"
	}
	last := ""
	for r, err := range e.reader.Query(ctx, datastore.Filter{ResourceType: typ}, datastore.Page{After: start}) {
		if err != nil {
			return nil, "", err
		}
		id := r.Resource.ID
		if id == last {
			continue
		}
		last = id
		if extra != "" && extra < id {
			if full, err := take(extra); err != nil || full {
				return ids, pageEnd(ids, limit), err
			}
			extra = ""
		}
		if id == extra {
			extra = ""
		}
		if full, err := take(id); err != nil || full {
			return ids, pageEnd(ids, limit), err
		}
	}
	if extra != "" {
		if _, err := take(extra); err != nil {
			return nil, "", err
		}
	}
	return ids, pageEnd(ids, limit), nil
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
	if err := e.validateLookup(res.Type, permission, tuple.Subject{Type: subjectType, ID: "x"}, 1); err != nil {
		return false, err
	}
	// A fresh random id stands for every subject the store doesn't mention.
	id := "zbar-unseen-" + rand.Text()
	r, err := e.Check(ctx, Request{Resource: res, Permission: permission, Subject: tuple.Subject{Type: subjectType, ID: id}})
	return r == Allowed, err
}
