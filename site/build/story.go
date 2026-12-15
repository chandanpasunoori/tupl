package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/chandanpasunoori/tupl"
	"github.com/chandanpasunoori/tupl/datastore/memory"
	"github.com/chandanpasunoori/tupl/eval"
	"github.com/chandanpasunoori/tupl/tuple"
)

// The landing page's example: four people ask to view the readme. Their
// answers, and why, come from the engine when the site is built, so the
// page can't claim what the engine doesn't do.

const storySchema = `definition user {}

definition folder {
	relation viewer: user
	permission view = viewer
}

definition document {
	relation parent: folder
	relation editor: user
	relation banned: user
	permission edit = editor
	permission view = (edit + parent->view) - banned
}`

var storyRelationships = []string{
	"document:readme#editor@user:alice",
	"document:readme#parent@folder:docs",
	"folder:docs#viewer@user:bob",
	"folder:docs#viewer@user:mallory",
	"document:readme#banned@user:mallory",
}

// The people, in the order the hero shows them, and what the drawing
// expects of each: it draws the grants and the ban, not the answers.
var storyPeople = []struct {
	id      string
	allowed bool
}{{"alice", true}, {"bob", true}, {"mallory", false}, {"carol", false}}

type story struct {
	Schema        string      `json:"schema"`
	Relationships []string    `json:"relationships"`
	Checks        []storyStep `json:"checks"`
}

type storyStep struct {
	Subject string   `json:"subject"`
	Allowed bool     `json:"allowed"`
	Why     []string `json:"why"`    // the relationships that decided it, or the reason none did
	Banned  bool     `json:"banned"` // Why holds what excluded the subject
	Tree    string   `json:"tree"`   // the explanation, as tupl prints it
}

func tellStory() (*story, error) {
	ctx := context.Background()
	z := tupl.New(memory.New())
	if _, err := z.WriteSchema(ctx, storySchema); err != nil {
		return nil, err
	}
	var rels []tupl.Relationship
	for _, s := range storyRelationships {
		r, err := tuple.Parse(s)
		if err != nil {
			return nil, err
		}
		rels = append(rels, r)
	}
	if _, err := z.Grant(ctx, rels...); err != nil {
		return nil, err
	}
	st := &story{Schema: storySchema, Relationships: storyRelationships}
	for _, p := range storyPeople {
		ok, e, err := z.Explain(ctx, tupl.User(p.id).Can("view").On("document", "readme"))
		if err != nil {
			return nil, err
		}
		if ok != p.allowed {
			return nil, fmt.Errorf("the story says %s is allowed=%v, the engine says %v", p.id, p.allowed, ok)
		}
		w, banned := why(e)
		st.Checks = append(st.Checks, storyStep{Subject: "user:" + p.id, Allowed: ok, Why: w, Banned: banned, Tree: strings.TrimRight(e.String(), "\n")})
	}
	return st, nil
}

// why is what decided an explanation: the relationships of an allowed
// proof, the ones that excluded the subject (and then excluded is true), or
// the notes of where each path stopped.
func why(e *eval.Explanation) (out []string, excluded bool) {
	var walk func(e *eval.Explanation, granting bool)
	walk = func(e *eval.Explanation, granting bool) {
		if e.Kind == eval.KindExclusion && len(e.Children) == 2 && e.Children[0].Allowed && !e.Allowed {
			// Allowed but for the exclusion: what excluded it.
			excluded = true
			walk(e.Children[1], true)
			return
		}
		switch {
		case granting && e.Tuple != "" && e.Allowed:
			out = append(out, e.Tuple)
		case !granting && e.Note != "" && e.Object.Type != "":
			out = append(out, fmt.Sprintf("%s:%s#%s: %s", e.Object.Type, e.Object.ID, e.Relation, e.Note))
		case !granting && e.Note != "":
			out = append(out, e.Note)
		}
		for _, c := range e.Children {
			if granting && !c.Allowed {
				continue
			}
			if granting && e.Kind == eval.KindExclusion && c != e.Children[0] {
				continue
			}
			walk(c, granting)
		}
	}
	walk(e, e.Allowed)
	return out, excluded
}
