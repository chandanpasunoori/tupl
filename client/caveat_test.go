package client

import (
	"context"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/chandanpasunoori/tupl"
	"github.com/chandanpasunoori/tupl/datastore/memory"
	"github.com/chandanpasunoori/tupl/server"
	"github.com/chandanpasunoori/tupl/tuple"
)

// A caveat and its context go to the server and come back: a client that
// dropped it would grant without the condition where a relation lists both
// forms.
func TestCaveatRoundTrip(t *testing.T) {
	ctx := context.Background()
	srv, err := server.New(ctx, server.Config{Datastore: memory.New(), AllowUnauthenticated: true})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	c := New(ts.URL, "")
	if _, err := c.WriteSchema(ctx, `caveat on_net(user_ip ipaddress, cidr string) { user_ip.in_cidr(cidr) }
definition user {}
definition doc { relation viewer: user | user with on_net }`); err != nil {
		t.Fatal(err)
	}
	want := []string{`doc:d#viewer@user:ann[on_net:{"cidr":"10.0.0.0/8"}]`, "doc:d#viewer@user:bob", "doc:d#viewer@user:cy[on_net]"}
	var rels []tuple.Relationship
	for _, s := range want {
		rels = append(rels, tuple.MustParse(s))
	}
	tok, err := c.Grant(ctx, rels...)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for r, err := range c.Using(tupl.AtLeast(tok)).Read(ctx, tupl.Filter{ResourceType: "doc"}) {
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, r.Full())
	}
	if !slices.Equal(got, want) {
		t.Fatalf("read back %q, want %q", got, want)
	}
}

// Contexts go with checks, bulk checks and lookups, and a conditional
// answer comes back as one, with what it lacks.
func TestCaveatDecisions(t *testing.T) {
	ctx := context.Background()
	srv, err := server.New(ctx, server.Config{Datastore: memory.New(), AllowUnauthenticated: true})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	c := New(ts.URL, "")
	if _, err := c.WriteSchema(ctx, `caveat in_any(user_ip ipaddress, cidrs list<string>) { cidrs.exists(c, user_ip.in_cidr(c)) }
definition user {}
definition doc { relation viewer: user with in_any }`); err != nil {
		t.Fatal(err)
	}
	tok, err := c.Grant(ctx, tuple.MustParse("doc:d#viewer@user:ann[in_any]"))
	if err != nil {
		t.Fatal(err)
	}
	v := c.Using(tupl.AtLeast(tok))
	ask := tupl.User("ann").Can("viewer").On("doc", "d")
	in := map[string]any{"user_ip": "10.1.2.3", "cidrs": []string{"192.168.0.0/16", "10.0.0.0/8"}}
	out := map[string]any{"user_ip": "172.16.0.1", "cidrs": []string{"10.0.0.0/8"}}
	for _, x := range []struct {
		context map[string]any
		want    tupl.Decision
	}{
		{in, tupl.Decision{Result: tupl.Allowed}},
		{out, tupl.Decision{Result: tupl.Denied}},
		{map[string]any{"user_ip": "10.1.2.3"}, tupl.Decision{Result: tupl.Conditional, Missing: []string{"cidrs"}}},
	} {
		d, err := v.Decide(ctx, ask.With(x.context))
		if err != nil || d.Result != x.want.Result || !slices.Equal(d.Missing, x.want.Missing) {
			t.Errorf("decide with %v: %+v, %v; want %+v", x.context, d, err, x.want)
		}
		if ok, err := v.Check(ctx, ask.With(x.context)); err != nil || ok != (x.want.Result == tupl.Allowed) {
			t.Errorf("check with %v: %v, %v", x.context, ok, err)
		}
	}
	// Explain marks what waits on the caveat.
	if ok, exp, err := v.Explain(ctx, ask); err != nil || ok || exp == nil || !exp.Conditional {
		t.Errorf("explain without the context: %v, %+v, %v", ok, exp, err)
	}
	all, err := v.CheckAll(ctx, ask.With(in), ask.With(out), ask)
	if err != nil || !slices.Equal(all, []bool{true, false, false}) {
		t.Errorf("check all: %v, %v", all, err)
	}
	var ids []string
	for id, err := range v.Lookup(ctx, tupl.User("ann").Can("viewer").All("doc").With(in)) {
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if !slices.Equal(ids, []string{"d"}) {
		t.Errorf("lookup with the context: %v", ids)
	}
	// A value JSON can't encode is refused before anything is sent.
	if _, err := v.Decide(ctx, ask.With(map[string]any{"user_ip": make(chan int)})); err == nil {
		t.Error("a channel in the context: no error")
	}
}
