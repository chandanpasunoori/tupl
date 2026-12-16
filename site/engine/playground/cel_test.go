//go:build !nocel

package playground

import (
	"slices"
	"strings"
	"testing"
)

// celLinked: this build has CEL, so a caveat's sample loads.
const celLinked = true

// The check panel's context goes to checks and lookups; an assertion's
// own context, or none, decides it; and validation files keep
// assertCaveated.
func TestCaveats(t *testing.T) {
	var p Session
	s := Samples()[len(Samples())-1]
	if s.Name != "network" {
		t.Fatalf("the last sample is %s", s.Name)
	}
	p.Load(s.Schema, s.Relationships)
	for _, x := range []struct {
		context, want string
		missing       []string
	}{
		{`{"user_ip": "10.1.2.3"}`, "allowed", nil},
		{`{"user_ip": "172.16.0.1"}`, "denied", nil},
		{"", "conditional", []string{"user_ip"}},
	} {
		if msg := p.SetContext(x.context); msg != "" {
			t.Fatal(msg)
		}
		c := p.Check("document:plan", "view", "user:cy")
		if c.Error != "" || c.Result != x.want || c.Allowed != (x.want == "allowed") || !slices.Equal(c.Missing, x.missing) {
			t.Errorf("context %q: %+v", x.context, c)
		}
		// The tree marks what waits on the caveat.
		if c.Explanation == nil || c.Explanation.Conditional != (x.want == "conditional") {
			t.Errorf("context %q: the explanation's root %+v", x.context, c.Explanation)
		}
	}
	p.SetContext(`{"user_ip": "10.1.2.3"}`)
	if f := p.Lookup("document", "view", "user:cy"); !slices.Equal(f.Items, []string{"plan"}) {
		t.Errorf("lookup with the context: %+v", f)
	}
	if f := p.LookupSubjects("document:plan", "view", "user"); !slices.Equal(f.Items, []string{"user:ada", "user:cy"}) {
		t.Errorf("subjects with the context: %+v", f)
	}
	if msg := p.SetContext("[1]"); msg == "" {
		t.Error("a context that isn't an object was taken")
	}
	// The panel's context doesn't reach assertions.
	p.SetContext(`{"user_ip": "192.168.1.5"}`)
	if as := p.Assertions("conditional document:plan#view@user:dee"); len(as) != 1 || !as[0].Pass {
		t.Errorf("an assertion took the panel's context: %+v", as)
	}
	// assertCaveated survives export and import.
	y := ExportYAML(s.Schema, s.Relationships, s.Assertions, "")
	if !strings.Contains(y, "assertCaveated:") {
		t.Fatalf("export:\n%s", y)
	}
	in := ImportYAML(y)
	if in.Error != "" || !strings.Contains(in.Assertions, "conditional document:plan#view@user:dee") || !strings.Contains(in.Assertions, `with {"user_ip": "10.1.2.3"}`) {
		t.Fatalf("import: %+v", in)
	}
}
