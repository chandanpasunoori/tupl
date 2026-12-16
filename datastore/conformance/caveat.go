package conformance

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/tuple"
)

// caveated is s under caveat name with context ctx, made canonical.
func caveated(t *testing.T, s, name, ctx string) tuple.Relationship {
	t.Helper()
	r := tuple.MustParse(s)
	r.Caveat.Name = name
	if ctx != "" {
		canon, err := tuple.CanonicalContext(ctx)
		if err != nil {
			t.Fatal(err)
		}
		r.Caveat.Context = canon
	}
	return r
}

// watchOne returns the change at revision rev.
func watchOne(t *testing.T, ds datastore.Datastore, rev datastore.Revision) datastore.Change {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for c, err := range ds.Watch(ctx, rev-1) {
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	t.Fatal("watch ended without a change")
	return datastore.Change{}
}

func fulls(rels []tuple.Relationship) []string {
	out := make([]string, len(rels))
	for i, r := range rels {
		out[i] = r.Full()
	}
	return out
}

func testCaveats(t *testing.T, b Backend) {
	base := time.Now().UTC().Truncate(time.Second)
	exp := base.Add(time.Hour + 7*time.Microsecond)
	doc := datastore.Filter{ResourceType: "doc"}
	up := func(op datastore.Op, r tuple.Relationship) datastore.Update { return datastore.Update{Op: op, Rel: r} }
	// A context with what a store could mangle: text with quotes, a
	// separator of every kind the stores use and non-ASCII letters, a
	// number past a double's precision, and nesting.
	const awkward = `{"s":"a\"b,c;d:e\tf é","n":12345678901234567890,"z":{"q":[1,2.5,true,null]}}`

	t.Run("RoundTrip", func(t *testing.T) {
		ds := open(t, b)
		rels := []tuple.Relationship{
			caveated(t, "doc:a#viewer@user:u", "on_net", awkward),
			caveated(t, "doc:b#viewer@user:u", "acme/hours", ""),
			caveated(t, "doc:c#viewer@user:u", "on_net", `{"cidr":"10.0.0.0/8"}`),
			rel("doc:d#viewer@user:u"),
		}
		rels[2].Expiration = tuple.ExpiresAt(exp)
		var ups []datastore.Update
		for _, r := range rels {
			ups = append(ups, up(datastore.Touch, r))
		}
		rev, err := writeAt(ds, base, ups...)
		if err != nil {
			t.Fatal(err)
		}
		want := fulls(rels)
		if got := full(t, ds.At(rev), doc); !slices.Equal(got, want) {
			t.Fatalf("read: got  %v\nwant %v", got, want)
		}
		if got := fulls(watchOne(t, ds, rev).Created); !slices.Equal(got, want) {
			t.Fatalf("watch: got  %v\nwant %v", got, want)
		}
		// A delete and a sweep report what they removed, caveat and all.
		rev, err = writeAt(ds, base, up(datastore.Delete, rel("doc:a#viewer@user:u")))
		if err != nil {
			t.Fatal(err)
		}
		if got := fulls(watchOne(t, ds, rev).Deleted); !slices.Equal(got, want[:1]) {
			t.Fatalf("watch of the delete: got %v, want %v", got, want[:1])
		}
		res, err := ds.DeleteExpired(context.Background(), exp, 10)
		if err != nil || res.Count != 1 {
			t.Fatalf("sweep: %+v, %v; want the one that expires", res, err)
		}
		if got := fulls(watchOne(t, ds, res.Revision).Deleted); !slices.Equal(got, want[2:3]) {
			t.Fatalf("watch of the sweep: got %v, want %v", got, want[2:3])
		}
		res2, err := ds.Delete(context.Background(), datastore.DeleteRequest{Filter: datastore.Filter{ResourceType: "doc", ResourceID: "b"}, Now: base})
		if err != nil || res2.Count != 1 {
			t.Fatalf("delete by filter: %+v, %v", res2, err)
		}
		if got := fulls(watchOne(t, ds, res2.Revision).Deleted); !slices.Equal(got, want[1:2]) {
			t.Fatalf("watch of the delete by filter: got %v, want %v", got, want[1:2])
		}
	})

	t.Run("TouchReplaces", func(t *testing.T) {
		ds := open(t, b)
		const s = "doc:a#viewer@user:u"
		write := func(r tuple.Relationship) datastore.Revision {
			t.Helper()
			rev, err := writeAt(ds, base, up(datastore.Touch, r))
			if err != nil {
				t.Fatal(err)
			}
			return rev
		}
		steps := []tuple.Relationship{
			caveated(t, s, "on_net", `{"cidr":"10.0.0.0/8"}`),
			caveated(t, s, "on_net", `{"cidr":"10.0.0.0/16"}`), // another context
			caveated(t, s, "on_net", ""),                       // none
			caveated(t, s, "other", ""),                        // another caveat
			rel(s),                                             // no caveat
			caveated(t, s, "on_net", ""),                       // one again
		}
		revs := make([]datastore.Revision, len(steps))
		for i, r := range steps {
			revs[i] = write(r)
			if i > 0 && revs[i] <= revs[i-1] {
				t.Fatalf("step %d, touch with %s: revision %d, want one after %d", i, r.Full(), revs[i], revs[i-1])
			}
			// The same again changes nothing.
			if again := write(r); again != revs[i] {
				t.Fatalf("step %d, the same touch again: revision %d, want %d unchanged", i, again, revs[i])
			}
		}
		for i, r := range steps {
			if got := full(t, ds.At(revs[i]), doc); !slices.Equal(got, []string{r.Full()}) {
				t.Errorf("at revision %d: %v, want [%s]", revs[i], got, r.Full())
			}
		}
	})
}
