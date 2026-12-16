package eval

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/tuple"
)

const expirySchema = `use expiration
definition user {}
definition doc {
  relation viewer: user | user with expiration
  relation plain: user
  relation banned: user with expiration
  permission view = (viewer + plain) - banned
}
`

// T is when the test's relationships expire: far enough ahead that the
// writes, made at the real time, are accepted.
var T = time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)

func TestExpiration(t *testing.T) {
	exp := "[expiration:" + T.Format(time.RFC3339) + "]"
	e := newEnv(t, expirySchema,
		"doc:a#viewer@user:ann",     // ann views a for good,
		"doc:a#banned@user:ann"+exp, // but is banned from it until T;
		"doc:b#viewer@user:bob"+exp) // bob views b until T.
	before, after := T.Add(-time.Second), T
	ctx := context.Background()
	check := func(now time.Time, doc, who string) (Result, tuple.Expiration) {
		t.Helper()
		ev := New(e.schema, e.ds.At(e.head()), Options{Now: now})
		res, err := ev.Check(ctx, Request{Resource: tuple.Object{Type: "doc", ID: doc}, Permission: "view", Subject: tuple.Subject{Type: "user", ID: who}})
		if err != nil {
			t.Fatal(err)
		}
		return res, ev.Until()
	}
	for _, c := range []struct {
		now       time.Time
		doc, who  string
		want      Result
		wantUntil tuple.Expiration
	}{
		// The ban, on the subtracted side, decides until it expires, and
		// bounds how long the denial holds.
		{before, "a", "ann", Denied, tuple.ExpiresAt(T)},
		{after, "a", "ann", Allowed, 0},
		{before, "b", "bob", Allowed, tuple.ExpiresAt(T)},
		{after, "b", "bob", Denied, 0},
	} {
		res, until := check(c.now, c.doc, c.who)
		if res != c.want {
			t.Errorf("%s views %s at %v: %v, want %v", c.who, c.doc, c.now, res, c.want)
		}
		if c.wantUntil != 0 && until != c.wantUntil {
			t.Errorf("%s views %s at %v: holds until %v, want %v", c.who, c.doc, c.now, until, c.wantUntil)
		}
	}
}

// An expiring relationship counts only where its relation lists the type
// "with expiration", and a plain one only where it lists the plain type.
func TestExpirationTrait(t *testing.T) {
	e := newEnv(t, expirySchema)
	// Written straight to the store, as a forced schema change would leave
	// them: expiring under plain, and plain under "with expiration".
	exp := tuple.ExpiresAt(T)
	e.writeRels(tuple.Relationship{Resource: tuple.Object{Type: "doc", ID: "p"}, Relation: "plain", Subject: tuple.Subject{Type: "user", ID: "eve"}, Expiration: exp},
		tuple.MustParse("doc:q#banned@user:eve"), tuple.MustParse("doc:q#plain@user:eve"))
	ctx := context.Background()
	for doc, want := range map[string]Result{"p": Denied, "q": Allowed} {
		ev := New(e.schema, e.ds.At(e.head()), Options{Now: T.Add(-time.Hour)})
		res, err := ev.Check(ctx, Request{Resource: tuple.Object{Type: "doc", ID: doc}, Permission: "view", Subject: tuple.Subject{Type: "user", ID: "eve"}})
		if err != nil || res != want {
			t.Errorf("eve views %s: %v, %v; want %v", doc, res, err, want)
		}
		// p's expiring relationship didn't count, but was read: the denial
		// is bounded by it all the same, which can only err on the side of
		// computing again.
		if doc == "p" && ev.Until() != exp {
			t.Errorf("eve views p: holds until %v, want %v, the expiration read", ev.Until(), exp)
		}
	}
}

// writeRels writes relationships straight to the store, past the schema.
func (e *env) writeRels(rels ...tuple.Relationship) {
	e.t.Helper()
	var ups []datastore.Update
	for _, r := range rels {
		ups = append(ups, datastore.Update{Op: datastore.Touch, Rel: r})
	}
	if _, err := e.ds.Write(context.Background(), datastore.WriteRequest{Updates: ups}); err != nil {
		e.t.Fatal(err)
	}
}

// A walk kept in the cache serves later requests only: a lookup at t0 must
// not get the walk made at t1 > t0, which lacks relationships that expired
// in between.
func TestWalkCacheServesNoEarlierRequest(t *testing.T) {
	exp := "[expiration:" + T.Format(time.RFC3339) + "]"
	e := newEnv(t, expirySchema, "doc:b#viewer@user:bob"+exp, "doc:c#viewer@user:bob")
	walks := NewWalkCache(1 << 20)
	bobSub := tuple.Subject{Type: "user", ID: "bob"}
	lookup := func(now time.Time) []string {
		t.Helper()
		ids, _, err := New(e.schema, e.ds.At(e.head()), Options{Now: now, Walks: walks}).LookupResources(context.Background(), "doc", "view", bobSub, "", 100)
		if err != nil {
			t.Fatal(err)
		}
		return ids
	}
	if got := lookup(T); !slices.Equal(got, []string{"c"}) {
		t.Fatalf("at T: %v, want [c]", got)
	}
	if got := lookup(T.Add(-time.Second)); !slices.Equal(got, []string{"b", "c"}) {
		t.Fatalf("just before T, after a walk made at T: %v, want [b c]", got)
	}
	// And the earlier walk, now kept, serves a later request correctly.
	if got := lookup(T.Add(time.Second)); !slices.Equal(got, []string{"c"}) {
		t.Fatalf("after T, from the earlier walk: %v, want [c]", got)
	}
	if s := walks.Stats(); s.Entries != 1 || s.Hits != 1 || s.Misses != 2 {
		t.Fatalf("walk cache %+v, want 1 entry, 1 hit, 2 misses", s)
	}
}
