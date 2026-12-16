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
