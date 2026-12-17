package playground

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

// Every sample loads cleanly, and every one of its assertions passes.
func TestSamples(t *testing.T) {
	if len(Samples()) != 6 {
		t.Fatalf("%d samples", len(Samples()))
	}
	for _, s := range Samples() {
		t.Run(s.Name, func(t *testing.T) {
			var p Session
			if msg := p.SetNow(s.Now); msg != "" {
				t.Fatal(msg)
			}
			if s.Name == "network" && !celLinked {
				t.Skip("built without CEL: TestNeedsCEL loads this sample")
			}
			l := p.Load(s.Schema, s.Relationships)
			if len(l.Schema) > 0 || len(l.Relationships) > 0 || l.Count == 0 {
				t.Fatalf("schema %v, relationships %v, %d loaded", l.Schema, l.Relationships, l.Count)
			}
			as := p.Assertions(s.Assertions)
			if len(as) < 5 {
				t.Fatalf("%d assertions", len(as))
			}
			for _, a := range as {
				if !a.Pass || a.Error != "" {
					t.Errorf("line %d %s: got %v (%s)", a.Line, a.Text, a.Got, a.Error)
				}
			}
			if msg := p.SetContext(s.Context); msg != "" {
				t.Fatal(msg)
			}
			if c := p.Check(s.Resource, s.Permission, s.Subject); c.Error != "" || c.Explanation == nil {
				t.Errorf("the sample's check: %+v", c)
			}
		})
	}
}

func TestSchemaProblemsHaveTheirPosition(t *testing.T) {
	var p Session
	l := p.Load("definition user {}\n\ndefinition doc {\n\trelation viewer: nobody\n}\n", "")
	if len(l.Schema) == 0 || l.Schema[0].Line != 4 || l.Schema[0].Warning {
		t.Fatalf("%+v", l.Schema)
	}
	if c := p.Check("doc:a", "viewer", "user:b"); c.Error != noSchema {
		t.Fatalf("a check without a schema: %+v", c)
	}
	if a := p.Assertions("allowed doc:a#viewer@user:b"); len(a) != 1 || a[0].Error != noSchema {
		t.Fatalf("%+v", a)
	}

	l = p.Load("definition user {}\ndefinition doc {\n\trelation a: user\n\trelation b: user\n\trelation c: user\n\tpermission p = a + b - c & a\n}\n", "")
	if len(l.Schema) != 1 || !l.Schema[0].Warning || l.Schema[0].Line != 6 {
		t.Fatalf("mixed operators should warn on line 6: %+v", l.Schema)
	}
}

// Over the limits, nothing loads, and each editor says why.
func TestLimits(t *testing.T) {
	var p Session
	s := Samples()[0]
	l := p.Load(s.Schema+strings.Repeat(" ", MaxSchema), s.Relationships)
	if len(l.Schema) != 1 || !strings.Contains(l.Schema[0].Msg, "256 KB") || l.Count != 0 {
		t.Fatalf("%+v", l)
	}
	l = p.Load(s.Schema, strings.Repeat("\n", MaxRelationships+1))
	if len(l.Relationships) != 1 || !strings.Contains(l.Relationships[0].Msg, "1 MB") || l.Count != 0 {
		t.Fatalf("%+v", l)
	}
	if c := p.Check(s.Resource, s.Permission, s.Subject); c.Error != noSchema {
		t.Fatalf("a refused load left an engine: %+v", c)
	}
	if l := p.Load(s.Schema, s.Relationships); len(l.Schema)+len(l.Relationships) > 0 {
		t.Fatalf("a load at the limits: %+v", l)
	}
}

