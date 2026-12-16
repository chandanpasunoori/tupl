package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/chandanpasunoori/tupl/datastore/memory"
	tuplv1 "github.com/chandanpasunoori/tupl/gen/tupl/v1"
	"github.com/chandanpasunoori/tupl/tuple"
)

// A cached result holds from the now it was computed at until the earliest
// expiration it read, and a result computed earlier never replaces it.
func TestCacheWindow(t *testing.T) {
	c := newCache(10)
	t1 := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	until := tuple.ExpiresAt(t1.Add(time.Minute))
	c.put(1, "k", false, t1, until)
	for _, x := range []struct {
		now  time.Time
		want bool
	}{
		{t1, true},
		{t1.Add(time.Minute - time.Microsecond), true},
		{t1.Add(time.Minute), false},       // the expiration it read has passed
		{t1.Add(-time.Microsecond), false}, // a request older than the result
	} {
		if _, ok := c.get(1, "k", x.now); ok != x.want {
			t.Errorf("get at %v: hit %v, want %v", x.now, ok, x.want)
		}
	}
	c.put(1, "k", true, t1.Add(-time.Second), 0)
	if a, ok := c.get(1, "k", t1); !ok || a {
		t.Errorf("an older result replaced a newer one: got %v, %v", a, ok)
	}
	c.put(1, "k", true, t1.Add(time.Second), 0)
	if a, ok := c.get(1, "k", t1.Add(time.Hour)); !ok || !a {
		t.Errorf("a newer result, holding for good, didn't replace the older: got %v, %v", a, ok)
	}
}

func TestExpirationThroughTheAPI(t *testing.T) {
	ctx := context.Background()
	h := start(t, memory.New(), nil)
	admin := h.as(ScopeAdmin)
	if _, err := admin.schema.WriteSchema(ctx, connect.NewRequest(&tuplv1.WriteSchemaRequest{Schema: `use expiration
definition user {}
definition document {
  relation viewer: user | user with expiration
  relation banned: user with expiration
  permission view = viewer - banned
}`})); err != nil {
		t.Fatal(err)
	}
	expiring := func(s string, at time.Time) *tuplv1.Relationship {
		r := rel(s)
		r.ExpiresAt = timestamppb.New(at)
		return r
	}
	write := func(rels ...*tuplv1.Relationship) error {
		var ups []*tuplv1.Update
		for _, r := range rels {
			ups = append(ups, &tuplv1.Update{Op: tuplv1.Update_OP_TOUCH, Relationship: r})
		}
		_, err := admin.rels.WriteRelationships(ctx, connect.NewRequest(&tuplv1.WriteRelationshipsRequest{Updates: ups}))
		return err
	}

	// Refused: an expiration that has passed, one where the relation lists
	// only the plain type, a plain one where it lists only "with
	// expiration", and one with nanoseconds.
	for _, c := range []struct {
		r    *tuplv1.Relationship
		want string
	}{
		{expiring("document:d#viewer@user:x", time.Now().Add(-time.Minute)), "has already passed"},
		{rel("document:d#banned@user:x"), "doesn't allow user (it allows user with expiration)"},
		{expiring("document:d#viewer@user:x", time.Now().Add(time.Hour).Truncate(time.Second).Add(time.Nanosecond)), "kept to the microsecond"},
	} {
		if err := write(c.r); connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), c.want) {
			t.Errorf("write %v: %v, want invalid_argument containing %q", c.r, err, c.want)
		}
	}

	// ann views d for good, but is banned until T, just ahead.
	T := time.Now().Add(400 * time.Millisecond).Truncate(time.Millisecond)
	if err := write(rel("document:d#viewer@user:ann"), expiring("document:d#banned@user:ann", T)); err != nil {
		t.Fatal(err)
	}
	check := func() bool {
		t.Helper()
		resp, err := h.as(ScopeCheck).perms.Check(ctx, connect.NewRequest(checkReq("document:d", "view", "user:ann")))
		if err != nil {
			t.Fatal(err)
		}
		return resp.Msg.GetAllowed()
	}
	for range 2 { // the second from the cache
		if check() {
			t.Fatal("ann is banned until T")
		}
	}
	// Read shows the ban with its expiration while it lasts.
	read := func() []*tuplv1.Relationship {
		t.Helper()
		resp, err := h.as(ScopeRead).rels.ReadRelationships(ctx, connect.NewRequest(&tuplv1.ReadRelationshipsRequest{
			Filter: &tuplv1.RelationshipFilter{ResourceType: "document", Relation: "banned"}}))
		if err != nil {
			t.Fatal(err)
		}
		return resp.Msg.GetRelationships()
	}
	if got := read(); len(got) != 1 || !got[0].GetExpiresAt().AsTime().Equal(T) {
		t.Fatalf("read before T: %v, want the ban expiring at %v", got, T)
	}
	time.Sleep(time.Until(T) + 50*time.Millisecond)
	// The cached denial read the ban, so it holds only until T.
	if !check() {
		t.Fatal("after T, ann is still denied: the cache outlived the ban")
	}
	if got := read(); len(got) != 0 {
		t.Fatalf("read after T: %v, want nothing", got)
	}
}
