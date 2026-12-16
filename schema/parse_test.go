package schema

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/chandanpasunoori/tupl/tuple"
)

func mustParse(t *testing.T, src string) *File {
	t.Helper()
	f, err := Parse(src)
	if err != nil {
		t.Fatalf("Parse: %v\n%s", err, src)
	}
	return f
}

func readFile(t testing.TB, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestParseSample(t *testing.T) {
	f := mustParse(t, readFile(t, "sample.zed"))
	var names []string
	for _, d := range f.Definitions {
		names = append(names, d.Name)
	}
	if got := strings.Join(names, ","); got != "user,team,folder,document" {
		t.Fatalf("definitions %s", got)
	}
	doc := f.Definitions[3]
	if len(doc.Members) != 7 {
		t.Fatalf("document has %d members", len(doc.Members))
	}
	viewer := f.Definitions[2].Members[2]
	if viewer.Kind != Relation || viewer.Name != "viewer" || len(viewer.Types) != 3 {
		t.Fatalf("folder viewer: %+v", viewer)
	}
	if !viewer.Types[1].Wildcard || viewer.Types[1].Type != "user" {
		t.Fatalf("expected user:*, got %v", viewer.Types[1])
	}
	if viewer.Types[2].Type != "team" || viewer.Types[2].Relation != "member" {
		t.Fatalf("expected team#member, got %v", viewer.Types[2])
	}
	view := doc.Members[6]
	ex, ok := view.Expr.(*Exclude)
	if !ok {
		t.Fatalf("view is %T", view.Expr)
	}
	u, ok := ex.Base.(*Union)
	if !ok || len(u.Items) != 3 {
		t.Fatalf("view base: %#v", ex.Base)
	}
	if a, ok := u.Items[2].(*Arrow); !ok || a.Left != "parent" || a.Right != "view" {
		t.Fatalf("parent->view: %#v", u.Items[2])
	}
	if r, ok := ex.Sub.(*Ref); !ok || r.Name != "banned" {
		t.Fatalf("banned: %#v", ex.Sub)
	}
	if view.Pos != (Pos{Line: 22, Col: 3}) {
		t.Fatalf("view at %v", view.Pos)
	}
}

// SpiceDB's precedence: + binds tightest, then &, then -. Format writes the
// grouping out with parentheses.
func TestPrecedence(t *testing.T) {
	cases := map[string]string{
		"a + b - c":       "(a + b) - c",
		"a - b + c":       "a - (b + c)",
		"a + b & c":       "(a + b) & c",
		"a & b + c":       "a & (b + c)",
		"a & b - c":       "(a & b) - c",
		"a - b & c":       "a - (b & c)",
		"a - b - c":       "a - b - c",
		"a - (b - c)":     "a - (b - c)",
		"(a - b) - c":     "a - b - c",
		"a + (b + c)":     "a + b + c",
		"(a & b) & c":     "a & b & c",
		"a->b + c->d":     "a->b + c->d",
		"a + b & c - d":   "((a + b) & c) - d",
		"a - b & c + d":   "a - (b & (c + d))",
		"((a))":           "a",
		"nil + a":         "nil + a",
		"(a + b) & (c-d)": "(a + b) & (c - d)",
	}
	for in, want := range cases {
		src := "definition t {\n relation a: t\n relation b: t\n relation c: t\n relation d: t\n permission p = " + in + "\n}"
		f := mustParse(t, src)
		got := FormatExpr(f.Definitions[0].Members[4].Expr)
		if got != want {
			t.Errorf("%s: got %s, want %s", in, got, want)
		}
	}
}

func TestParseErrors(t *testing.T) {
	cases := []struct{ src, want string }{
		{"definition", "1:11: expected a type name, found end of file"},
		{"definition User {}", `1:12: type "User" is not valid`},
		{"definition user", `1:16: expected "{", found end of file`},
		{"definition user {", `1:18: definition "user" is missing its closing "}"`},
		{"definition user { relation }", "1:28: expected a relation name, found \"}\""},
		{"definition user { relation x }", `1:30: expected ":", found "}"`},
		{"definition user { relation x: }", "1:31: expected a type name, found \"}\""},
		{"definition user { relation x: user | }", "1:38: expected a type name"},
		{"definition user { relation Viewer: user }", `1:28: "Viewer" is not a valid name`},
		{"definition user { relation nil: user }", `1:28: expected a relation name, found keyword "nil"`},
		{"definition user { relation x: user:foo }", `1:36: expected "*", found name "foo"`},
		{"definition user { relation x: user# }", `1:37: expected a relation name after #`},
		{"definition user { permission p: user }", `1:31: permissions are defined with "=", not ":"`},
		{"definition user { permission p = }", "1:34: expected a relation, permission, nil or \"(\", found \"}\""},
		{"definition user { permission p = a + }", "1:38: expected a relation, permission, nil or \"(\""},
		{"definition user { permission p = (a }", `1:37: expected ")", found "}"`},
		{"definition user { permission p = a-> }", "1:38: expected a relation or permission name after ->"},
		{"definition user { permission p = (a)->b }", "1:37: the left side of -> must be a relation name, not an expression"},
		{"definition user { permission p = nil->b }", "1:37: the left side of -> must be a relation name, not nil"},
		{"definition user { permission p = a->b->c }", "1:38: nested arrows (a->b->c) are not supported yet"},
		{"definition user { permission p = a b }", `1:36: expected "relation", "permission" or "}", found name "b"`},
		{"definition user { permission p = a\n relation x: user\n permission q = 1 }", "3:17: names must start with a letter"},
		{"definition user { permission p = a $ b }", "1:36: unexpected character '$'"},
		{"definition user { /* open", "1:19: unterminated /* comment"},
		{"relation x: user", `1:1: expected "definition", found keyword "relation"`},
		{"definition user {} }", `1:20: expected "definition", found "}"`},
		{"definition doc { relation v: user }\ndefinition é {}", "2:12: unexpected character 'é'"},
	}
	for _, c := range cases {
		_, err := Parse(c.src)
		if err == nil {
			t.Errorf("%q: no error, want %q", c.src, c.want)
			continue
		}
		if !strings.HasPrefix(err.Error(), c.want) {
			t.Errorf("%q:\n got %q\nwant %q", c.src, err, c.want)
		}
	}
}

// An expression may nest parentheses 32 deep and hold 256 terms. Past that
// the parser stops with an error where the limit was crossed, before it
// recurses any deeper: 2,000,000 parentheses once overflowed the stack and
// killed the process.
func TestExpressionLimits(t *testing.T) {
	def := func(e string) string {
		return "definition user {}\ndefinition doc {\n\trelation x: user\n\tpermission p = " + e + "\n}\n"
	}
	nest := func(n int) string { return strings.Repeat("(", n) + "x" + strings.Repeat(")", n) }
	chain := func(op string, n int) string { return "x" + strings.Repeat(" "+op+" x", n-1) }
	for _, ok := range []string{nest(MaxExprDepth), chain("-", MaxExprTerms), chain("+", MaxExprTerms), chain("&", MaxExprTerms),
		"(" + chain("-", MaxExprTerms/2) + ") + " + chain("+", MaxExprTerms/2),
		// Depth is nesting, not a count: many groups side by side are fine.
		strings.Repeat("(x - x) + ", 3*MaxExprDepth) + "x"} {
		if _, err := Load(def(ok)); err != nil {
			t.Errorf("%.60s…: %v", ok, err)
		}
	}
	for _, c := range []struct{ expr, want string }{
		{nest(MaxExprDepth + 1), "4:49: the expression nests parentheses more than 32 deep"},
		{nest(2_000_000), "4:49: the expression nests parentheses more than 32 deep"},
		{chain("-", MaxExprTerms+1), "4:1041: the expression has more than 256 terms"},
		{chain("+", 400_000), "4:1041: the expression has more than 256 terms"},
		{"(" + chain("&", MaxExprTerms) + ") - y", "4:1043: the expression has more than 256 terms"},
	} {
		_, err := Parse(def(c.expr))
		if err == nil || !strings.HasPrefix(err.Error(), c.want) {
			t.Errorf("%.40s…: %v, want %q", c.expr, err, c.want)
		}
	}
	// The limits are per expression, not per schema.
	var b strings.Builder
	b.WriteString("definition user {}\ndefinition doc {\n\trelation x: user\n")
	for i := range 20 {
		fmt.Fprintf(&b, "\tpermission p%d = %s\n", i, chain("+", MaxExprTerms))
	}
	b.WriteString("}\n")
	if _, err := Load(b.String()); err != nil {
		t.Errorf("20 permissions at the limit: %v", err)
	}
}

// Refusing a schema of 2,000,000 nested parentheses costs a few tokens, not
// a token per character: it once allocated over a gigabyte per request.
func TestDeepNestingStopsEarly(t *testing.T) {
	src := "definition doc {\n permission p = " + strings.Repeat("(", 2_000_000) + "x" + strings.Repeat(")", 2_000_000) + "\n}\n"
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, err := Parse(src)
	runtime.ReadMemStats(&after)
	if err == nil || !strings.Contains(err.Error(), "more than 32 deep") {
		t.Fatal(err)
	}
	if n := after.TotalAlloc - before.TotalAlloc; n > 1<<20 {
		t.Errorf("refusing it allocated %d bytes", n)
	}
}

func TestFormatExprShort(t *testing.T) {
	f, err := Parse("definition user {}\ndefinition doc { relation viewer: user\n permission p = " + strings.Repeat("viewer - ", 255) + "viewer }")
	if err != nil {
		t.Fatal(err)
	}
	e := f.Definitions[1].Members[1].Expr
	if got := FormatExprShort(e, 30); got != "viewer - viewer - viewer - vie…" {
		t.Errorf("%q", got)
	}
	if got, full := FormatExprShort(e, 1<<20), FormatExpr(e); got != full {
		t.Errorf("under the limit it's FormatExpr: %d vs %d bytes", len(got), len(full))
	}
	if got := FormatExprShort(&Ref{Name: "é"}, 1); got != "…" {
		t.Errorf("a cut never splits a character: %q", got)
	}
}

func TestNotSupportedYet(t *testing.T) {
	cases := []struct{ src, want string }{
		{"definition doc { relation p: doc\n permission v = p.any(v) }", "2:18: arrow functions (.any, .all) are not supported yet"},
		{"definition doc { relation p: doc\n permission v = p.all(v) }", "2:18: arrow functions (.any, .all) are not supported yet"},
		{"import \"other.zed\"", "1:1: \"import\" is not supported yet"},
		{"partial view_partial {}", "1:1: \"partial\" is not supported yet"},
	}
	for _, c := range cases {
		_, err := Parse(c.src)
		if err == nil || !strings.HasPrefix(err.Error(), c.want) {
			t.Errorf("%q:\n got %v\nwant %q", c.src, err, c.want)
		}
	}
}

func TestEllipsisTypeRef(t *testing.T) {
	f := mustParse(t, "definition user {}\ndefinition doc { relation v: user#... }")
	if got := FormatMember(f.Definitions[1].Members[0]); got != "relation v: user" {
		t.Fatal(got)
	}
}

func TestFormatSample(t *testing.T) {
	want := `definition user {}

definition team {
	relation member: user | team#member
}

definition folder {
	relation parent: folder
	relation owner: user
	relation viewer: user | user:* | team#member
	permission view = viewer + owner + parent->view
	permission edit = owner + parent->edit
}

definition document {
	relation parent: folder
	relation owner: user
	relation editor: user | team#member
	relation viewer: user | team#member
	relation banned: user
	permission edit = owner + editor + parent->edit
	permission view = (viewer + edit + parent->view) - banned
}
`
	got := Format(mustParse(t, readFile(t, "sample.zed")))
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestFormatComments(t *testing.T) {
	want := `// Header comment.

/* The user type. */
definition user {} // people

definition acme/doc {
	// documents
	/** owners can do anything */
	relation owner: user // trailing
	relation viewer: user | user:* /* public */ /* links */

	// blank lines collapse to one
	// inner comment moves above
	permission view = viewer + owner
	permission nothing = nil
	// end of doc
}

// the end
`
	src := readFile(t, "comments.zed")
	got := Format(mustParse(t, src))
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	assertRoundTrip(t, src)
}

func TestFormatEdgeCases(t *testing.T) {
	cases := map[string]string{
		"":                                      "",
		"// only a comment":                     "// only a comment\n",
		"definition a { // c\n}":                "definition a {\n\t// c\n}\n",
		"definition a {\n\n relation x: a\n\n}": "definition a {\n\trelation x: a\n}\n",
		"definition a {}\n\n\n// end":           "definition a {}\n\n// end\n",
		"definition a {}\n// end":               "definition a {}\n// end\n",
		"definition a {\n relation x: a\n\n // e\n}":   "definition a {\n\trelation x: a\n\n\t// e\n}\n",
		"definition a { relation x: a relation y: a }": "definition a {\n\trelation x: a\n\trelation y: a\n}\n",
		"/* a\n   b */ definition a {}":                "/* a\n   b */\ndefinition a {}\n",
		"definition a { relation /* in */ x: a }":      "definition a {\n\t/* in */\n\trelation x: a\n}\n",
		"definition /* in */ a {}":                     "/* in */\ndefinition a {}\n",
	}
	for in, want := range cases {
		got := Format(mustParse(t, in))
		if got != want {
			t.Errorf("%q:\n got %q\nwant %q", in, got, want)
		}
		assertRoundTrip(t, in)
	}
}

func TestMixedOperatorWarning(t *testing.T) {
	s, err := Load("definition user {}\ndefinition doc {\n relation a: user\n relation b: user\n relation c: user\n permission p = a + b - c\n permission q = (a + b) - c\n permission r = a + b + c\n}")
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Warnings) != 1 {
		t.Fatalf("warnings: %v", s.Warnings)
	}
	want := `6:2: permission "p" mixes operators without parentheses; it means (a + b) - c`
	if s.Warnings[0].Error() != want {
		t.Fatalf("got %q", s.Warnings[0])
	}
}

// clearPositions zeroes every position and parse warning, so ASTs can be
// compared structurally.
func clearPositions(f *File) {
	f.warnings = nil
	for _, d := range f.Definitions {
		d.Pos = Pos{}
		for _, m := range d.Members {
			m.Pos = Pos{}
			for _, t := range m.Types {
				t.Pos = Pos{}
			}
			clearExpr(m.Expr)
		}
	}
}

func clearExpr(e Expr) {
	switch e := e.(type) {
	case *Union:
		e.Pos = Pos{}
		for _, x := range e.Items {
			clearExpr(x)
		}
	case *Intersect:
		e.Pos = Pos{}
		for _, x := range e.Items {
			clearExpr(x)
		}
	case *Exclude:
		e.Pos = Pos{}
		clearExpr(e.Base)
		clearExpr(e.Sub)
	case *Ref:
		e.Pos = Pos{}
	case *Arrow:
		e.Pos, e.RightPos = Pos{}, Pos{}
	case *Nil:
		e.Pos = Pos{}
	}
}

// assertRoundTrip checks that parse(fmt(src)) equals parse(src) and that
// formatting is idempotent.
func assertRoundTrip(t testing.TB, src string) {
	t.Helper()
	a, err := Parse(src)
	if err != nil {
		return
	}
	out := Format(a)
	b, err := Parse(out)
	if err != nil {
		t.Fatalf("formatted output doesn't parse: %v\ninput %q\noutput %q", err, src, out)
	}
	if again := Format(b); again != out {
		t.Fatalf("format is not idempotent\ninput %q\nonce  %q\ntwice %q", src, out, again)
	}
	clearPositions(a)
	clearPositions(b)
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("parse(fmt(s)) != parse(s)\ninput %q\noutput %q", src, out)
	}
}

