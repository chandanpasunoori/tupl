package eval

import (
	"context"
	"strings"
	"testing"
)

const causeSchema = `
definition user {}
definition group {
  relation member: user | group#member
  relation admin: user
}
definition folder {
  relation viewer: user | group#member | user:*
  relation parent: folder
  permission view = viewer + parent->view
}
definition document {
  relation parent: folder
  relation viewer: user | group#member | group#admin | user:*
  relation editor: user
  relation approved: user
  relation banned: user
  permission edit = editor & approved
  permission view = (viewer + edit + parent->view) - banned
}
`

func TestCause(t *testing.T) {
	e := newEnv(t, causeSchema,
		"group:eng#member@user:carol",
		"group:eng#member@user:mallory",
		"group:all#member@group:eng#member",
		"folder:root#viewer@group:all#member",
		"folder:mid#parent@folder:root",
		"folder:q#parent@folder:mid",
		"document:deep#parent@folder:q",
		"document:shallow#parent@folder:root",
		"document:deep#banned@user:mallory",
		"document:pub#viewer@user:*",
		"document:d#editor@user:erin",
		"document:d#editor@user:fay",
		"document:d#approved@user:fay",
		"document:d#approved@user:gus",
		"document:lone#banned@user:hal",
		"folder:empty#parent@folder:root",
		"document:x#viewer@group:ops#admin",
	)
	for _, c := range []struct {
		check string
		want  Result
		cause string
	}{
		// Two nested folders and two nested groups: each repeated step is
		// written once, and the ids are gone.
		{"document:deep#view@user:carol", Allowed, "via document#parent@folder > folder#parent@folder > folder#viewer@group#member > group#member@group#member > group#member@user"},
		{"document:shallow#view@user:carol", Allowed, "via document#parent@folder > folder#viewer@group#member > group#member@group#member > group#member@user"},
		{"document:pub#view@user:nobody", Allowed, "via document#viewer@user:*"},
		{"document:d#view@user:fay", Allowed, "via (document#editor@user & document#approved@user)"},
		{"document:deep#view@user:mallory", Denied, "excluded document#banned"},
		{"document:d#view@user:erin", Denied, "intersection document#approved"},
		// gus has the second term but not the first: the intersection stops
		// at its first term, so this is no closer than having nothing.
		{"document:d#view@user:gus", Denied, CauseNoGrant},
		{"document:deep#view@user:nobody", Denied, CauseUnknownSubject},
		// A subject set is known by its relation too: group:ops#admin is
		// named, group:ops#member is not.
		{"document:x#view@group:ops#member", Denied, CauseUnknownSubject},
		{"document:nothing#view@user:carol", Denied, CauseUnknownResource},
		{"document:lone#view@user:carol", Denied, CauseNoGrant},
	} {
		res, cause, exp, err := e.evaluator().Cause(context.Background(), req(c.check))
		if err != nil || res != c.want || cause != c.cause {
			t.Errorf("%s: got %v %q %v, want %v %q\n%s", c.check, res, cause, err, c.want, c.cause, exp)
		}
		if exp == nil {
			t.Errorf("%s: no explanation", c.check)
		}
	}
}

// A denied intersection lists the terms it had before the one it lacked.
func TestDeniedIntersectionShowsItsTerms(t *testing.T) {
	e := newEnv(t, causeSchema, "document:d#editor@user:erin")
	_, exp, err := e.evaluator().Explain(context.Background(), req("document:d#edit@user:erin"))
	if err != nil {
		t.Fatal(err)
	}
	s := exp.String()
	if !strings.Contains(s, "✓ document:d#editor") || !strings.Contains(s, "✗ document:d#approved") {
		t.Fatalf("the denied intersection doesn't show both terms:\n%s", s)
	}
}

func TestCauseError(t *testing.T) {
	e := newEnv(t, causeSchema)
	if _, cause, _, err := e.evaluator().Cause(context.Background(), req("document:d#nope@user:a")); err == nil || cause != "" {
		t.Fatalf("an unknown permission gave cause %q and error %v", cause, err)
	}
}