// A schema at the parser's limits: deep nesting is a problem in the editor,
// not a crash, and the longest chain explains quickly and small.
func TestSchemaLimits(t *testing.T) {
	var p Session
	deep := "definition user {}\ndefinition doc {\n\trelation v: user\n\tpermission p = " +
		strings.Repeat("(", 100_000) + "v" + strings.Repeat(")", 100_000) + "\n}\n"
	l := p.Load(deep, "")
	if len(l.Schema) != 1 || !strings.Contains(l.Schema[0].Msg, "more than 32 deep") || l.Schema[0].Line != 4 {
		t.Fatalf("%+v", l.Schema)
	}
	chain := "viewer" + strings.Repeat(" - viewer", 255)
	l = p.Load("definition user {}\ndefinition doc {\n\trelation viewer: user\n\tpermission view = "+chain+"\n}\n", "doc:d#viewer@user:alice")
	if len(l.Schema) > 0 {
		t.Fatalf("%+v", l.Schema)
	}
	for _, who := range []string{"user:alice", "user:bob"} {
		start := time.Now()
		c := p.Check("doc:d", "view", who)
		b, err := json.Marshal(c)
		if err != nil || c.Error != "" {
			t.Fatalf("%v %s", err, c.Error)
		}
		// A chain like this blown up takes seconds or more; a loaded machine
		// running the tests with -race can take a fifth of one.
		if took := time.Since(start); took > time.Second || len(b) > 1<<20 {
			t.Errorf("%s: %v, %d bytes", who, took, len(b))
		}
	}
}

func TestRelationshipProblemsHaveTheirLine(t *testing.T) {
	var p Session
	s := Samples()[0]
	l := p.Load(s.Schema, "document:readme#owner@user:carol\n\nnot a relationship\ndocument:readme#nope@user:x\n// a comment\n")
	if l.Count != 1 || len(l.Relationships) != 2 || l.Relationships[0].Line != 3 || l.Relationships[1].Line != 4 {
		t.Fatalf("%d loaded, %+v", l.Count, l.Relationships)
	}
	if !slices.Contains(l.Objects, "document:readme") || !slices.Contains(l.Subjects, "user:carol") {
		t.Fatalf("objects %v, subjects %v", l.Objects, l.Subjects)
	}
	var doc *Type
	for i := range l.Types {
		if l.Types[i].Name == "document" {
			doc = &l.Types[i]
		}
	}
	if doc == nil || !slices.Contains(doc.Relations, "banned") || !slices.Contains(doc.Permissions, "view") {
		t.Fatalf("%+v", l.Types)
	}
}

func TestChecksLookupsAndExpand(t *testing.T) {
	var p Session
	s := Samples()[0]
	p.Load(s.Schema, s.Relationships)

	c := p.Check("document:readme", "view", "user:alice")
	if !c.Allowed || c.Explanation == nil || c.Explanation.Kind != "permission" || !strings.Contains(c.Text, "✓") {
		t.Fatalf("%+v", c)
	}
	c = p.Check("document:readme", "view", "user:dave")
	if c.Allowed || c.Explanation == nil || !strings.Contains(c.Text, "banned") {
		t.Fatalf("dave is banned: %+v", c)
	}
	if c := p.Check("document:readme", "view", "nobody"); c.Error == "" {
		t.Fatalf("a bad subject: %+v", c)
	}
	if c := p.Check("document:readme", "fly", "user:alice"); c.Error == "" {
		t.Fatalf("an unknown permission: %+v", c)
	}

	if f := p.Lookup("document", "view", "user:alice"); f.Error != "" || !slices.Equal(f.Items, []string{"faq", "readme"}) {
		t.Fatalf("%+v", f)
	}
	if f := p.LookupSubjects("document:faq", "view", "user"); f.Error != "" || !slices.Contains(f.Items, "user:*") {
		t.Fatalf("%+v", f)
	}
	e := p.Expand("folder:docs", "view")
	if e.Error != "" || e.Tree == nil || len(e.Tree.Children) == 0 {
		t.Fatalf("%+v", e)
	}
}

func TestAssertions(t *testing.T) {
	var p Session
	s := Samples()[0]
	p.Load(s.Schema, s.Relationships)
	as := p.Assertions("allowed document:readme#view@user:dave\n\nmaybe document:readme#view@user:alice\ndenied nope\n// skipped")
	if len(as) != 3 {
		t.Fatalf("%+v", as)
	}
	if as[0].Pass || as[0].Got != "denied" || as[0].Want != "allowed" || as[0].Line != 1 {
		t.Errorf("a failing assertion: %+v", as[0])
	}
	if as[1].Error == "" || as[1].Line != 3 {
		t.Errorf("an unknown word: %+v", as[1])
	}
	if as[2].Error == "" || as[2].Line != 4 {
		t.Errorf("a bad relationship: %+v", as[2])
	}
}