func FuzzParseFormat(f *testing.F) {
	for _, name := range []string{"sample.zed", "comments.zed"} {
		f.Add(readFile(f, name))
	}
	f.Add("definition a { permission p = x + y & z - w->v }")
	f.Add("definition a { relation r: a#b | a:* }\n/* x */\n// y\n")
	f.Add("definition a/b { permission p = (nil) - (a - b) }")
	// At and over the limits on one expression.
	f.Add("definition a { permission p = " + strings.Repeat("(", MaxExprDepth) + "x" + strings.Repeat(")", MaxExprDepth) + " }")
	f.Add("definition a { permission p = " + strings.Repeat("(", MaxExprDepth+1) + "x" + strings.Repeat(")", MaxExprDepth+1) + " }")
	f.Add("definition a { permission p = x" + strings.Repeat(" - x", MaxExprTerms-1) + " }")
	f.Add("definition a { permission p = x" + strings.Repeat(" + x", MaxExprTerms) + " }")
	f.Fuzz(func(t *testing.T, src string) {
		assertRoundTrip(t, src)
		if f, err := Parse(src); err == nil {
			_, _ = Check(f)
		}
	})
}

func TestExpirationSyntax(t *testing.T) {
	src := "use expiration\ndefinition user {}\ndefinition team { relation member: user }\n" +
		"definition doc { relation v: user | user with expiration | user:* with expiration | team#member with expiration }"
	s, err := Load(src)
	if err != nil {
		t.Fatal(err)
	}
	text := s.Text()
	if !strings.HasPrefix(text, "use expiration\n\ndefinition user {}") ||
		!strings.Contains(text, "relation v: user | user with expiration | user:* with expiration | team#member with expiration") {
		t.Fatalf("formatted:\n%s", text)
	}
	if again, err := Load(text); err != nil || again.Text() != text {
		t.Fatalf("the formatted schema doesn't load to itself: %v\n%s", err, text)
	}
	v := s.Member("doc", "v")
	for _, c := range []struct {
		sub     string
		expires bool
		want    bool
	}{
		{"user:a", false, true},
		{"user:a", true, true},
		{"user:*", true, true},
		{"user:*", false, false},
		{"team:x#member", true, true},
		{"team:x#member", false, false},
	} {
		sub, err := tuple.ParseSubject(c.sub)
		if err != nil {
			t.Fatal(err)
		}
		if got := v.AllowsRelationship(sub, c.expires, ""); got != c.want {
			t.Errorf("AllowsRelationship(%s, expires %v) = %v, want %v", c.sub, c.expires, got, c.want)
		}
		if !v.Allows(sub) {
			t.Errorf("Allows(%s) = false: it is allowed one way or the other", c.sub)
		}
	}

	for _, c := range []struct{ src, want string }{
		{"definition user {}\ndefinition doc { relation v: user with expiration }", `user with expiration in relation doc#v needs "use expiration" at the top of the schema`},
		{"use expiration\nuse expiration\ndefinition user {}", `"use expiration" is given twice`},
		{"definition user {}\nuse expiration", `"use expiration" must come before the first definition`},
		{"use caveats\ndefinition user {}", `expected "expiration" after "use"`},
		{"use expiration\ndefinition user {}\ndefinition doc { relation v: user with expiration | user with expiration }", "user with expiration is listed twice"},
		{"use expiration\ndefinition user {}\ndefinition doc { relation v: user with expiration and ip }", `unknown caveat "ip"`},
	} {
		if _, err := Load(c.src); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: got %v, want an error containing %q", c.src, err, c.want)
		}
	}
}

