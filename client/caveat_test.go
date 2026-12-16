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