func TestFormat(t *testing.T) {
	f := Format("definition user {}\ndefinition doc { relation viewer: user\npermission view = viewer }")
	if len(f.Problems) > 0 || !strings.Contains(f.Text, "\tpermission view = viewer\n") {
		t.Fatalf("%+v", f)
	}
	if f := Format("definition {"); len(f.Problems) == 0 || f.Text != "" {
		t.Fatalf("a parse error: %+v", f)
	}
}

// The editors go out as a validation file and come back the same, less the
// relationships' comments.
func TestYAMLRoundTrip(t *testing.T) {
	s := Samples()[0]
	text := ExportYAML(s.Schema, s.Relationships, s.Assertions, "")
	for _, want := range []string{"schema: |", "relationships: |", "assertTrue:", "assertFalse:"} {
		if !strings.Contains(text, want) {
			t.Fatalf("no %q in\n%s", want, text)
		}
	}
	in := ImportYAML(text)
	if in.Error != "" || in.Schema != s.Schema {
		t.Fatalf("%s\n%q", in.Error, in.Schema)
	}
	var rels []string
	for _, l := range strings.Split(s.Relationships, "\n") {
		if t := strings.TrimSpace(l); t != "" && !strings.HasPrefix(t, "//") {
			rels = append(rels, t)
		}
	}
	if in.Relationships != strings.Join(rels, "\n") {
		t.Fatalf("relationships:\n%s", in.Relationships)
	}
	var p Session
	p.Load(in.Schema, in.Relationships)
	for _, a := range p.Assertions(in.Assertions) {
		if !a.Pass {
			t.Errorf("%+v", a)
		}
	}
	if in := ImportYAML("schemaFile: s.zed\n"); in.Error == "" {
		t.Fatal("a schemaFile should be refused")
	}
	if in := ImportYAML("schema: [1]\n"); in.Error == "" {
		t.Fatal("a schema that isn't text should be refused")
	}
}

// Relationships load as written, an expiration long past included, and
// checks judge them at the session's now: a link that sets one gives the
// same answers whenever it is opened.
func TestNow(t *testing.T) {
	var s Session
	l := s.Load("use expiration\ndefinition user {}\ndefinition doc {\n  relation viewer: user | user with expiration\n}\n",
		"doc:d#viewer@user:ann[expiration:2020-01-01T00:00:00Z]\n")
	if len(l.Schema)+len(l.Relationships) > 0 || l.Count != 1 {
		t.Fatalf("load: %+v", l)
	}
	for _, c := range []struct {
		now     string
		allowed bool
	}{{"2019-12-31T23:59:59Z", true}, {"2020-01-01T00:00:00Z", false}, {"", false}} {
		if msg := s.SetNow(c.now); msg != "" {
			t.Fatal(msg)
		}
		if got := s.Check("doc:d", "viewer", "user:ann"); got.Error != "" || got.Allowed != c.allowed {
			t.Errorf("at %q: %+v, want allowed %v", c.now, got, c.allowed)
		}
		if a := s.Assertions("allowed doc:d#viewer@user:ann"); len(a) != 1 || a[0].Pass != c.allowed {
			t.Errorf("at %q, the assertion: %+v", c.now, a)
		}
	}
	if msg := s.SetNow("tomorrow"); !strings.Contains(msg, "RFC 3339") {
		t.Errorf("SetNow(tomorrow) = %q", msg)
	}
	// It goes out in a validation file and comes back.
	text := ExportYAML("definition user {}\n", "", "", "2019-12-31T23:59:59Z")
	if in := ImportYAML(text); in.Error != "" || in.Now != "2019-12-31T23:59:59Z" {
		t.Fatalf("now out and back: %+v from\n%s", in, text)
	}
}
