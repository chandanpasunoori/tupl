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

// WaveFilters is what a lookup's prefetch reads of n documents w00000,
// w00001, ... at once: on each, the viewer relation's subject user:alice,
// its wildcard and its team#member subject sets, and the parent relation
// whole, as an arrow reads it.
func WaveFilters(n int) []datastore.Filter {
	var fs []datastore.Filter
	for i := range n {
		on := func(rel string, sf *datastore.SubjectFilter) datastore.Filter {
			return datastore.Filter{ResourceType: "doc", ResourceID: fmt.Sprintf("w%05d", i), Relation: rel, Subject: sf}
		}
		fs = append(fs,
			on("viewer", &datastore.SubjectFilter{Type: "user", ID: "alice", Relation: new("")}),
			on("viewer", &datastore.SubjectFilter{Type: "user", ID: "*", Relation: new("")}),
			on("viewer", &datastore.SubjectFilter{Type: "team", Relation: new("member")}),
			on("parent", nil))
	}
	return fs
}

// testQueryEachWave: a lookup's wave, thousands of filters that differ only
// in their resource ids, matching thousands of relationships, comes back
// as each filter read alone would, alone and with a filter that overlaps
// them all.
func testQueryEachWave(t *testing.T, b Backend) {
	ds := open(t, b)
	const docs = 1200
	var ups []datastore.Update
	add := func(k string) {
		ups = append(ups, datastore.Update{Op: datastore.Touch, Rel: rel(k)})
		if len(ups) == 1000 {
			write(t, ds, ups)
			ups = nil
		}
	}
	for i := range docs {
		d := fmt.Sprintf("doc:w%05d", i)
		add(fmt.Sprintf("%s#parent@folder:f%d", d, i%7))
		if i%2 == 0 {
			add(d + "#viewer@user:alice")
		}
		if i%3 == 0 {
			add(d + "#viewer@user:*")
		}
		for j := range 5 {
			add(fmt.Sprintf("%s#viewer@team:t%d#member", d, j))
		}
	}
	add("doc:other#viewer@user:alice")
	write(t, ds, ups)
	r := ds.At(head(t, ds))
	// 4,000 filters matching about 6,800 relationships: the SQL stores read
	// them with one statement, in pages, so a row a page repeats or skips
	// shows.
	wantEach(t, r, WaveFilters(1000))
	// All of them, with a filter that overlaps them all: the SQL stores and
	// MongoDB read them in two statements or aggregations, which both find
	// some of the same relationships.
	fs := append(WaveFilters(docs), datastore.Filter{ResourceType: "doc", Relation: "parent"})
	wantEach(t, r, fs)
	got, err := eachFull(r, fs)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(got[len(got)-1]); n != docs {
		t.Fatalf("the overlapping filter got %d parents, want %d", n, docs)
	}
}

// WalkFilters is what a walk back from a subject reads of n groups g0000,
// g0001, ... and n folders f0000, f0001, ... at once: the subject sets that
// name each group's members, and the documents whose parent is each folder.
func WalkFilters(n int) []datastore.Filter {
	var fs []datastore.Filter
	for i := range n {
		fs = append(fs,
			datastore.Filter{Subject: &datastore.SubjectFilter{Type: "group", ID: fmt.Sprintf("g%04d", i), Relation: new("member")}},
			datastore.Filter{ResourceType: "doc", Relation: "parent", Subject: &datastore.SubjectFilter{Type: "folder", ID: fmt.Sprintf("f%04d", i)}})
	}
	return fs
}

// testQueryEachWalk: a walk's level, thousands of filters that differ only
// in their subject ids, matching thousands of relationships, comes back as
// each filter read alone would.
func testQueryEachWalk(t *testing.T, b Backend) {
	ds := open(t, b)
	const n = 1100
	var ups []datastore.Update
	add := func(k string) {
		ups = append(ups, datastore.Update{Op: datastore.Touch, Rel: rel(k)})
		if len(ups) == 1000 {
			write(t, ds, ups)
			ups = nil
		}
	}
	for i := range n {
		g := fmt.Sprintf("group:g%04d#member", i)
		add(fmt.Sprintf("team:t%02d#member@%s", i%50, g))
		add(fmt.Sprintf("doc:d%04d#viewer@%s", i, g))
		for j := range 3 {
			add(fmt.Sprintf("doc:w%04d_%d#parent@folder:f%04d", i, j, i))
		}
	}
	add("doc:other#viewer@group:g0001")
	write(t, ds, ups)
	r := ds.At(head(t, ds))
	fs := WalkFilters(n)
	wantEach(t, r, fs)
	got, err := eachFull(r, fs)
	if err != nil {
		t.Fatal(err)
	}
	if len(got[0]) != 2 || len(got[1]) != 3 {
		t.Fatalf("group g0000 got %d subject sets and folder f0000 %d documents, want 2 and 3", len(got[0]), len(got[1]))
	}
}

// testQueryEachBulk: a bulk check's hop, hundreds of filters that each pin
// one relationship to a different subject, read with shapes by resource id
// and by subject id and a filter that overlaps them all, comes back as each
// filter read alone would.
func testQueryEachBulk(t *testing.T, b Backend) {
	ds := open(t, b)
	var ups []datastore.Update
	add := func(k string) { ups = append(ups, datastore.Update{Op: datastore.Touch, Rel: rel(k)}) }
	for i := range 300 {
		add(fmt.Sprintf("doc:%04d#viewer@user:u%d", i, i))
	}
	for i := range 30 {
		w, g := fmt.Sprintf("doc:w%05d", i), fmt.Sprintf("group:g%04d#member", i)
		add(w + "#viewer@user:alice")
		add(fmt.Sprintf("%s#viewer@team:t%d#member", w, i%3))
		add(fmt.Sprintf("%s#parent@folder:f%04d", w, i))
		add(fmt.Sprintf("team:t%d#member@%s", i%3, g))
	}
	write(t, ds, ups)
	var fs []datastore.Filter
	for i := range 300 {
		fs = append(fs, datastore.Filter{ResourceType: "doc", ResourceID: fmt.Sprintf("%04d", i), Relation: "viewer",
			Subject: &datastore.SubjectFilter{Type: "user", ID: fmt.Sprintf("u%d", (i*7)%300), Relation: new("")}})
	}
	fs = append(fs, WaveFilters(30)...)
	fs = append(fs, WalkFilters(30)...)
	fs = append(fs, datastore.Filter{ResourceType: "doc", Relation: "viewer"})
	// Probes for many subjects on one object, as LookupSubjects makes.
	for i := range 40 {
		fs = append(fs, datastore.Filter{ResourceType: "doc", ResourceID: "0007", Relation: "viewer",
			Subject: &datastore.SubjectFilter{Type: "user", ID: fmt.Sprintf("u%d", i), Relation: new("")}})
	}
	wantEach(t, ds.At(head(t, ds)), fs)
}
