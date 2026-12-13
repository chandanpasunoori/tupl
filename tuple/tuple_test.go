package tuple

import (
	"strings"
	"testing"
)

func TestParseValid(t *testing.T) {
	cases := []struct {
		in   string
		want Relationship
		key  string
	}{
		{"document:readme#viewer@user:alice", Relationship{Object{"document", "readme"}, "viewer", Subject{"user", "alice", ""}}, ""},
		{"document:readme#viewer@team:eng#member", Relationship{Object{"document", "readme"}, "viewer", Subject{"team", "eng", "member"}}, ""},
		{"document:readme#viewer@user:*", Relationship{Object{"document", "readme"}, "viewer", Subject{"user", "*", ""}}, ""},
		{"document:readme#viewer@user:alice#...", Relationship{Object{"document", "readme"}, "viewer", Subject{"user", "alice", ""}}, "document:readme#viewer@user:alice"},
		{"doc:a@example.org#viewer@user:alice@example.com", Relationship{Object{"doc", "a@example.org"}, "viewer", Subject{"user", "alice@example.com", ""}}, ""},
		{"doc:urn:x:1#viewer@user:y:z#member", Relationship{Object{"doc", "urn:x:1"}, "viewer", Subject{"user", "y:z", "member"}}, ""},
		{"acme/doc:a#owner@acme/user:auth0|123", Relationship{Object{"acme/doc", "a"}, "owner", Subject{"acme/user", "auth0|123", ""}}, ""},
		{"doc:a+b=c/d~e%20f#r@u:-_.", Relationship{Object{"doc", "a+b=c/d~e%20f"}, "r", Subject{"u", "-_.", ""}}, ""},
	}
	for _, c := range cases {
		got, err := Parse(c.in)
		if err != nil {
			t.Fatalf("Parse(%q): %v", c.in, err)
		}
		if got != c.want {
			t.Fatalf("Parse(%q) = %+v, want %+v", c.in, got, c.want)
		}
		key := c.key
		if key == "" {
			key = c.in
		}
		if got.String() != key {
			t.Fatalf("String() = %q, want %q", got.String(), key)
		}
	}
}

func TestParseInvalid(t *testing.T) {
	cases := []struct{ in, msg string }{
		{"", "expected type:id"},
		{"document", "expected type:id"},
		{"document:readme", "missing #relation"},
		{"document:readme#viewer", "missing @subject"},
		{"document:readme#viewer@", "expected type:id"},
		{"document:readme#viewer@user", "expected type:id"},
		{"document:readme#viewer@user:", "id is empty"},
		{"document:#viewer@user:alice", "id is empty"},
		{":readme#viewer@user:alice", "type is empty"},
		{"Document:readme#viewer@user:alice", "not valid"},
		{"document:readme#Viewer@user:alice", "not valid"},
		{"document:read me#viewer@user:alice", "isn't allowed"},
		{"document:readme#viewer@user:al ice", "isn't allowed"},
		{"document:readme#viewer@user:alice#", "empty relation"},
		{"document:readme#viewer@user:alice#a#b", "not valid"},
		{"document:*#viewer@user:alice", "isn't allowed"},
		{"document:readme#viewer@user:*#member", "can't have a relation"},
		{"document:readme#viewer@user:a*", "isn't allowed"},
		{"document:readme#viewer@user:alice[mycaveat]", "not supported yet"},
		{"document:readme#viewer@user:alice[expiration:2026-01-01T00:00:00Z]", "not supported yet"},
		{"document:re\nadme#viewer@user:alice", "isn't allowed"},
		{"document:readme#viewer@user:" + strings.Repeat("a", 1025), "longer than"},
		{"a/:x#r@u:v", "not valid"},
		{"doc:x#r@u:é", "isn't allowed"},
	}
	for _, c := range cases {
		_, err := Parse(c.in)
		if err == nil {
			t.Fatalf("Parse(%q) succeeded, want error containing %q", c.in, c.msg)
		}
		if !strings.Contains(err.Error(), c.msg) {
			t.Fatalf("Parse(%q) error %q, want it to contain %q", c.in, err, c.msg)
		}
	}
}

