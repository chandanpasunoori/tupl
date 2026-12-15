package schema

import (
	"errors"
	"strings"
	"testing"

	"github.com/chandanpasunoori/tupl/tuple"
)

func TestCheckSample(t *testing.T) {
	s, err := Load(readFile(t, "sample.zed"))
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Warnings) != 0 {
		t.Fatalf("warnings: %v", s.Warnings)
	}
	if m := s.Member("document", "view"); m == nil || m.Kind != Permission {
		t.Fatalf("document#view: %+v", m)
	}
	if s.Member("document", "nope") != nil || s.Member("nope", "view") != nil {
		t.Fatal("lookup of a missing member should be nil")
	}
}

func TestCheckErrors(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want []string
	}{
		{"duplicate definition", "definition user {}\ndefinition user {}",
			[]string{`2:1: definition "user" is already defined at 1:1`}},
		{"duplicate member", "definition user {}\ndefinition doc {\n relation v: user\n permission v = v\n}",
			[]string{`4:2: "v" is already defined in "doc" at 3:2`}},
		{"unknown type", "definition doc {\n relation v: usr\n}",
			[]string{`2:14: unknown type "usr" in relation doc#v`}},
		{"unknown subject relation", "definition team {}\ndefinition doc {\n relation v: team#member\n}",
			[]string{`3:14: type "team" has no relation or permission "member"`}},
		{"duplicate type ref", "definition user {}\ndefinition doc {\n relation v: user | user\n}",
			[]string{`3:21: user is listed twice in relation "v"`}},
		{"unknown ref", "definition doc {\n permission v = viewer\n}",
			[]string{`2:17: "doc" has no relation or permission "viewer"`}},
		{"unknown arrow left", "definition doc {\n permission v = parent->view\n}",
			[]string{`2:17: "doc" has no relation "parent"`}},
		{"arrow left is a permission", "definition doc {\n relation p: doc\n permission q = p\n permission v = q->v\n}",
			[]string{`4:17: the left side of q->v must be a relation, but "q" is a permission`}},
		{"arrow over wildcard", "definition user {}\ndefinition doc {\n relation p: doc | user:*\n permission v = p->v\n}",
			[]string{`4:17: p->v walks relation "p", which allows the wildcard user:*; wildcards can't be used on the left side of an arrow`}},
		{"arrow over transitive wildcard", "definition user {}\ndefinition group {\n relation member: user:* | group#member\n permission v = member\n}\ndefinition doc {\n relation p: group#member\n permission v = p->v\n}",
			[]string{`8:17: p->v walks relation "p", which reaches a wildcard through group#member (group#member allows user:*); wildcards can't be used on the left side of an arrow`}},
		{"arrow right missing everywhere", "definition folder {}\ndefinition doc {\n relation p: folder\n permission v = p->view\n}",
			[]string{`4:20: p->view: none of the types of "p" (folder) has a relation or permission "view"`}},
		{"self reference", "definition doc {\n permission v = v\n}",
			[]string{`2:2: permission "v" refers to itself: v -> v`}},
		{"indirect self reference", "definition user {}\ndefinition doc {\n relation r: user\n permission a = b + r\n permission b = r & c\n permission c = a - r\n}",
			[]string{`4:2: permission "a" refers to itself: a -> b -> c -> a`}},
		{"several errors in order", "definition doc {\n relation v: nope\n permission x = missing\n}\ndefinition doc {}",
			[]string{`2:14: unknown type "nope"`, `3:17: "doc" has no relation or permission "missing"`, `5:1: definition "doc" is already defined at 1:1`}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Load(c.src)
			var es Errors
			if !errors.As(err, &es) {
				t.Fatalf("got %v, want type errors", err)
			}
			if len(es) != len(c.want) {
				t.Fatalf("got %d errors:\n%v\nwant %d", len(es), err, len(c.want))
			}
			for i, w := range c.want {
				if !strings.HasPrefix(es[i].Error(), w) {
					t.Errorf("error %d:\n got %q\nwant %q", i, es[i], w)
				}
			}
		})
	}
}

func TestCheckWarnings(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want []string
	}{
		{"arrow over subject set", "definition user {}\ndefinition group {\n relation member: user\n permission view = member\n}\ndefinition doc {\n relation p: group#member\n permission v = p->view\n}",
			[]string{`8:17: p->view walks relation "p", which allows the subject set group#member; the arrow goes to the group object and ignores #member`}},
		{"arrow right missing on some types", "definition org {}\ndefinition folder {\n relation r: folder\n permission view = r\n}\ndefinition doc {\n relation p: folder | org\n permission v = p->view\n}",
			[]string{`8:20: p->view grants nothing through "org", which has no "view"`}},
		{"negative recursion", "definition user {}\ndefinition group {\n relation member: user\n relation excluded: group#effective\n permission effective = member - excluded\n}",
			[]string{`5:2: permission "effective" can depend on itself through the right side of "-"`}},
		{"positive recursion is fine", "definition user {}\ndefinition group {\n relation member: user | group#member\n relation banned: user | group#member\n permission allowed = member - banned\n}",
			nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, err := Load(c.src)
			if err != nil {
				t.Fatal(err)
			}
			if len(s.Warnings) != len(c.want) {
				t.Fatalf("got %d warnings:\n%v\nwant %d", len(s.Warnings), s.Warnings, len(c.want))
			}
			for i, w := range c.want {
				if !strings.HasPrefix(s.Warnings[i].Error(), w) {
					t.Errorf("warning %d:\n got %q\nwant %q", i, s.Warnings[i], w)
				}
			}
		})
	}
}

func TestAllows(t *testing.T) {
	s, err := Load("definition user {}\ndefinition team { relation member: user\n relation admin: user }\ndefinition doc {\n relation v: user | user:* | team#member\n relation o: user\n relation t: team#member\n relation pt: team\n permission p = v\n}")
	if err != nil {
		t.Fatal(err)
	}
	v, o, p := s.Member("doc", "v"), s.Member("doc", "o"), s.Member("doc", "p")
	ts, pt := s.Member("doc", "t"), s.Member("doc", "pt")
	sub := func(s string) tuple.Subject {
		x, err := tuple.ParseSubject(s)
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	cases := []struct {
		m    *Member
		s    string
		want bool
	}{
		{v, "user:alice", true},
		{v, "user:*", true},
		{v, "team:eng#member", true},
		{v, "team:eng", false},
		{v, "team:*", false},
		{v, "user:alice#member", false},
		{v, "service:alice", false},
		{o, "user:alice", true},
		{o, "user:*", false},
		{p, "user:alice", false},
		{v, "team:eng#admin", false},
		{ts, "team:eng#member", true},
		{ts, "team:eng#admin", false},
		{ts, "team:eng", false},
		{ts, "team:*", false},
		{pt, "team:eng", true},
		{pt, "team:eng#member", false},
		{pt, "team:*", false},
		{o, "user:alice#member", false},
	}
	for _, c := range cases {
		if got := c.m.Allows(sub(c.s)); got != c.want {
			t.Errorf("%s allows %s = %v, want %v", c.m.Name, c.s, got, c.want)
		}
	}
}
