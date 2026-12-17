package datastore

import (
	"fmt"
	"testing"
)

// Coalesce reads every filter it is given exactly once, a filter given
// twice once, in batches of at most the size, and makes a shape of ids only
// of filters that differ in nothing else.
func TestCoalesce(t *testing.T) {
	var fs []Filter
	sub := func(typ, id string, rel *string) *SubjectFilter {
		return &SubjectFilter{Type: typ, ID: id, Relation: rel}
	}
	for i := range 23 {
		id := fmt.Sprintf("d%02d", i)
		fs = append(fs,
			Filter{ResourceType: "doc", ResourceID: id, Relation: "viewer", Subject: sub("user", "alice", new(""))},
			Filter{ResourceType: "doc", ResourceID: id, Relation: "viewer", Subject: sub("user", "*", new(""))},
			Filter{ResourceType: "doc", ResourceID: id, Relation: "viewer", Subject: sub("team", "", new("member"))},
			Filter{ResourceType: "doc", ResourceID: id, Relation: "parent"})
		if i%5 == 0 {
			fs = append(fs, Filter{ResourceType: "folder", ResourceID: id, Relation: "viewer", Subject: sub("user", "alice", nil)})
		}
	}
	// What a walk back from a user reads: the subject sets naming each group
	// it reached, and the documents whose parent is each folder.
	for i := range 11 {
		g, f := fmt.Sprintf("g%02d", i), fmt.Sprintf("f%02d", i)
		fs = append(fs,
			Filter{Subject: sub("group", g, new("member"))},
			Filter{ResourceType: "doc", Relation: "parent", Subject: sub("folder", f, nil)})
	}
	fs = append(fs, fs[3], fs[7], Filter{ResourceType: "doc", Relation: "parent"}, Filter{All: true},
		Filter{Subject: sub("user", "alice", nil)}, Filter{ResourceType: "doc", Relation: "parent"},
		Filter{Subject: &SubjectFilter{Type: "user", ID: "bob", NonWildcard: true}})
	want := map[FilterKey]bool{}
	for _, f := range fs {
		want[f.Key()] = true
	}
	for _, size := range []int{0, 1, 2, 3, 7, 22, 23, 24, 100, 4000} {
		got := map[FilterKey]int{}
		byResource, bySubject := 0, 0
		for _, b := range Coalesce(fs, size) {
			n := 0
			for _, s := range b {
				if s.IDs == nil {
					got[s.Filter.Key()]++
					n++
					continue
				}
				if len(s.IDs) < 2 || s.Filter.ResourceID != "" || s.BySubject && s.Filter.Subject.ID != "" {
					t.Fatalf("size %d: shape %v with ids %v", size, s.Filter, s.IDs)
				}
				for _, id := range s.IDs {
					got[s.With(id).Key()]++
				}
				if s.BySubject {
					bySubject++
				} else {
					byResource++
				}
				n += len(s.IDs)
			}
			if n > max(size, 1) {
				t.Errorf("size %d: a batch of %d filters", size, n)
			}
		}
		for k, c := range got {
			if !want[k] || c != 1 {
				t.Errorf("size %d: %+v read %d times; given: %v", size, k, c, want[k])
			}
		}
		for k := range want {
			if got[k] == 0 {
				t.Errorf("size %d: %+v never read", size, k)
			}
		}
		if size == 4000 && (byResource != 5 || bySubject != 2) {
			t.Errorf("size %d: %d shapes by resource id and %d by subject id, want 5 and 2", size, byResource, bySubject)
		}
	}
}

// Probes for many subjects on one object, as LookupSubjects makes, are read
// by subject id: one shape that keeps the object.
func TestCoalesceManySubjectsOnOneObject(t *testing.T) {
	var fs []Filter
	for i := range 50 {
		fs = append(fs, Filter{ResourceType: "doc", ResourceID: "d", Relation: "viewer",
			Subject: &SubjectFilter{Type: "user", ID: fmt.Sprintf("u%02d", i), Relation: new("")}})
	}
	b := Coalesce(fs, 4000)
	if len(b) != 1 || len(b[0]) != 1 {
		t.Fatalf("coalesced into %v, want one shape", b)
	}
	s := b[0][0]
	if !s.BySubject || s.Filter.ResourceID != "d" || len(s.IDs) != 50 || s.With("u07").Key() != fs[7].Key() {
		t.Errorf("shape %+v with %d ids, want by subject id, on d, with all 50", s.Filter, len(s.IDs))
	}
}
