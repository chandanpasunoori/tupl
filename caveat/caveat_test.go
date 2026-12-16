package caveat_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/chandanpasunoori/tupl/caveat"
	"github.com/chandanpasunoori/tupl/schema"
)

func load(t *testing.T, caveats string) *schema.Schema {
	t.Helper()
	s, err := schema.Load(caveats + "\ndefinition user {}\n")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func ctx(t *testing.T, text string) map[string]any {
	t.Helper()
	d := json.NewDecoder(strings.NewReader(text))
	d.UseNumber()
	var m map[string]any
	if err := d.Decode(&m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestEval(t *testing.T) {
	s := load(t, `caveat c(n int, ip ipaddress, tags list<string>, limits map<double>, flag bool) {
	(n > 2 || flag) && ip.in_cidr("10.0.0.0/8") && "a" in tags && limits["x"] < 1.5
}`)
	_, prog := s.Caveat("c")
	for _, x := range []struct {
		context string
		allowed bool
		missing []string
	}{
		{`{"n":3,"flag":false,"ip":"10.1.2.3","tags":["a"],"limits":{"x":1.0}}`, true, nil},
		{`{"n":1,"flag":false,"ip":"10.1.2.3","tags":["a"],"limits":{"x":1.0}}`, false, nil},
		{`{"n":3,"flag":false,"ip":"192.168.0.1","tags":["a"],"limits":{"x":1.0}}`, false, nil},
		// n decides the || without flag; ip is missing, so it's conditional.
		{`{"n":3,"tags":["a"],"limits":{"x":1.0}}`, false, []string{"flag", "ip"}},
		// A missing parameter that can't change the answer: still decided.
		{`{"n":1,"flag":false,"ip":"192.168.0.1"}`, false, nil},
	} {
		ok, missing, err := prog.Eval(ctx(t, x.context))
		if err != nil || ok != x.allowed || !slices.Equal(missing, x.missing) {
			t.Errorf("%s: %v, missing %v, %v; want %v, missing %v", x.context, ok, missing, err, x.allowed, x.missing)
		}
	}
	for _, bad := range []string{`{"n":"three"}`, `{"ip":"not-an-ip"}`, `{"nope":1}`, `{"n":1.5}`, `{"tags":[1]}`} {
		if err := prog.CheckContext(ctx(t, bad)); err == nil {
			t.Errorf("CheckContext(%s) accepted it", bad)
		}
	}
}

func TestCompileProblems(t *testing.T) {
	for _, c := range []struct{ src, want string }{
		{"caveat c(n int) {\n\tn + 1\n}", "it must give a bool"},
		{"caveat c(n int) {\n\tm > 1\n}", "undeclared reference to 'm'"},
		{"caveat c(n int) { n > 1 }\ncaveat c(n int) { n > 2 }", "already defined"},
		{"caveat c(n int, n int) { n > 1 }", "listed twice"},
		{"caveat c(n list) { true }", "takes 1 type arguments"},
		{"caveat c(n float) { true }", "unknown parameter type"},
		// Over the node cap but under the byte cap and the nesting limit: a
		// flat list of a thousand items.
		{"caveat c(n int) { [" + strings.Repeat("n,", caveat.MaxNodes) + "n].size() > 0 }", "node"},
		// Too deep.
		{"caveat c(n int) { " + strings.Repeat("(", 40) + "n > 0" + strings.Repeat(")", 40) + " }", "recursion"},
	} {
		_, err := schema.Load(c.src + "\ndefinition user {}\n")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%.50q: %v, want an error containing %q", c.src, err, c.want)
		}
	}
}

// A runaway expression is an error, never a denial or an allow.
func TestCostLimit(t *testing.T) {
	s := load(t, `caveat c(xs list<int>) { xs.all(a, xs.all(b, a + b >= 0)) }`)
	_, prog := s.Caveat("c")
	var small, big []string
	for i := range 10 {
		small = append(small, fmt.Sprint(i))
	}
	for i := range 1000 {
		big = append(big, fmt.Sprint(i))
	}
	if ok, _, err := prog.Eval(ctx(t, `{"xs":[`+strings.Join(small, ",")+`]}`)); err != nil || !ok {
		t.Fatalf("10 items: %v, %v", ok, err)
	}
	ok, _, err := prog.Eval(ctx(t, `{"xs":[`+strings.Join(big, ",")+`]}`))
	if err == nil || ok || !strings.Contains(err.Error(), "cost") {
		t.Fatalf("1,000 items nested: %v, %v; want a cost error", ok, err)
	}
}
