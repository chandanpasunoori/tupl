package datastore

// FilterKey is a filter in comparable form: two filters with the same key
// are the same filter.
type FilterKey struct {
	All                                bool
	ResourceType, ResourceID, Relation string
	Subject                            bool
	SubjectType, SubjectID             string
	AnySubjectRelation                 bool
	SubjectRelation                    string
	NonWildcard                        bool
}

// Key returns f's FilterKey.
func (f Filter) Key() FilterKey {
	k := FilterKey{All: f.All, ResourceType: f.ResourceType, ResourceID: f.ResourceID, Relation: f.Relation}
	if s := f.Subject; s != nil {
		k.Subject, k.SubjectType, k.SubjectID, k.NonWildcard = true, s.Type, s.ID, s.NonWildcard
		if s.Relation == nil {
			k.AnySubjectRelation = true
		} else {
			k.SubjectRelation = *s.Relation
		}
	}
	return k
}

// Shape is filters of a batch that differ only in their resource ids, or
// only in their subject ids, as BySubject says: Filter, without that id, and
// IDs, theirs. A filter alone in its shape is Filter as given, with IDs nil.
type Shape struct {
	Filter    Filter
	IDs       []string
	BySubject bool
}

// With returns the shape's filter for one of its ids.
func (s Shape) With(id string) Filter {
	f := s.Filter
	if s.BySubject {
		sub := *f.Subject
		sub.ID = id
		f.Subject = &sub
	} else {
		f.ResourceID = id
	}
	return f
}

// Coalesce groups fs by shape, so that a store can read the filters of one
// shape with one condition on the resource id, or on the subject id, and
// packs the shapes into batches of at most size filters each, splitting a
// shape too big for one. A filter is grouped by its resource id when it has
// one, else by its subject id when it has one and doesn't exclude the
// wildcard. A filter given twice is read once.
func Coalesce(fs []Filter, size int) [][]Shape {
	size = max(size, 1)
	type group struct {
		shape Shape
		ids   []string
	}
	var groups []*group
	byRes := map[FilterKey]*group{}
	bySub := map[FilterKey]*group{}
	seen := map[FilterKey]bool{}
	for _, f := range fs {
		k := f.Key()
		if seen[k] {
			continue
		}
		seen[k] = true
		switch {
		case f.ResourceID != "":
			k.ResourceID = ""
			g := byRes[k]
			if g == nil {
				g = &group{shape: Shape{Filter: f}}
				g.shape.Filter.ResourceID = ""
				byRes[k] = g
				groups = append(groups, g)
			}
			g.ids = append(g.ids, f.ResourceID)
		case f.Subject != nil && f.Subject.ID != "" && !f.Subject.NonWildcard:
			k.SubjectID = ""
			g := bySub[k]
			if g == nil {
				sub := *f.Subject
				sub.ID = ""
				g = &group{shape: Shape{Filter: f, BySubject: true}}
				g.shape.Filter.Subject = &sub
				bySub[k] = g
				groups = append(groups, g)
			}
			g.ids = append(g.ids, f.Subject.ID)
		default:
			groups = append(groups, &group{shape: Shape{Filter: f}})
		}
	}
	var out [][]Shape
	var cur []Shape
	n := 0
	put := func(s Shape, k int) {
		if n+k > size && len(cur) > 0 {
			out = append(out, cur)
			cur, n = nil, 0
		}
		cur = append(cur, s)
		n += k
	}
	for _, g := range groups {
		if g.ids == nil {
			put(g.shape, 1)
			continue
		}
		for ids := g.ids; len(ids) > 0; {
			take := min(len(ids), size-n)
			if take <= 0 {
				take = min(len(ids), size)
			}
			part := ids[:take]
			ids = ids[take:]
			if len(part) == 1 {
				put(Shape{Filter: g.shape.With(part[0])}, 1)
			} else {
				s := g.shape
				s.IDs = part
				put(s, len(part))
			}
		}
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}
