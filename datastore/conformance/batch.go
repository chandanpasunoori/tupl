package conformance

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/tuple"
)

// eachFull answers fs with datastore.QueryEach, which uses the store's own
// batched read when it has one, in each relationship's full form.
func eachFull(r datastore.Reader, fs []datastore.Filter) ([][]string, error) {
	got, err := datastore.QueryEach(context.Background(), r, fs)
	if err != nil {
		return nil, err
	}
	out := make([][]string, len(got))
	for i, rels := range got {
		for _, rel := range rels {
			out[i] = append(out[i], rel.Full())
		}
	}
	return out, nil
}

// oneFull answers f with Query, in each relationship's full form.
func oneFull(t *testing.T, r datastore.Reader, f datastore.Filter) []string {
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

// wantEach checks that reading fs together gives each filter what reading
// it alone does.
func wantEach(t *testing.T, r datastore.Reader, fs []datastore.Filter) {
	t.Helper()
	got, err := eachFull(r, fs)
	if err != nil {
		t.Fatalf("QueryEach: %v", err)
	}
	if len(got) != len(fs) {
		t.Fatalf("QueryEach returned %d lists for %d filters", len(got), len(fs))
	}
	for i, f := range fs {
		if want := oneFull(t, r, f); !slices.Equal(got[i], want) {
			t.Errorf("filter %d, %v, read with the others:\n got  %v\n want %v", i, f, got[i], want)
		}
	}
}

// testQueryEach: reading several filters at once gives each one what
// reading it alone does, overlapping or not, past one batch, at a pinned
// revision, with expirations and caveats; a bad filter or revision fails.
func testQueryEach(t *testing.T, b Backend) {
	ds := open(t, b)
	ctx := context.Background()
	expiring := rel("doc:1#viewer@team:qa#member")
	expiring.Expiration = tuple.ExpiresAt(time.Now().Add(time.Hour))
	extra := []tuple.Relationship{expiring, caveated(t, "doc:1#viewer@user:carol", "on_weekdays", `{"tz":"UTC"}`)}
	var ups []datastore.Update
	for _, r := range extra {
		ups = append(ups, datastore.Update{Op: datastore.Touch, Rel: r})
	}
	r1 := write(t, ds, touch(filterData...), ups)
	sub := func(typ, id string, rel *string) *datastore.SubjectFilter {
		return &datastore.SubjectFilter{Type: typ, ID: id, Relation: rel}
	}
	none := new("")
	node := func(s *datastore.SubjectFilter) datastore.Filter {
		return datastore.Filter{ResourceType: "doc", ResourceID: "1", Relation: "viewer", Subject: s}
	}
	// What a check asks of one relation: the subject, its type's wildcard,
	// and each subject set; then other shapes, overlaps and a miss.
	checkFs := []datastore.Filter{
		node(sub("user", "alice", none)),
		node(sub("user", "*", none)),
		node(sub("team", "", new("member"))),
	}
	wantEach(t, ds.At(r1), checkFs)
	wantEach(t, ds.At(r1), []datastore.Filter{
		node(sub("user", "carol", none)),
		node(sub("team", "qa", new("member"))),
		node(sub("user", "", nil)),
		node(sub("user", "nobody", none)),
		{ResourceType: "doc", ResourceID: "1"},
		{Subject: sub("user", "alice", nil)},
		{ResourceType: "folder", ResourceID: "f1", Relation: "viewer", Subject: sub("team", "", new("admin"))},
		{All: true},
		{ResourceType: "nothing"},
		node(sub("user", "alice", none)),
	})

	// At an older revision, and at one past the head.
	r2 := write(t, ds, del("doc:1#viewer@user:alice"), touch("doc:1#viewer@team:ops#member"))
	wantEach(t, ds.At(r1), checkFs)
	wantEach(t, ds.At(r2), checkFs)
	got, err := eachFull(ds.At(r1), checkFs)
	if err != nil || len(got[0]) != 1 {
		t.Fatalf("at revision %d alice's grant was there: %v, %v", r1, got, err)
	}
	if got, err = eachFull(ds.At(r2), checkFs); err != nil || len(got[0]) != 0 || len(got[2]) != 3 {
		t.Fatalf("at revision %d alice's grant was gone and ops was in: %v, %v", r2, got, err)
	}
	_, err = eachFull(ds.At(r2+1), checkFs)
	wantErr(t, err, datastore.ErrRevisionUnavailable)

	// A bad filter fails the whole read.
	_, err = eachFull(ds.At(r2), []datastore.Filter{checkFs[0], {ResourceType: "Doc"}})
	if !errors.Is(err, datastore.ErrInvalid) {
		t.Errorf("a bad filter among good ones: got %v, want ErrInvalid", err)
	}
	if _, err := datastore.QueryEach(ctx, ds.At(r2), nil); err != nil {
		t.Errorf("no filters: %v", err)
	}
}

// testQueryEachLarge: filters that match more than one batch between them,
// or each, still come back whole.
func testQueryEachLarge(t *testing.T, b Backend) {
	ds := open(t, b)
	var ups []datastore.Update
	for i := range 2500 {
		k := fmt.Sprintf("doc:%05d#viewer@user:u", i)
		if i%2 == 1 {
			k = fmt.Sprintf("doc:%05d#editor@user:u", i)
		}
		ups = append(ups, datastore.Update{Op: datastore.Touch, Rel: rel(k)})
		if len(ups) == 1000 || i == 2499 {
			write(t, ds, ups)
			ups = nil
		}
	}
	r := ds.At(head(t, ds))
	viewers := datastore.Filter{ResourceType: "doc", Relation: "viewer"}
	editors := datastore.Filter{ResourceType: "doc", Relation: "editor"}
	one := datastore.Filter{ResourceType: "doc", ResourceID: "00007", Relation: "editor",
		Subject: &datastore.SubjectFilter{Type: "user", ID: "u", Relation: new("")}}
	wantEach(t, r, []datastore.Filter{viewers, editors})
	wantEach(t, r, []datastore.Filter{one, {ResourceType: "doc"}})
	got, err := eachFull(r, []datastore.Filter{viewers, editors, one})
	if err != nil {
		t.Fatal(err)
	}
	if len(got[0]) != 1250 || len(got[1]) != 1250 || len(got[2]) != 1 {
		t.Fatalf("got %d viewers, %d editors and %d exact, want 1250, 1250 and 1", len(got[0]), len(got[1]), len(got[2]))
	}
}
