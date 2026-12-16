package tupl_test

import (
	"context"
	"slices"
	"testing"

	"github.com/chandanpasunoori/tupl"
	"github.com/chandanpasunoori/tupl/datastore/memory"
)

// The embedded engine: Caveated stores a context in canonical form, Decide
// tells a conditional answer from a denial, and lookups take a context.
func TestEngineCaveats(t *testing.T) {
	ctx := context.Background()
	z := tupl.New(memory.New())
	if _, err := z.WriteSchema(ctx, `caveat on_net(user_ip ipaddress, cidr string) { user_ip.in_cidr(cidr) }
definition user {}
definition doc { relation viewer: user with on_net }`); err != nil {
		t.Fatal(err)
	}
	r := tupl.User("ann").As("viewer").On("doc", "d")
	var err error
	if r.Caveat, err = tupl.Caveated("on_net", map[string]any{"cidr": "10.0.0.0/8"}); err != nil {
		t.Fatal(err)
	}
	if r.Full() != `doc:d#viewer@user:ann[on_net:{"cidr":"10.0.0.0/8"}]` {
		t.Fatalf("caveated: %s", r.Full())
	}
	if _, err := z.Grant(ctx, r); err != nil {
		t.Fatal(err)
	}
	ask := tupl.User("ann").Can("viewer").On("doc", "d")
	for _, x := range []struct {
		context map[string]any
		want    tupl.Result
	}{
		{map[string]any{"user_ip": "10.1.2.3"}, tupl.Allowed},
		{map[string]any{"user_ip": "11.1.2.3"}, tupl.Denied},
		{nil, tupl.Conditional},
	} {
		d, err := z.Decide(ctx, ask.With(x.context))
		if err != nil || d.Result != x.want {
			t.Errorf("decide with %v: %+v, %v; want %v", x.context, d, err, x.want)
		}
		if ok, err := z.Check(ctx, ask.With(x.context)); err != nil || ok != (x.want == tupl.Allowed) {
			t.Errorf("check with %v: %v, %v", x.context, ok, err)
		}
	}
	var ids []string
	for id, err := range z.Lookup(ctx, tupl.User("ann").Can("viewer").All("doc").With(map[string]any{"user_ip": "10.1.2.3"})) {
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if !slices.Equal(ids, []string{"d"}) {
		t.Errorf("lookup with the context: %v", ids)
	}
	var subs []string
	for s, err := range z.LookupSubjects(ctx, tupl.Subjects("user").Can("viewer").On("doc", "d").With(map[string]any{"user_ip": "10.1.2.3"})) {
		if err != nil {
			t.Fatal(err)
		}
		subs = append(subs, s.String())
	}
	if !slices.Equal(subs, []string{"user:ann"}) {
		t.Errorf("subjects with the context: %v", subs)
	}
	if _, err := tupl.Caveated("on_net", map[string]any{"bad": make(chan int)}); err == nil {
		t.Error("Caveated took a context JSON can't encode")
	}
}
