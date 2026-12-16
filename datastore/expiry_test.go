package datastore_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/datastore/memory"
	"github.com/chandanpasunoori/tupl/tuple"
)

func TestLive(t *testing.T) {
	ctx := context.Background()
	ds := memory.New()
	t0 := time.Now().Add(time.Hour)
	// d00..d09: the even ones expire at t0, the odd ones never; d03 also
	// expires, an hour later.
	var ups []datastore.Update
	for i := range 10 {
		r := tuple.MustParse(fmt.Sprintf("doc:d%02d#viewer@user:u", i))
		switch {
		case i%2 == 0:
			r.Expiration = tuple.ExpiresAt(t0)
		case i == 3:
			r.Expiration = tuple.ExpiresAt(t0.Add(time.Hour))
		}
		ups = append(ups, datastore.Update{Op: datastore.Touch, Rel: r})
	}
	rev, err := ds.Write(ctx, datastore.WriteRequest{Updates: ups})
	if err != nil {
		t.Fatal(err)
	}
	ids := func(u *datastore.Unexpired, p datastore.Page) []string {
		t.Helper()
		var out []string
		for r, err := range u.Query(ctx, datastore.Filter{ResourceType: "doc"}, p) {
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, r.Resource.ID)
		}
		return out
	}

	before := datastore.Live(ds.At(rev), t0.Add(-time.Second))
	if got := ids(before, datastore.Page{}); len(got) != 10 {
		t.Fatalf("before t0: %v, want all 10", got)
	}
	if got := before.Next(); got != tuple.ExpiresAt(t0) {
		t.Fatalf("before t0, the next expiration is %v, want %v", got, tuple.ExpiresAt(t0))
	}

	at := datastore.Live(ds.At(rev), t0)
	if got, want := ids(at, datastore.Page{}), []string{"d01", "d03", "d05", "d07", "d09"}; !slices.Equal(got, want) {
		t.Fatalf("at t0: %v, want %v", got, want)
	}
	if got := at.Next(); got != tuple.ExpiresAt(t0.Add(time.Hour)) {
		t.Fatalf("at t0, the next expiration is %v, want d03's", got)
	}
	// A page's limit counts what is left, reading on past the expired.
	if got, want := ids(at, datastore.Page{Limit: 3}), []string{"d01", "d03", "d05"}; !slices.Equal(got, want) {
		t.Fatalf("at t0, a page of 3: %v, want %v", got, want)
	}
	if got, want := ids(at, datastore.Page{After: "doc:d05#viewer@user:u", Limit: 3}), []string{"d07", "d09"}; !slices.Equal(got, want) {
		t.Fatalf("at t0, the next page: %v, want %v", got, want)
	}
	// Live of a Live reads the store underneath once.
	if got := ids(datastore.Live(at, t0.Add(-time.Second)), datastore.Page{}); len(got) != 10 {
		t.Fatalf("Live over Live before t0: %v, want all 10", got)
	}
}

// batching is a reader that answers QueryEach itself, as a store over the
// network does, and counts the calls.
type batching struct {
	datastore.Reader
	calls int
}

func (b *batching) QueryEach(ctx context.Context, fs []datastore.Filter) ([][]tuple.Relationship, error) {
	b.calls++
	return datastore.QueryOneByOne(ctx, b.Reader, fs)
}

// Read together through Live, each filter gets what it would read alone:
// without what has expired, with the next expiration and any caveat noted,
// in one call to a store that batches.
func TestLiveQueryEach(t *testing.T) {
	ctx := context.Background()
	ds := memory.New()
	t0 := time.Now().Add(time.Hour)
	expiring := func(s string, at time.Time) tuple.Relationship {
		r := tuple.MustParse(s)
		r.Expiration = tuple.ExpiresAt(at)
		return r
	}
	caveated := tuple.MustParse("doc:a#viewer@team:t#member")
	caveated.Caveat.Name = "on_weekdays"
	var ups []datastore.Update
	for _, r := range []tuple.Relationship{
		expiring("doc:a#viewer@user:u1", t0),
		tuple.MustParse("doc:a#viewer@user:u2"),
		caveated,
		expiring("doc:a#editor@user:u1", t0.Add(time.Hour)),
	} {
		ups = append(ups, datastore.Update{Op: datastore.Touch, Rel: r})
	}
	rev, err := ds.Write(ctx, datastore.WriteRequest{Updates: ups})
	if err != nil {
		t.Fatal(err)
	}
	doc := func(rel string, sf *datastore.SubjectFilter) datastore.Filter {
		return datastore.Filter{ResourceType: "doc", ResourceID: "a", Relation: rel, Subject: sf}
	}
	u1 := &datastore.SubjectFilter{Type: "user", ID: "u1", Relation: new("")}
	users := &datastore.SubjectFilter{Type: "user"}
	read := func(u *datastore.Unexpired, fs ...datastore.Filter) [][]string {
		t.Helper()
		got, err := u.QueryEach(ctx, fs)
		if err != nil {
			t.Fatal(err)
		}
		out := make([][]string, len(got))
		for i, rels := range got {
			out[i] = []string{}
			for _, r := range rels {
				out[i] = append(out[i], r.String())
			}
		}
		return out
	}
	str := func(v [][]string) string { return fmt.Sprint(v) }

	b := &batching{Reader: ds.At(rev)}
	before := datastore.Live(b, t0.Add(-time.Second))
	got := read(before, doc("viewer", u1), doc("viewer", users), doc("editor", nil))
	if want := "[[doc:a#viewer@user:u1] [doc:a#viewer@user:u1 doc:a#viewer@user:u2] [doc:a#editor@user:u1]]"; str(got) != want {
		t.Fatalf("before t0: %v, want %v", got, want)
	}
	if b.calls != 1 {
		t.Fatalf("a store that batches was called %d times, want once", b.calls)
	}
	if before.Next() != tuple.ExpiresAt(t0) || before.TouchedCaveat() {
		t.Fatalf("before t0: next %v and caveat %v, want %v and none read", before.Next(), before.TouchedCaveat(), tuple.ExpiresAt(t0))
	}

	at := datastore.Live(b, t0)
	got = read(at, doc("viewer", u1), doc("viewer", nil), doc("editor", nil))
	if want := "[[] [doc:a#viewer@team:t#member doc:a#viewer@user:u2] [doc:a#editor@user:u1]]"; str(got) != want {
		t.Fatalf("at t0: %v, want %v", got, want)
	}
	if at.Next() != tuple.ExpiresAt(t0.Add(time.Hour)) || !at.TouchedCaveat() {
		t.Fatalf("at t0: next %v and caveat %v, want %v and one read", at.Next(), at.TouchedCaveat(), tuple.ExpiresAt(t0.Add(time.Hour)))
	}
}
