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
	fs = append(fs, fs[3], fs[7], Filter{ResourceType: "doc", Relation: "parent"}, Filter{All: true},
		Filter{Subject: sub("user", "alice", nil)}, Filter{ResourceType: "doc", Relation: "parent"})
	want := map[FilterKey]bool{}
	for _, f := range fs {
		want[f.Key()] = true
	}
	for _, size := range []int{0, 1, 2, 3, 7, 22, 23, 24, 100, 4000} {
		got := map[FilterKey]int{}
		for _, b := range Coalesce(fs, size) {
			n := 0
			for _, s := range b {
				if s.IDs == nil {
					got[s.Filter.Key()]++
					n++
					continue
				}
				if len(s.IDs) < 2 || s.Filter.ResourceID != "" {
					t.Fatalf("size %d: shape %v with ids %v", size, s.Filter, s.IDs)
				}
				for _, id := range s.IDs {
					f := s.Filter
					f.ResourceID = id
					got[f.Key()]++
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
	}
}