// Caveats parse, format stably and check their names and types without a
// CEL compiler; this package's tests link none, so each caveat is the one
// problem a build without CEL reports, marked CodeNeedsCEL.
func TestCaveatSyntax(t *testing.T) {
	src := `use expiration

// Only from the office.
caveat on_network(ip ipaddress, allowed list<string>) {
	allowed.exists(c,
	  ip.in_cidr(c))
}

caveat acme/business_hours(now timestamp, tz map<string>) { now.getHours() >= 9 }

definition user {}

definition doc {
	relation viewer: user | user with on_network | user with acme/business_hours and expiration | user:* with on_network
}
`
	f, err := Parse(src)
	if err != nil {
		t.Fatal(err)
	}
	text := Format(f)
	for _, want := range []string{
		"use expiration\n\n// Only from the office.\ncaveat on_network(ip ipaddress, allowed list<string>) {\n\tallowed.exists(c,\n\tip.in_cidr(c))\n}\n\ncaveat acme/business_hours(now timestamp, tz map<string>) {\n\tnow.getHours() >= 9\n}\n\ndefinition user {}",
		"relation viewer: user | user with on_network | user with acme/business_hours and expiration | user:* with on_network",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("formatted:\n%s\nwant it to contain\n%s", text, want)
		}
	}
	if again, err := Parse(text); err != nil || Format(again) != text {
		t.Fatalf("formatting isn't stable: %v\n%s", err, Format(again))
	}
	_, err = Check(f)
	var es Errors
	if !errors.As(err, &es) || len(es) != 2 || es[0].Code != CodeNeedsCEL || es[1].Code != CodeNeedsCEL {
		t.Fatalf("without a CEL compiler: %v, want two needs-cel problems", err)
	}
	for _, c := range []struct{ src, want string }{
		{"caveat c(n float) { n }\ndefinition user {}", "unknown parameter type"},
		{"caveat c(n map<int, int>) { true }\ndefinition user {}", "takes 1 type arguments, not 2"},
		{"caveat c(n int) { n > 1 }\ndefinition c {}", "has the name of a definition"},
		{"definition user {}\ndefinition doc { relation v: user with nope }", `unknown caveat "nope"`},
		{"definition user {}\ndefinition doc { relation v: user with a and b }", "a type takes at most one caveat"},
		{"use expiration\ndefinition user {}\ndefinition doc { relation v: user with expiration and expiration }", "expiration is given twice"},
		{"caveat c(n int) { n > \"}\" }\ndefinition user {}", "needs tupl's CEL engine"},
		{"caveat c(n int) { n > 1 \ndefinition user {}", "missing its closing"},
		{"caveat c(n int) {}\ndefinition user {}", "has no expression"},
	} {
		_, err := Load(c.src)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: %v, want an error containing %q", c.src, err, c.want)
		}
	}
}
