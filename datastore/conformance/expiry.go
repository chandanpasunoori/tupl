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

	// At the exact microsecond: one before its expiration a relationship
	// counts, and at its expiration it doesn't, in every store as in
	// tuple.Expired.
	t.Run("AtTheExpiration", func(t *testing.T) {
		ds := open(t, b)
		if _, err := writeAt(ds, base, up(datastore.Touch, expiring("doc:a#viewer@user:u", e1))); err != nil {
			t.Fatal(err)
		}
		justBefore := e1.Add(-time.Microsecond)
		match := []datastore.Precondition{{Filter: datastore.Filter{ResourceType: "doc", ResourceID: "a"}, Must: datastore.Match}}
		if _, err := ds.Write(context.Background(), datastore.WriteRequest{Preconditions: match, Now: justBefore}); err != nil {
			t.Fatalf("a microsecond before, a condition that it matches: %v", err)
		}
		var ce *datastore.ConditionError
		if _, err := ds.Write(context.Background(), datastore.WriteRequest{Preconditions: match, Now: e1}); !errors.As(err, &ce) {
			t.Fatalf("at the expiration, a condition that it matches: %v, want a failed condition", err)
		}
		for now, want := range map[time.Time]int{justBefore: 1, e1: 0} {
			if res, err := ds.Delete(context.Background(), datastore.DeleteRequest{Filter: doc, DryRun: true, Now: now}); err != nil || res.Count != want {
				t.Fatalf("a dry-run delete at %v counts %d, %v; want %d", now, res.Count, err, want)
			}
		}
		_, err := writeAt(ds, justBefore, up(datastore.Create, rel("doc:a#viewer@user:u")))
		wantErr(t, err, datastore.ErrAlreadyExists)
		if res, err := ds.DeleteExpired(context.Background(), justBefore, 10); err != nil || res.Count != 0 {
			t.Fatalf("a sweep a microsecond before deleted %d, %v; want 0", res.Count, err)
		}
		if res, err := ds.DeleteExpired(context.Background(), e1, 10); err != nil || res.Count != 1 {
			t.Fatalf("a sweep at the expiration deleted %d, %v; want 1", res.Count, err)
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

func testSweep(t *testing.T, b Backend) {
	ctx := context.Background()
	base := time.Now().UTC().Truncate(time.Second)
	e1, e2, e3 := base.Add(time.Hour), base.Add(2*time.Hour), base.Add(3*time.Hour)
	doc := datastore.Filter{ResourceType: "doc"}
	up := func(r tuple.Relationship) datastore.Update { return datastore.Update{Op: datastore.Touch, Rel: r} }
	sweep := func(t *testing.T, ds datastore.Datastore, before time.Time, limit int) datastore.SweepResult {
		t.Helper()
		res, err := ds.DeleteExpired(ctx, before, limit)
		if err != nil {
			t.Fatalf("DeleteExpired: %v", err)
		}
		return res
	}

	t.Run("DeletesExpired", func(t *testing.T) {
		ds := open(t, b)
		rels := []tuple.Relationship{
			expiring("doc:a#viewer@user:u", e1), expiring("doc:b#viewer@user:u", e1.Add(time.Microsecond)),
			expiring("doc:c#viewer@user:u", e2), expiring("doc:d#viewer@user:u", e3), rel("doc:f#viewer@user:u"),
		}
		var ups []datastore.Update
		for _, r := range rels {
			ups = append(ups, up(r))
		}
		r1, err := writeAt(ds, base, ups...)
		if err != nil {
			t.Fatal(err)
		}
		// Everything expired by before, before itself included, goes.
		res := sweep(t, ds, e2, 10)
		if res.Count != 3 || res.Revision != r1+1 || res.Next != tuple.ExpiresAt(e3) {
			t.Fatalf("sweep: %+v, want 3 deleted in revision %d, next %v", res, r1+1, tuple.ExpiresAt(e3))
		}
		want := []string{rels[3].Full(), rels[4].Full()}
		if got := full(t, ds.At(res.Revision), doc); !slices.Equal(got, want) {
			t.Fatalf("after the sweep: %v, want %v", got, want)
		}
		if got := full(t, ds.At(r1), doc); len(got) != 5 {
			t.Fatalf("the revision before the sweep: %v, want all 5", got)
		}
		wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		for c, err := range ds.Watch(wctx, r1) {
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, r := range c.Deleted {
				got = append(got, r.Full())
			}
			if want := []string{rels[0].Full(), rels[1].Full(), rels[2].Full()}; c.Revision != res.Revision || !slices.Equal(got, want) {
				t.Fatalf("watch: revision %d deleted %v, want %d deleting %v", c.Revision, got, res.Revision, want)
			}
			break
		}
		// Nothing left to sweep writes nothing.
		if again := sweep(t, ds, e2, 10); again.Count != 0 || again.Revision != res.Revision || again.Next != tuple.ExpiresAt(e3) {
			t.Fatalf("a second sweep: %+v, want nothing deleted at %d", again, res.Revision)
		}
	})

	t.Run("Limit", func(t *testing.T) {
		ds := open(t, b)
		// Written out of order; they expire a second apart.
		d0, d1 := expiring("doc:d#viewer@user:u", e1), expiring("doc:b#viewer@user:u", e1.Add(time.Second))
		d2, d3 := expiring("doc:a#viewer@user:u", e1.Add(2*time.Second)), expiring("doc:c#viewer@user:u", e1.Add(3*time.Second))
		if _, err := writeAt(ds, base, up(d2), up(d0), up(d3), up(d1)); err != nil {
			t.Fatal(err)
		}
		// The earliest first. Two are left, both already expired, and Next
		// is the earlier of them: the oldest still stored, which the lag
		// is measured from.
		if res := sweep(t, ds, e2, 2); res.Count != 2 || res.Next != d2.Expiration {
			t.Fatalf("a sweep of 2: %+v, want 2 deleted, next %v (the earlier left)", res, d2.Expiration)
		}
		if got := full(t, ds.At(head(t, ds)), doc); !slices.Equal(got, []string{d2.Full(), d3.Full()}) {
			t.Fatalf("after a sweep of 2: %v, want the two latest, %s and %s", got, d2.Full(), d3.Full())
		}
		if res := sweep(t, ds, e2, 2); res.Count != 2 || res.Next != 0 {
			t.Fatalf("the next sweep: %+v, want 2 deleted and none left", res)
		}
		_, err := ds.DeleteExpired(ctx, e2, 0)
		wantErr(t, err, datastore.ErrInvalid)
	})

	t.Run("SparesRefreshed", func(t *testing.T) {
		ds := open(t, b)
		if _, err := writeAt(ds, base, up(expiring("doc:a#viewer@user:u", e1))); err != nil {
			t.Fatal(err)
		}
		refreshed := expiring("doc:a#viewer@user:u", e3)
		if _, err := writeAt(ds, base, up(refreshed)); err != nil {
			t.Fatal(err)
		}
		if res := sweep(t, ds, e2, 10); res.Count != 0 {
			t.Fatalf("a sweep after a refresh deleted %d", res.Count)
		}
		if got := full(t, ds.At(head(t, ds)), doc); !slices.Equal(got, []string{refreshed.Full()}) {
			t.Fatalf("after the sweep: %v, want %s", got, refreshed.Full())
		}
	})

	// The refresh lands between the sweep's read of its candidates and its
	// write, where only the conditional delete can spare it.
	t.Run("SparesRefreshedMidway", func(t *testing.T) {
		if b.SweepHook == nil {
			t.Skip("the backend chooses and deletes in one atomic step")
		}
		ds := open(t, b)
		if _, err := writeAt(ds, base, up(expiring("doc:a#viewer@user:u", e1))); err != nil {
			t.Fatal(err)
		}
		refreshed := expiring("doc:a#viewer@user:u", e3)
		ran := false
		b.SweepHook(ds, func() {
			if !ran {
				ran = true
				if _, err := writeAt(ds, base, up(refreshed)); err != nil {
					t.Errorf("the refresh: %v", err)
				}
			}
		})
		if res := sweep(t, ds, e2, 10); res.Count != 0 || !ran {
			t.Fatalf("a sweep with a refresh midway deleted %d (hook ran: %v)", res.Count, ran)
		}
		if got := full(t, ds.At(head(t, ds)), doc); !slices.Equal(got, []string{refreshed.Full()}) {
			t.Fatalf("after the sweep: %v, want %s", got, refreshed.Full())
		}
	})
}
