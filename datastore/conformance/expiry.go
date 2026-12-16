package conformance

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/tuple"
)

// The expiration tests write at a now they choose, so that a relationship
// can expire within the test without waiting: base, then after, past every
// expiration they write.
func expiring(s string, at time.Time) tuple.Relationship {
	r := tuple.MustParse(s)
	r.Expiration = tuple.ExpiresAt(at)
	return r
}

func writeAt(ds datastore.Datastore, now time.Time, ups ...datastore.Update) (datastore.Revision, error) {
	return ds.Write(context.Background(), datastore.WriteRequest{Updates: ups, Now: now})
}

// full lists what a reader stores for f, expired or not, with expirations.
func full(t *testing.T, r datastore.Reader, f datastore.Filter) []string {
	t.Helper()
	var out []string
	for rel, err := range r.Query(context.Background(), f, datastore.Page{}) {
		if err != nil {
			t.Fatalf("query %v: %v", f, err)
		}
		out = append(out, rel.Full())
	}
	return out
}

func testExpiration(t *testing.T, b Backend) {
	if b.NoExpiration {
		t.Skip("the backend doesn't store expirations yet")
	}
	base := time.Now().UTC().Truncate(time.Second)
	e1 := base.Add(time.Hour + 123456*time.Microsecond)
	e2 := base.Add(2 * time.Hour)
	after := base.Add(3 * time.Hour)
	doc := datastore.Filter{ResourceType: "doc"}
	up := func(op datastore.Op, r tuple.Relationship) datastore.Update { return datastore.Update{Op: op, Rel: r} }

	t.Run("RoundTrip", func(t *testing.T) {
		ds := open(t, b)
		// A microsecond, a millisecond and a whole second come back exact,
		// in UTC; a relationship without one comes back without one.
		ms := base.Add(time.Hour + 5*time.Millisecond)
		rev, err := writeAt(ds, base,
			up(datastore.Touch, expiring("doc:a#viewer@user:u", e1)),
			up(datastore.Touch, expiring("doc:b#viewer@user:u", ms)),
			up(datastore.Touch, expiring("doc:c#viewer@user:u", e2)),
			up(datastore.Touch, rel("doc:d#viewer@user:u")))
		if err != nil {
			t.Fatal(err)
		}
		want := []string{
			"doc:a#viewer@user:u[expiration:" + tuple.ExpiresAt(e1).String() + "]",
			"doc:b#viewer@user:u[expiration:" + tuple.ExpiresAt(ms).String() + "]",
			"doc:c#viewer@user:u[expiration:" + tuple.ExpiresAt(e2).String() + "]",
			"doc:d#viewer@user:u",
		}
		if got := full(t, ds.At(rev), doc); !slices.Equal(got, want) {
			t.Fatalf("got  %v\nwant %v", got, want)
		}
		// Watch carries them too.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for c, err := range ds.Watch(ctx, rev-1) {
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, r := range c.Created {
				got = append(got, r.Full())
			}
			if !slices.Equal(got, want) {
				t.Fatalf("watch: got %v\nwant %v", got, want)
			}
			break
		}
	})

	t.Run("TouchReplaces", func(t *testing.T) {
		ds := open(t, b)
		r1, err := writeAt(ds, base, up(datastore.Touch, expiring("doc:a#viewer@user:u", e1)))
		if err != nil {
			t.Fatal(err)
		}
		// The same expiration again changes nothing.
		if r, err := writeAt(ds, base, up(datastore.Touch, expiring("doc:a#viewer@user:u", e1))); err != nil || r != r1 {
			t.Fatalf("touch with the same expiration: revision %d, %v; want %d unchanged", r, err, r1)
		}
		// Another expiration, or none, is a new version.
		r2, err := writeAt(ds, base, up(datastore.Touch, expiring("doc:a#viewer@user:u", e2)))
		if err != nil || r2 <= r1 {
			t.Fatalf("touch with another expiration: revision %d, %v; want one after %d", r2, err, r1)
		}
		r3, err := writeAt(ds, base, up(datastore.Touch, rel("doc:a#viewer@user:u")))
		if err != nil || r3 <= r2 {
			t.Fatalf("touch without an expiration: revision %d, %v; want one after %d", r3, err, r2)
		}
		for rev, want := range map[datastore.Revision]string{
			r1: "doc:a#viewer@user:u[expiration:" + tuple.ExpiresAt(e1).String() + "]",
			r2: "doc:a#viewer@user:u[expiration:" + tuple.ExpiresAt(e2).String() + "]",
			r3: "doc:a#viewer@user:u",
		} {
			if got := full(t, ds.At(rev), doc); !slices.Equal(got, []string{want}) {
				t.Errorf("at revision %d: %v, want [%s]", rev, got, want)
			}
		}
	})

	t.Run("ExpiredIsAbsent", func(t *testing.T) {
		ds := open(t, b)
		if _, err := writeAt(ds, base, up(datastore.Touch, expiring("doc:a#viewer@user:u", e1)), up(datastore.Touch, expiring("doc:b#viewer@user:u", e1))); err != nil {
			t.Fatal(err)
		}
		// Before it expires, it is there: Create fails, a condition sees it,
		// and a delete counts it.
		_, err := writeAt(ds, base, up(datastore.Create, rel("doc:a#viewer@user:u")))
		wantErr(t, err, datastore.ErrAlreadyExists)
		match := []datastore.Precondition{{Filter: datastore.Filter{ResourceType: "doc", ResourceID: "a"}, Must: datastore.Match}}
		if _, err := ds.Write(context.Background(), datastore.WriteRequest{Preconditions: match, Now: base}); err != nil {
			t.Fatalf("before it expires, a condition that it matches: %v", err)
		}
		res, err := ds.Delete(context.Background(), datastore.DeleteRequest{Filter: doc, DryRun: true, Now: base})
		if err != nil || res.Count != 2 {
			t.Fatalf("before they expire, a dry-run delete counts %d, %v; want 2", res.Count, err)
		}
		// After, it isn't: the same condition fails, a delete counts nothing,
		// and Create succeeds, replacing it.
		var ce *datastore.ConditionError
		if _, err := ds.Write(context.Background(), datastore.WriteRequest{Preconditions: match, Now: after}); !errors.As(err, &ce) {
			t.Fatalf("after it expires, a condition that it matches: %v, want a failed condition", err)
		}
		if res, err := ds.Delete(context.Background(), datastore.DeleteRequest{Filter: doc, DryRun: true, Now: after}); err != nil || res.Count != 0 {
			t.Fatalf("after they expire, a dry-run delete counts %d, %v; want 0", res.Count, err)
		}
		rev, err := writeAt(ds, after, up(datastore.Create, rel("doc:a#viewer@user:u")))
		if err != nil {
			t.Fatalf("create over an expired relationship: %v", err)
		}
		// Delete removes an expired one from storage.
		rev2, err := writeAt(ds, after, up(datastore.Delete, rel("doc:b#viewer@user:u")))
		if err != nil || rev2 <= rev {
			t.Fatalf("delete of an expired relationship: revision %d, %v; want a new one", rev2, err)
		}
		if got := full(t, ds.At(rev2), doc); !slices.Equal(got, []string{"doc:a#viewer@user:u"}) {
			t.Fatalf("stored after the create and delete: %v, want [doc:a#viewer@user:u]", got)
		}
	})

	t.Run("PastExpirationRefused", func(t *testing.T) {
		ds := open(t, b)
		_, err := writeAt(ds, after, up(datastore.Touch, expiring("doc:a#viewer@user:u", e1)))
		wantErr(t, err, datastore.ErrInvalid)
		if got := all(t, ds); len(got) != 0 {
			t.Fatalf("stored after a refused write: %v", got)
		}
	})
}
