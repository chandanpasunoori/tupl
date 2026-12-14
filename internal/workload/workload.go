// Package workload generates a dataset at the size the spec targets, about
// 5,000 users and 200,000 relationships, for benchmarks and for timing the
// migration tools. The same seed gives the same relationships.
package workload

import (
	"fmt"
	"math/rand/v2"

	"github.com/chandanpasunoori/zbar/tuple"
)

// Schema is the dataset's schema: groups that nest, a tree of folders, and
// documents that inherit from their folder, with bans and public documents.
const Schema = `definition user {}

definition group {
	relation member: user | group#member
}

definition folder {
	relation parent: folder
	relation owner: user
	relation editor: user | group#member
	relation viewer: user | group#member
	permission edit = owner + editor + parent->edit
	permission view = viewer + edit + parent->view
}

definition document {
	relation parent: folder
	relation owner: user
	relation editor: user | group#member
	relation viewer: user | group#member | user:*
	relation banned: user
	permission edit = owner + editor + parent->edit
	permission view = (viewer + edit + parent->view) - banned
}
`

// Size is how much to generate.
type Size struct {
	Users, Groups, Folders, Documents int
	Seed                              uint64
}

// Target is the spec's target size.
var Target = Size{Users: 5000, Groups: 250, Folders: 1000, Documents: 30000, Seed: 1}

// Generate returns the relationships of a dataset of size s.
//
// Each user is in 3 groups, and one group in five is also in another. Each
// folder but the root has a random earlier folder as its parent, so the
// tree is about as deep as the log of its size; the root has an owner and
// nothing else, and every other folder has 2 viewing groups and 1 editing
// group. Each document is in a random folder, with an owner, 3 viewers and
// an editor who are users; one in 60 bans a user, and one in 300 is
// public. A random pick that repeats a relationship is dropped.
func Generate(s Size) []tuple.Relationship {
	r := rand.New(rand.NewPCG(s.Seed, s.Seed))
	var out []tuple.Relationship
	seen := map[string]bool{}
	add := func(res, rel, sub string) {
		s := res + "#" + rel + "@" + sub
		if !seen[s] {
			seen[s] = true
			out = append(out, tuple.MustParse(s))
		}
	}
	user := func() string { return fmt.Sprintf("user:u%d", r.IntN(s.Users)) }
	group := func() string { return fmt.Sprintf("group:g%d#member", r.IntN(s.Groups)) }
	for u := range s.Users {
		for range 3 {
			add(fmt.Sprintf("group:g%d", r.IntN(s.Groups)), "member", fmt.Sprintf("user:u%d", u))
		}
	}
	for g := range s.Groups {
		if g%5 == 0 {
			if other := r.IntN(s.Groups); other != g {
				add(fmt.Sprintf("group:g%d", other), "member", fmt.Sprintf("group:g%d#member", g))
			}
		}
	}
	add("folder:f0", "owner", user())
	for f := 1; f < s.Folders; f++ {
		res := fmt.Sprintf("folder:f%d", f)
		add(res, "parent", fmt.Sprintf("folder:f%d", r.IntN(f)))
		add(res, "viewer", group())
		add(res, "viewer", group())
		add(res, "editor", group())
	}
	for d := range s.Documents {
		res := fmt.Sprintf("document:d%d", d)
		add(res, "parent", fmt.Sprintf("folder:f%d", r.IntN(s.Folders)))
		add(res, "owner", user())
		for range 3 {
			add(res, "viewer", user())
		}
		add(res, "editor", user())
		if d%60 == 0 {
			add(res, "banned", user())
		}
		if d%300 == 0 {
			add(res, "viewer", "user:*")
		}
	}
	return out
}
