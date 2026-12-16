package tuple

import (
	"strings"
	"testing"
	"time"
)

func TestParseValid(t *testing.T) {
	cases := []struct {
		in   string
		want Relationship
		key  string
	}{
		{"document:readme#viewer@user:alice", Relationship{Object{"document", "readme"}, "viewer", Subject{"user", "alice", ""}, 0, Caveat{}}, ""},
		{"document:readme#viewer@team:eng#member", Relationship{Object{"document", "readme"}, "viewer", Subject{"team", "eng", "member"}, 0, Caveat{}}, ""},
		{"document:readme#viewer@user:*", Relationship{Object{"document", "readme"}, "viewer", Subject{"user", "*", ""}, 0, Caveat{}}, ""},
		{"document:readme#viewer@user:alice#...", Relationship{Object{"document", "readme"}, "viewer", Subject{"user", "alice", ""}, 0, Caveat{}}, "document:readme#viewer@user:alice"},
		{"doc:a@example.org#viewer@user:alice@example.com", Relationship{Object{"doc", "a@example.org"}, "viewer", Subject{"user", "alice@example.com", ""}, 0, Caveat{}}, ""},
		{"doc:urn:x:1#viewer@user:y:z#member", Relationship{Object{"doc", "urn:x:1"}, "viewer", Subject{"user", "y:z", "member"}, 0, Caveat{}}, ""},
		{"acme/doc:a#owner@acme/user:auth0|123", Relationship{Object{"acme/doc", "a"}, "owner", Subject{"acme/user", "auth0|123", ""}, 0, Caveat{}}, ""},
		{"doc:a+b=c/d~e%20f#r@u:-_.", Relationship{Object{"doc", "a+b=c/d~e%20f"}, "r", Subject{"u", "-_.", ""}, 0, Caveat{}}, ""},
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
		{"document:readme#viewer@user:alice[mycaveat:[1]]", "must be a JSON object"},
		{"document:readme#viewer@user:alice[1bad]", "caveat"},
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
							r := Relationship{Object{rt, rid}, rel, Subject{st, sid, sr}, 0, Caveat{}}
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

func TestExpiration(t *testing.T) {
	for _, c := range []struct{ in, full string }{
		{"doc:a#viewer@user:alice[expiration:2026-12-31T00:00:00Z]", "doc:a#viewer@user:alice[expiration:2026-12-31T00:00:00Z]"},
		{"doc:a#viewer@user:e@example.org[expiration:2026-12-31T23:59:59.5Z]", "doc:a#viewer@user:e@example.org[expiration:2026-12-31T23:59:59.5Z]"},
		{"doc:a#viewer@team:eng#member[expiration:2026-12-31T00:00:00.000001Z]", "doc:a#viewer@team:eng#member[expiration:2026-12-31T00:00:00.000001Z]"},
		{"doc:a#viewer@user:*[expiration:2027-01-01T05:30:00+05:30]", "doc:a#viewer@user:*[expiration:2027-01-01T00:00:00Z]"},
	} {
		r, err := Parse(c.in)
		if err != nil {
			t.Fatalf("Parse(%q): %v", c.in, err)
		}
		if got := r.Full(); got != c.full {
			t.Errorf("Parse(%q).Full() = %q, want %q", c.in, got, c.full)
		}
		key, _, _ := strings.Cut(c.full, "[")
		if r.String() != key {
			t.Errorf("the key of %q is %q, want %q without the expiration", c.in, r.String(), key)
		}
		again, err := Parse(r.Full())
		if err != nil || again != r {
			t.Errorf("Parse(Full()) of %q = %+v, %v; want %+v", c.in, again, err, r)
		}
	}
	for _, c := range []struct{ in, want string }{
		{"doc:a#v@user:x[expiration:2026-12-31]", "want an RFC 3339 time"},
		{"doc:a#v@user:x[expiration:2026-12-31T00:00:00.0000001Z]", "at most 6 fractional digits"},
		{"doc:a#v@user:x[expiration:1970-01-01T00:00:00Z]", "at the epoch means none"},
		{"doc:a#v@user:x[expiration:1969-12-31T00:00:00Z]", "out of range"},
		{"doc:a#v@user:x[expiration:2026-12-31T00:00:00Z", "unterminated suffix"},
	} {
		if _, err := Parse(c.in); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("Parse(%q) = %v, want an error containing %q", c.in, err, c.want)
		}
	}
	e := ExpiresAt(time.Date(2026, 12, 31, 0, 0, 0, 1500, time.FixedZone("x", 3600)))
	if got := e.Time(); !got.Equal(time.Date(2026, 12, 30, 23, 0, 0, 1000, time.UTC)) || got.Location() != time.UTC {
		t.Errorf("ExpiresAt keeps %v, want the microsecond in UTC", got)
	}
	if e.Expired(e.Time().Add(-time.Microsecond)) || !e.Expired(e.Time()) || Expiration(0).Expired(time.Now()) {
		t.Error("Expired: want false just before, true at the expiration, and never for none")
	}
}

func TestCaveat(t *testing.T) {
	for _, c := range []struct{ in, full string }{
		{"doc:a#viewer@user:x[ip]", "doc:a#viewer@user:x[ip]"},
		// The context comes out canonical: compact, keys sorted, numbers as
		// written, and a ] inside a string doesn't end it.
		{`doc:a#viewer@user:x[ip:{ "b": 2.50, "a": "x]" }]`, `doc:a#viewer@user:x[ip:{"a":"x]","b":2.50}]`},
		{"doc:a#viewer@user:x[acme/ip:{}][expiration:2026-12-31T00:00:00Z]", "doc:a#viewer@user:x[acme/ip:{}][expiration:2026-12-31T00:00:00Z]"},
		{`doc:a#viewer@team:t#member[expiration:2026-12-31T00:00:00Z][ip:{"n":1}]`, `doc:a#viewer@team:t#member[ip:{"n":1}][expiration:2026-12-31T00:00:00Z]`},
	} {
		r, err := Parse(c.in)
		if err != nil {
			t.Fatalf("Parse(%q): %v", c.in, err)
		}
		if got := r.Full(); got != c.full {
			t.Errorf("Parse(%q).Full() = %q, want %q", c.in, got, c.full)
		}
		key, _, _ := strings.Cut(c.full, "[")
		if r.String() != key {
			t.Errorf("the key of %q is %q, want %q", c.in, r.String(), key)
		}
		if again, err := Parse(r.Full()); err != nil || again != r {
			t.Errorf("Parse(Full()) of %q = %+v, %v; want %+v", c.in, again, err, r)
		}
	}
	big := `{"a":"` + strings.Repeat("x", MaxContextBytes) + `"}`
	for _, c := range []struct{ in, want string }{
		{"doc:a#v@user:x[ip][ip2]", "two caveats"},
		{"doc:a#v@user:x[ip:{}][ip:{}]", "two caveats"},
		{`doc:a#v@user:x[ip:{"a":1}`, "unterminated suffix"},
		{`doc:a#v@user:x[ip:{"a":1} ]`, "unterminated suffix"},
		{`doc:a#v@user:x[ip:"text"]`, "must be a JSON object"},
		{"doc:a#v@user:x[ip:" + big + "]", "the limit is 4096"},
		{"doc:a#v@user:x[expiration]", "invalid expiration"},
		{"doc:a#v@user:x[ip]junk", "expected [ after the subject"},
	} {
		if _, err := Parse(c.in); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("Parse(%.60q) = %v, want an error containing %q", c.in, err, c.want)
		}
	}
	if err := (Caveat{Name: "expiration"}).Validate(); err == nil {
		t.Error("a caveat named expiration is valid")
	}
	if err := (Caveat{Name: "ip", Context: `{ "a": 1 }`}).Validate(); err == nil {
		t.Error("a context that isn't canonical is valid")
	}
}
