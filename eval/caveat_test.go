package eval

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	_ "github.com/chandanpasunoori/tupl/caveat"
	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/tuple"
)

const caveatSchema = `caveat on_net(user_ip ipaddress, cidr string) {
	user_ip.in_cidr(cidr)
}

caveat divides(n int) { 10 / n > 1 }

definition user {}

definition doc {
	relation viewer: user | user with on_net | user with divides
	relation editor: user | user with on_net
	relation banned: user | user with on_net
	relation a: user | user with on_net
	relation b: user
	permission view = (viewer + editor) - banned
	permission both = a & b
	permission either = viewer + editor
}
`

func decide(t *testing.T, e *env, ctx map[string]any, doc, perm, who string) Decision {
	t.Helper()
	d, err := New(e.schema, e.ds.At(e.head()), Options{}).Decide(context.Background(),
		Request{Resource: tuple.Object{Type: "doc", ID: doc}, Permission: perm, Subject: tuple.Subject{Type: "user", ID: who}, Context: ctx})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestCaveats(t *testing.T) {
	e := newEnv(t, caveatSchema,
		`doc:d#viewer@user:bob[on_net:{"cidr":"10.0.0.0/8"}]`,
		`doc:d#viewer@user:ann`,
		`doc:d#banned@user:ann[on_net:{"cidr":"10.0.0.0/8"}]`,
		`doc:d#a@user:cy[on_net:{"cidr":"10.0.0.0/8"}]`,
		`doc:d#a@user:di[on_net:{"cidr":"10.0.0.0/8"}]`, `doc:d#b@user:di`,
	)
	in, out := map[string]any{"user_ip": "10.1.2.3"}, map[string]any{"user_ip": "192.168.1.1"}
	for _, c := range []struct {
		name        string
		ctx         map[string]any
		perm, who   string
		want        Result
		wantMissing []string
	}{
		{"bob inside the network", in, "view", "bob", Allowed, nil},
		{"bob outside it", out, "view", "bob", Denied, nil},
		{"bob with no context", nil, "view", "bob", Conditional, []string{"user_ip"}},
		// One request's context serves every caveat it meets: a name for
		// another caveat is no error.
		{"bob, the context for two caveats", map[string]any{"user_ip": "10.1.2.3", "n": 5}, "view", "bob", Allowed, nil},
		// The stored cidr wins over the request's.
		{"bob, the request widening the cidr", map[string]any{"user_ip": "192.168.1.1", "cidr": "0.0.0.0/0"}, "view", "bob", Denied, nil},
		// ann views, but is banned on the network: the ban's caveat decides.
		{"ann banned inside", in, "view", "ann", Denied, nil},
		{"ann not banned outside", out, "view", "ann", Allowed, nil},
		{"ann, the ban undecided", nil, "view", "ann", Conditional, []string{"user_ip"}},
		// a & b: b is denied, so the conditional a doesn't matter.
		{"cy: conditional and denied", nil, "both", "cy", Denied, nil},
		// a & b: b allowed, a open: open.
		{"di: conditional and allowed", nil, "both", "di", Conditional, []string{"user_ip"}},
		{"di: allowed and allowed", in, "both", "di", Allowed, nil},
		// A union with an allowed branch is allowed, whatever else is open.
		{"ann either", nil, "either", "ann", Allowed, nil},
	} {
		d := decide(t, e, c.ctx, "d", c.perm, c.who)
		if d.Result != c.want || !slices.Equal(d.Missing, c.wantMissing) {
			t.Errorf("%s: %v missing %v, want %v missing %v", c.name, d.Result, d.Missing, c.want, c.wantMissing)
		}
	}
}

// Items of one BulkCheck share an evaluator but not a context.
func TestCaveatMemoPerContext(t *testing.T) {
	e := newEnv(t, caveatSchema, `doc:d#viewer@user:bob[on_net:{"cidr":"10.0.0.0/8"}]`)
	ev := New(e.schema, e.ds.At(e.head()), Options{})
	req := func(ip string) Request {
		return Request{Resource: tuple.Object{Type: "doc", ID: "d"}, Permission: "view", Subject: tuple.Subject{Type: "user", ID: "bob"},
			Context: map[string]any{"user_ip": ip}}
	}
	got := ev.BulkCheck(context.Background(), []Request{req("10.1.2.3"), req("192.168.1.1"), req("10.9.9.9")})
	if got[0].Result != Allowed || got[1].Result != Denied || got[2].Result != Allowed {
		t.Fatalf("three contexts in one BulkCheck: %+v", got)
	}
}

// An answer is kept for other requests only if no relationship read for it
// had a caveat, on any side.
func TestTouchedCaveat(t *testing.T) {
	e := newEnv(t, caveatSchema, `doc:d#viewer@user:ann`, `doc:d#banned@user:ann[on_net:{"cidr":"10.0.0.0/8"}]`, `doc:p#viewer@user:ann`)
	for doc, want := range map[string]bool{"d": true, "p": false} {
		ev := New(e.schema, e.ds.At(e.head()), Options{})
		if _, err := ev.Check(context.Background(), Request{Resource: tuple.Object{Type: "doc", ID: doc}, Permission: "view",
			Subject: tuple.Subject{Type: "user", ID: "ann"}, Context: map[string]any{"user_ip": "1.2.3.4"}}); err != nil {
			t.Fatal(err)
		}
		if ev.TouchedCaveat() != want {
			t.Errorf("doc %s: touched a caveat %v, want %v", doc, ev.TouchedCaveat(), want)
		}
	}
}

// A caveat that fails at evaluation is unknown, not an abort: a union with
// a branch allowed is allowed, and an intersection with a part denied is
// denied, whichever comes first; an answer that rests on it is an error. Of
// two failures, the same one is reported whatever the order.
func TestCaveatFailures(t *testing.T) {
	zero := map[string]any{"n": 0}
	e := newEnv(t, caveatSchema,
		`doc:d#viewer@user:ann[divides]`, `doc:d#editor@user:ann`, // failing + allowed
		`doc:e#editor@user:ann`, `doc:e#viewer@user:ann[divides]`, // allowed + failing, written the other way
		`doc:f#viewer@user:ann[divides]`, // failing alone
		`doc:g#a@user:ann[divides]`,      // failing & denied
		`doc:h#viewer@user:ann[divides]`, `doc:h#editor@user:ann[on_net:{"cidr":"10.0.0.0/8"}]`, `doc:h#banned@user:ann[on_net:{"cidr":"bad"}]`,
	)
	for _, c := range []struct {
		doc, perm string
		want      Result
		err       string
	}{
		{"d", "either", Allowed, ""},
		{"e", "either", Allowed, ""},
		{"f", "either", Denied, "division by zero"},
		{"g", "both", Denied, ""},
		// viewer fails, editor's caveat is undecided: failed wins.
		{"h", "either", Denied, "division by zero"},
	} {
		d, err := New(e.schema, e.ds.At(e.head()), Options{}).Decide(context.Background(),
			Request{Resource: tuple.Object{Type: "doc", ID: c.doc}, Permission: c.perm, Subject: tuple.Subject{Type: "user", ID: "ann"}, Context: zero})
		if d.Result != c.want || (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) {
			t.Errorf("doc %s %s: %v, %v; want %v, error %q", c.doc, c.perm, d.Result, err, c.want, c.err)
		}
	}
}

// The solver works in two values: a caveat left undecided inside a cycle
// through an exclusion is an error, not a guess. g and h each ban the
// other's ok, so ok(g) needs ok(h), which needs ok(g) through a
// subtraction.
func TestConditionalInCycle(t *testing.T) {
	for _, c := range []struct {
		name, schema string
		rels         []string
	}{
		// u's membership of g is undecided, and known before the solver
		// starts: it comes from the memo.
		{"from the memo", `caveat c(x int) { x > 0 }
definition user {}
definition group {
	relation member: user | user with c
	relation banned: group#ok
	permission ok = member - banned
}`, []string{"group:g#member@user:u[c]", "group:h#member@user:u", "group:g#banned@group:h#ok", "group:h#banned@group:g#ok"}},
		// h bans u under the caveat too, next to the cycle, so h#banned is
		// provisional, isn't kept, and the solver reads the caveat itself.
		{"read by the solver", `caveat c(x int) { x > 0 }
definition user {}
definition group {
	relation member: user
	relation banned: user with c | group#ok
	permission ok = member - banned
}`, []string{"group:g#member@user:u", "group:h#member@user:u", "group:g#banned@group:h#ok", "group:h#banned@group:g#ok", "group:h#banned@user:u[c]"}},
	} {
		e := newEnv(t, c.schema, c.rels...)
		_, err := New(e.schema, e.ds.At(e.head()), Options{}).Check(context.Background(),
			Request{Resource: tuple.Object{Type: "group", ID: "g"}, Permission: "ok", Subject: tuple.Subject{Type: "user", ID: "u"}})
		if !errors.Is(err, errConditionalCycle) {
			t.Errorf("%s: got %v, want the conditional-cycle error", c.name, err)
		}
	}
}

// A stored relationship counts only in the form its relation lists: one
// under a caveat the relation doesn't list "with" (stored before the schema
// changed, say) is no grant, even where the caveat holds.
func TestCaveatTrait(t *testing.T) {
	const s = `caveat on_net(user_ip ipaddress, cidr string) { user_ip.in_cidr(cidr) }
definition user {}
definition doc {
	relation viewer: user
	relation editor: user with on_net
	permission view = viewer + editor
}`
	e := newEnv(t, s, `doc:d#viewer@user:bob[on_net:{"cidr":"10.0.0.0/8"}]`, `doc:d#editor@user:ann`)
	for _, who := range []string{"bob", "ann"} {
		if d := decide(t, e, map[string]any{"user_ip": "10.1.2.3"}, "d", "view", who); d.Result != Denied {
			t.Errorf("%s: %v, want denied: the relationship's form isn't listed", who, d.Result)
		}
	}
}

// Lookups list definite allows only, and use the evaluator's context.
func TestLookupsAndCaveats(t *testing.T) {
	e := newEnv(t, caveatSchema, `doc:d#viewer@user:bob[on_net:{"cidr":"10.0.0.0/8"}]`, `doc:p#viewer@user:bob`)
	lookup := func(ctx map[string]any) []string {
		ids, _, err := New(e.schema, e.ds.At(e.head()), Options{Context: ctx}).LookupResources(context.Background(), "doc", "view",
			tuple.Subject{Type: "user", ID: "bob"}, "", 100)
		if err != nil {
			t.Fatal(err)
		}
		return ids
	}
	if got := lookup(nil); !slices.Equal(got, []string{"p"}) {
		t.Errorf("no context: %v, want only the definite p", got)
	}
	if got := lookup(map[string]any{"user_ip": "10.1.2.3"}); !slices.Equal(got, []string{"d", "p"}) {
		t.Errorf("inside the network: %v, want d and p", got)
	}
}

// A Go caller's context over the cap is refused too.
func TestContextCap(t *testing.T) {
	e := newEnv(t, caveatSchema, `doc:d#viewer@user:bob[on_net:{"cidr":"10.0.0.0/8"}]`)
	_, err := New(e.schema, e.ds.At(e.head()), Options{}).Check(context.Background(), Request{Resource: tuple.Object{Type: "doc", ID: "d"},
		Permission: "view", Subject: tuple.Subject{Type: "user", ID: "bob"}, Context: map[string]any{"pad": strings.Repeat("x", 5000)}})
	if !errors.Is(err, datastore.ErrInvalid) || !strings.Contains(err.Error(), "the limit is 4096") {
		t.Fatalf("got %v, want the context refused as invalid", err)
	}
}

// Of two failures, the same is kept whichever was met first.
func TestFirstFailure(t *testing.T) {
	a, b := errors.New("doc:a#viewer@user:x[k]: caveat k: division by zero"), errors.New("doc:b#viewer@user:x[k]: caveat k: no such overload")
	if !same(firstFailure(a, b), a) || !same(firstFailure(b, a), a) || !same(firstFailure(nil, b), b) || !same(firstFailure(a, nil), a) {
		t.Fatal("the failure kept depends on the order")
	}
}

// same reports whether a and b are the one error, not merely equal ones.
func same(a, b error) bool { return a == b } //nolint:errorlint // identity is the point

// An explanation marks what rests on an undecided caveat as conditional,
// "?" in text, apart from what is denied.
func TestExplainConditional(t *testing.T) {
	e := newEnv(t, caveatSchema, `doc:d#viewer@user:bob[on_net:{"cidr":"10.0.0.0/8"}]`)
	res, exp, err := New(e.schema, e.ds.At(e.head()), Options{}).Explain(context.Background(),
		Request{Resource: tuple.Object{Type: "doc", ID: "d"}, Permission: "either", Subject: tuple.Subject{Type: "user", ID: "bob"}})
	if err != nil || res != Conditional || exp == nil || exp.Allowed || !exp.Conditional {
		t.Fatalf("%v, %+v, %v", res, exp, err)
	}
	text := exp.String()
	for _, want := range []string{"? doc:d#either", "? doc:d#viewer (", "? doc:d#viewer@user:bob", "✗ doc:d#editor"} {
		if !strings.Contains(text, want) {
			t.Errorf("explanation lacks %q:\n%s", want, text)
		}
	}
}
