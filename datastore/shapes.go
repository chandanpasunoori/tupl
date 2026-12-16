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

// Shape is filters of a batch that differ only in their resource ids:
// Filter, without a resource id, and IDs, theirs. A filter alone in its
// shape is Filter as given, with IDs nil.
type Shape struct {
	Filter Filter
	IDs    []string
}

// Coalesce groups fs by shape, so that a store can read the filters of one
// shape with one condition on the resource id, and packs the shapes into
// batches of at most size filters each, splitting a shape too big for
// one. A filter given twice is read once.
func Coalesce(fs []Filter, size int) [][]Shape {
	size = max(size, 1)
	type group struct {
		f   Filter
		ids []string
	}
	var groups []*group
	whole := map[FilterKey]bool{}
	byShape := map[FilterKey]*group{}
	seen := map[FilterKey]bool{}
	for _, f := range fs {
		k := f.Key()
		if f.ResourceID == "" {
			if !whole[k] {
				whole[k] = true
				groups = append(groups, &group{f: f})
			}
			continue
		}
		if seen[k] {
			continue
		}
		seen[k] = true
		k.ResourceID = ""
		g := byShape[k]
		if g == nil {
			g = &group{f: f}
			g.f.ResourceID = ""
			byShape[k] = g
			groups = append(groups, g)
		}
		g.ids = append(g.ids, f.ResourceID)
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
			put(Shape{Filter: g.f}, 1)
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
				f := g.f
				f.ResourceID = part[0]
				put(Shape{Filter: f}, 1)
			} else {
				put(Shape{Filter: g.f, IDs: part}, len(part))
			}
		}
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}