// Every relationship over a small alphabet that includes the separator
// characters allowed in ids must have its own key, and the key must parse back
// to the same relationship.
func TestKeysAreInjective(t *testing.T) {
	types := []string{"t", "u", "a/b"}
	rels := []string{"r", "s"}
	alphabet := []string{"a", "@", ":", "%", ".", "#"}
	var ids []string
	for _, x := range alphabet {
		ids = append(ids, x)
		for _, y := range alphabet {
			ids = append(ids, x+y)
		}
	}
	// '#' ends an id when parsing, so ids must never contain it.
	valid := ids[:0]
	for _, id := range ids {
		err := ValidateID(id)
		if strings.Contains(id, "#") {
			if err == nil {
				t.Fatalf("ValidateID(%q) accepted '#'", id)
			}
			continue
		}
		if err != nil {
			t.Fatalf("ValidateID(%q): %v", id, err)
		}
		valid = append(valid, id)
	}
	ids = valid
	subjIDs := append([]string{Wildcard}, ids...)
	seen := map[string]Relationship{}
	for _, rt := range types {
		for _, rid := range ids {
			for _, rel := range rels {
				for _, st := range types {
					for _, sid := range subjIDs {
						for _, sr := range []string{"", "r"} {
							if sid == Wildcard && sr != "" {
								continue
							}
							r := Relationship{Object{rt, rid}, rel, Subject{st, sid, sr}}
							if err := r.Validate(); err != nil {
								t.Fatalf("%+v: %v", r, err)
							}
							k := r.String()
							if prev, ok := seen[k]; ok {
								t.Fatalf("key %q shared by %+v and %+v", k, prev, r)
							}
							seen[k] = r
							back, err := Parse(k)
							if err != nil {
								t.Fatalf("Parse(%q): %v", k, err)
							}
							if back != r {
								t.Fatalf("Parse(%q) = %+v, want %+v", k, back, r)
							}
						}
					}
				}
			}
		}
	}
	if len(seen) < 30000 {
		t.Fatalf("only %d relationships generated", len(seen))
	}
}

func TestValidateID(t *testing.T) {
	for _, id := range []string{"a#b", "#", "a*", "*a", "*", "a b", "a\tb", "a\n", "a[b", "a]", "é", "a\x00", "a\"b", "a'b", "a,b", "a;b", "a\\b", "a?b", "a&b", "a!b", "a$b", "a^b", "a`b", "a{b", "a<b", ""} {
		if ValidateID(id) == nil {
			t.Errorf("ValidateID(%q) accepted it", id)
		}
	}
	for _, id := range []string{"a", "A", "0", "alice@example.com", "urn:x:1", "auth0|123", "a+b=c/d~e%20f", "-_.", strings.Repeat("x", 1024)} {
		if err := ValidateID(id); err != nil {
			t.Errorf("ValidateID(%q): %v", id, err)
		}
	}
}

func TestTypedSubjectsDiffer(t *testing.T) {
	a := MustParse("doc:1#viewer@user:alice")
	b := MustParse("doc:1#viewer@service:alice")
	if a.String() == b.String() || a.Subject == b.Subject {
		t.Fatal("subjects of different types must differ")
	}
}

func FuzzParse(f *testing.F) {
	for _, s := range []string{
		"document:readme#viewer@user:alice",
		"document:readme#viewer@team:eng#member",
		"document:readme#viewer@user:*",
		"doc:a@b#r@u:c:d#e",
		"x:y#z@w:v#...",
		"a/b:c#d@e/f:g",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		r, err := Parse(s)
		if err != nil {
			return
		}
		k := r.String()
		back, err := Parse(k)
		if err != nil {
			t.Fatalf("Parse(%q) ok but Parse(String()=%q): %v", s, k, err)
		}
		if back != r {
			t.Fatalf("round trip %q -> %q -> %+v, want %+v", s, k, back, r)
		}
		if k != s && !strings.HasSuffix(s, "#"+Ellipsis) {
			t.Fatalf("Parse(%q) accepted a non-canonical form, key %q", s, k)
		}
	})
}
