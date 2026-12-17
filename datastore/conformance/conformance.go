// Package conformance is the test suite every datastore backend must pass
// unchanged.
package conformance

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/tuple"
)

// Backend tells the suite how to get stores.
type Backend struct {
	// Open returns a new, empty store. The suite closes it.
	Open func(t testing.TB) datastore.Datastore
	// Expire makes the store drop all history before its head. Tests that need
	// it are skipped when it is nil.
	Expire func(t testing.TB, ds datastore.Datastore)
	// Reopen returns another handle on the same storage, as a second process
	// or server instance would open it. Tests that need it are skipped when it
	// is nil.
	Reopen func(t testing.TB, ds datastore.Datastore) datastore.Datastore
	// SweepHook installs hook on ds, to run between DeleteExpired's read of
	// its candidates and its write. A backend that chooses and deletes in
	// one atomic step leaves it nil, and the test that needs it is skipped.
	SweepHook func(ds datastore.Datastore, hook func())
}

// Run runs the suite.
func Run(t *testing.T, b Backend) {
	tests := []struct {
		name string
		fn   func(*testing.T, Backend)
	}{
		{"EmptyStore", testEmptyStore},
		{"TouchCreateDelete", testTouchCreateDelete},
		{"DuplicateInRequest", testDuplicateInRequest},
		{"InvalidRelationship", testInvalidRelationship},
		{"FailedWriteAppliesNothing", testFailedWriteAppliesNothing},
		{"EmptyWrite", testEmptyWrite},
		{"PinnedReads", testPinnedReads},
		{"RecreateAfterDelete", testRecreateAfterDelete},
		{"Filters", testFilters},
		{"InvalidFilters", testInvalidFilters},
		{"Paging", testPaging},
		{"LargeQuery", testLargeQuery},
		{"KeyOrder", testKeyOrder},
		{"Conditions", testConditions},
		{"KeepOneOwner", testKeepOneOwner},
		{"OwnerRace", testOwnerRace},
		{"Delete", testDelete},
		{"SubjectEndsUpWithNothing", testSubjectEndsUpWithNothing},
		{"Schema", testSchema},
		{"Watch", testWatch},
		{"WatchExpired", testWatchExpired},
		{"CompactionRace", testCompactionRace},
		{"RevisionOrder", testRevisionOrder},
		{"Canceled", testCanceled},
		{"Closed", testClosed},
		{"ID", testID},
		{"SharedOwnerRace", testSharedOwnerRace},
		{"SharedRevisionOrder", testSharedRevisionOrder},
		{"SharedWatch", testSharedWatch},
		{"Durable", testDurable},
		{"Expiration", testExpiration},
		{"Sweep", testSweep},
		{"Caveats", testCaveats},
		{"QueryEach", testQueryEach},
		{"QueryEachLarge", testQueryEachLarge},
		{"QueryEachWave", testQueryEachWave},
		{"QueryEachWalk", testQueryEachWalk},
		{"QueryEachBulk", testQueryEachBulk},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) { tc.fn(t, b) })
	}
}

func open(t *testing.T, b Backend) datastore.Datastore {
	t.Helper()
	ds := b.Open(t)
	t.Cleanup(func() { _ = ds.Close() })
	return ds
}

func rel(s string) tuple.Relationship { return tuple.MustParse(s) }

func touch(rels ...string) []datastore.Update  { return ups(datastore.Touch, rels) }
func create(rels ...string) []datastore.Update { return ups(datastore.Create, rels) }
func del(rels ...string) []datastore.Update    { return ups(datastore.Delete, rels) }

func ups(op datastore.Op, rels []string) []datastore.Update {
	out := make([]datastore.Update, len(rels))
	for i, r := range rels {
		out[i] = datastore.Update{Op: op, Rel: rel(r)}
	}
	return out
}

func write(t *testing.T, ds datastore.Datastore, updates ...[]datastore.Update) datastore.Revision {
	t.Helper()
	rev, err := ds.Write(context.Background(), datastore.WriteRequest{Updates: slices.Concat(updates...)})
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	return rev
}

func head(t *testing.T, ds datastore.Datastore) datastore.Revision {
	t.Helper()
	h, err := ds.Head(context.Background())
	if err != nil {
		t.Fatalf("head: %v", err)
	}
	return h
}

func query(r datastore.Reader, f datastore.Filter, p datastore.Page) ([]string, error) {
	var out []string
	for rel, err := range r.Query(context.Background(), f, p) {
		if err != nil {
			return out, err
		}
		out = append(out, rel.String())
	}
	return out, nil
}

func keys(t *testing.T, r datastore.Reader, f datastore.Filter) []string {
	t.Helper()
	out, err := query(r, f, datastore.Page{})
	if err != nil {
		t.Fatalf("query %v: %v", f, err)
	}
	return out
}

func all(t *testing.T, ds datastore.Datastore) []string {
	t.Helper()
	return keys(t, ds.At(head(t, ds)), datastore.Filter{All: true})
}

func sorted(s ...string) []string {
	s = slices.Clone(s)
	slices.Sort(s)
	return s
}

func wantKeys(t *testing.T, got []string, want ...string) {
	t.Helper()
	want = sorted(want...)
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got  %v\nwant %v", got, want)
	}
}

func wantErr(t *testing.T, err, target error) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Fatalf("got error %v, want %v", err, target)
	}
}

func testEmptyStore(t *testing.T, b Backend) {
	ds := open(t, b)
	if h := head(t, ds); h != 0 {
		t.Fatalf("head of an empty store is %d", h)
	}
	wantKeys(t, keys(t, ds.At(0), datastore.Filter{All: true}))
	s, err := ds.At(0).Schema(context.Background())
	if err != nil || s.Revision != 0 || s.Text != "" {
		t.Fatalf("schema of an empty store: %+v, %v", s, err)
	}
	_, err = query(ds.At(1), datastore.Filter{All: true}, datastore.Page{})
	wantErr(t, err, datastore.ErrRevisionUnavailable)
}

func testTouchCreateDelete(t *testing.T, b Backend) {
	ds := open(t, b)
	ctx := context.Background()
	a, bb, c := "doc:1#viewer@user:a", "doc:1#viewer@user:b", "doc:1#viewer@user:c"
	r1 := write(t, ds, touch(a))
	if r1 == 0 {
		t.Fatal("write returned revision 0")
	}
	if r := write(t, ds, touch(a)); r != r1 {
		t.Fatalf("touching an existing relationship moved the revision from %d to %d", r1, r)
	}
	_, err := ds.Write(ctx, datastore.WriteRequest{Updates: create(a)})
	wantErr(t, err, datastore.ErrAlreadyExists)
	if !strings.Contains(err.Error(), a) {
		t.Fatalf("error %q doesn't name the relationship", err)
	}
	if h := head(t, ds); h != r1 {
		t.Fatalf("failed create moved head to %d", h)
	}
	r2 := write(t, ds, create(bb))
	if r2 <= r1 {
		t.Fatalf("revision %d after %d", r2, r1)
	}
	if r := write(t, ds, del(c)); r != r2 {
		t.Fatalf("deleting a missing relationship moved the revision to %d", r)
	}
	r3 := write(t, ds, del(a))
	if r3 <= r2 {
		t.Fatalf("revision %d after %d", r3, r2)
	}
	wantKeys(t, all(t, ds), bb)
}

func testDuplicateInRequest(t *testing.T, b Backend) {
	ds := open(t, b)
	a := "doc:1#viewer@user:a"
	for _, req := range [][]datastore.Update{
		slices.Concat(touch(a), touch(a)),
		slices.Concat(touch(a), del(a)),
		slices.Concat(create(a), touch("doc:1#viewer@user:b"), del(a)),
	} {
		_, err := ds.Write(context.Background(), datastore.WriteRequest{Updates: req})
		wantErr(t, err, datastore.ErrInvalid)
	}
	wantKeys(t, all(t, ds))
}

func testInvalidRelationship(t *testing.T, b Backend) {
	ds := open(t, b)
	bad := []tuple.Relationship{
		{Resource: tuple.Object{Type: "doc", ID: "a b"}, Relation: "viewer", Subject: tuple.Subject{Type: "user", ID: "x"}},
		{Resource: tuple.Object{Type: "doc", ID: "*"}, Relation: "viewer", Subject: tuple.Subject{Type: "user", ID: "x"}},
		{Resource: tuple.Object{Type: "Doc", ID: "1"}, Relation: "viewer", Subject: tuple.Subject{Type: "user", ID: "x"}},
		{Resource: tuple.Object{Type: "doc", ID: "1"}, Relation: "", Subject: tuple.Subject{Type: "user", ID: "x"}},
		{Resource: tuple.Object{Type: "doc", ID: "1"}, Relation: "viewer", Subject: tuple.Subject{Type: "user", ID: "*", Relation: "member"}},
		{Resource: tuple.Object{Type: "doc", ID: "1"}, Relation: "viewer", Subject: tuple.Subject{Type: "user", ID: "a#b"}},
	}
	for _, r := range bad {
		_, err := ds.Write(context.Background(), datastore.WriteRequest{Updates: []datastore.Update{{Op: datastore.Touch, Rel: r}}})
		wantErr(t, err, datastore.ErrInvalid)
	}
	_, err := ds.Write(context.Background(), datastore.WriteRequest{Updates: []datastore.Update{{Op: datastore.Op(9), Rel: rel("doc:1#viewer@user:a")}}})
	wantErr(t, err, datastore.ErrInvalid)
	wantKeys(t, all(t, ds))
}

func testFailedWriteAppliesNothing(t *testing.T, b Backend) {
	ds := open(t, b)
	ctx := context.Background()
	existing := "doc:1#viewer@user:a"
	r1 := write(t, ds, touch(existing, "doc:2#viewer@user:a"))
	_, err := ds.Write(ctx, datastore.WriteRequest{Updates: slices.Concat(
		touch("doc:3#viewer@user:x"),
		del("doc:2#viewer@user:a"),
		create(existing),
	)})
	wantErr(t, err, datastore.ErrAlreadyExists)
	if h := head(t, ds); h != r1 {
		t.Fatalf("failed write moved head to %d", h)
	}
	wantKeys(t, all(t, ds), existing, "doc:2#viewer@user:a")

	_, err = ds.Write(ctx, datastore.WriteRequest{
		Updates:        slices.Concat(touch("doc:3#viewer@user:x"), del(existing)),
		Postconditions: []datastore.Precondition{{Filter: datastore.Filter{ResourceType: "doc", ResourceID: "1"}, Must: datastore.Match}},
	})
	wantErr(t, err, datastore.ErrPrecondition)
	wantKeys(t, all(t, ds), existing, "doc:2#viewer@user:a")
	assertNoChangesAfter(t, ds, r1)
}

// assertNoChangesAfter checks that Watch reports nothing after rev.
func assertNoChangesAfter(t *testing.T, ds datastore.Datastore, rev datastore.Revision) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	for c, err := range ds.Watch(ctx, rev) {
		if err != nil {
			wantErr(t, err, context.DeadlineExceeded)
			return
		}
		t.Fatalf("unexpected change %+v", c)
	}
	t.Fatal("watch ended without an error")
}

func testEmptyWrite(t *testing.T, b Backend) {
	ds := open(t, b)
	ctx := context.Background()
	r1 := write(t, ds, touch("doc:1#viewer@user:a"))
	r, err := ds.Write(ctx, datastore.WriteRequest{})
	if err != nil || r != r1 {
		t.Fatalf("empty write: %d, %v; want %d", r, err, r1)
	}
	_, err = ds.Write(ctx, datastore.WriteRequest{Preconditions: []datastore.Precondition{
		{Filter: datastore.Filter{ResourceType: "doc", ResourceID: "2"}, Must: datastore.Match},
	}})
	wantErr(t, err, datastore.ErrPrecondition)
	if h := head(t, ds); h != r1 {
		t.Fatalf("head moved to %d", h)
	}
}

func testPinnedReads(t *testing.T, b Backend) {
	ds := open(t, b)
	a, bb := "doc:1#viewer@user:a", "doc:1#viewer@user:b"
	r1 := write(t, ds, touch(a))
	r2 := write(t, ds, del(a), touch(bb))
	f := datastore.Filter{ResourceType: "doc"}
	wantKeys(t, keys(t, ds.At(0), f))
	wantKeys(t, keys(t, ds.At(r1), f), a)
	wantKeys(t, keys(t, ds.At(r2), f), bb)
	_, err := query(ds.At(r2+1), f, datastore.Page{})
	wantErr(t, err, datastore.ErrRevisionUnavailable)
	_, err = ds.At(r2 + 1).Schema(context.Background())
	wantErr(t, err, datastore.ErrRevisionUnavailable)
	r3 := write(t, ds, touch(a))
	wantKeys(t, keys(t, ds.At(r1), f), a)
	wantKeys(t, keys(t, ds.At(r2), f), bb)
	wantKeys(t, keys(t, ds.At(r3), f), a, bb)
}

func testRecreateAfterDelete(t *testing.T, b Backend) {
	ds := open(t, b)
	a := "doc:1#viewer@user:a"
	r1 := write(t, ds, create(a))
	r2 := write(t, ds, del(a))
	r3 := write(t, ds, create(a))
	f := datastore.Filter{Subject: &datastore.SubjectFilter{Type: "user", ID: "a"}}
	wantKeys(t, keys(t, ds.At(r1), f), a)
	wantKeys(t, keys(t, ds.At(r2), f))
	wantKeys(t, keys(t, ds.At(r3), f), a)
}

var filterData = []string{
	"doc:1#viewer@user:alice",
	"doc:1#viewer@user:*",
	"doc:1#viewer@team:eng#member",
	"doc:1#viewer@team:eng",
	"doc:1#editor@user:alice",
	"doc:1#parent@folder:f1",
	"doc:2#viewer@user:bob",
	"doc:2#viewer@service:alice",
	"doc:a@example.org#viewer@user:alice@example.com",
	"doc:urn:x#viewer@user:u:1#rel",
	"folder:f1#viewer@user:alice",
	"folder:f1#viewer@team:eng#admin",
	"acme/doc:1#viewer@acme/user:alice",
}

func testFilters(t *testing.T, b Backend) {
	ds := open(t, b)
	write(t, ds, touch(filterData...))
	r := ds.At(head(t, ds))
	sub := func(typ, id string, rel *string) *datastore.SubjectFilter {
		return &datastore.SubjectFilter{Type: typ, ID: id, Relation: rel}
	}
	none := new("")
	cases := []struct {
		f    datastore.Filter
		want []string
	}{
		{datastore.Filter{All: true}, filterData},
		{datastore.Filter{ResourceType: "doc"}, filterData[:10]},
		{datastore.Filter{ResourceType: "doc", ResourceID: "1"}, filterData[:6]},
		{datastore.Filter{ResourceType: "doc", ResourceID: "1", Relation: "viewer"}, filterData[:4]},
		{datastore.Filter{ResourceType: "doc", Relation: "viewer"}, []string{filterData[0], filterData[1], filterData[2], filterData[3], filterData[6], filterData[7], filterData[8], filterData[9]}},
		{datastore.Filter{ResourceType: "doc", ResourceID: "1", Relation: "viewer", Subject: sub("user", "", nil)}, filterData[:2]},
		{datastore.Filter{ResourceType: "doc", ResourceID: "1", Relation: "viewer", Subject: sub("user", "alice", none)}, filterData[:1]},
		{datastore.Filter{ResourceType: "doc", ResourceID: "1", Relation: "viewer", Subject: sub("user", "*", none)}, filterData[1:2]},
		{datastore.Filter{ResourceType: "doc", ResourceID: "1", Relation: "viewer", Subject: sub("user", "*", nil)}, filterData[1:2]},
		{datastore.Filter{ResourceType: "doc", ResourceID: "1", Relation: "viewer", Subject: sub("team", "eng", new("member"))}, filterData[2:3]},
		{datastore.Filter{ResourceType: "doc", ResourceID: "1", Relation: "viewer", Subject: sub("team", "", new("member"))}, filterData[2:3]},
		{datastore.Filter{ResourceType: "doc", ResourceID: "1", Relation: "viewer", Subject: sub("team", "eng", none)}, filterData[3:4]},
		{datastore.Filter{ResourceType: "doc", ResourceID: "1", Relation: "viewer", Subject: sub("team", "eng", nil)}, filterData[2:4]},
		{datastore.Filter{ResourceType: "doc", ResourceID: "1", Relation: "viewer", Subject: &datastore.SubjectFilter{Type: "user", NonWildcard: true}}, filterData[:1]},
		{datastore.Filter{ResourceType: "doc", ResourceID: "1", Relation: "viewer", Subject: &datastore.SubjectFilter{Type: "user", Relation: none, NonWildcard: true}}, filterData[:1]},
		{datastore.Filter{Subject: sub("user", "alice", nil)}, []string{filterData[0], filterData[4], filterData[10]}},
		{datastore.Filter{Subject: sub("user", "alice", nil), ResourceType: "folder"}, filterData[10:11]},
		{datastore.Filter{Subject: sub("service", "alice", nil)}, filterData[7:8]},
		{datastore.Filter{Subject: sub("user", "", nil)}, []string{filterData[0], filterData[1], filterData[4], filterData[6], filterData[8], filterData[9], filterData[10]}},
		{datastore.Filter{Subject: sub("user", "*", nil)}, filterData[1:2]},
		{datastore.Filter{Subject: sub("team", "", new("admin"))}, filterData[11:12]},
		{datastore.Filter{Subject: sub("user", "u:1", new("rel"))}, filterData[9:10]},
		{datastore.Filter{ResourceType: "doc", ResourceID: "a@example.org"}, filterData[8:9]},
		{datastore.Filter{ResourceType: "doc", ResourceID: "urn:x", Relation: "viewer", Subject: sub("user", "u:1", new("rel"))}, filterData[9:10]},
		{datastore.Filter{ResourceType: "acme/doc"}, filterData[12:13]},
		{datastore.Filter{ResourceType: "nothing"}, nil},
		{datastore.Filter{ResourceType: "doc", ResourceID: "9", Relation: "viewer", Subject: sub("user", "x", none)}, nil},
	}
	for _, c := range cases {
		got := keys(t, r, c.f)
		want := sorted(c.want...)
		if !slices.Equal(got, want) && (len(got) > 0 || len(want) > 0) {
			t.Errorf("filter %v\n got  %v\n want %v", c.f, got, want)
		}
	}
}

func testInvalidFilters(t *testing.T, b Backend) {
	ds := open(t, b)
	write(t, ds, touch("doc:1#viewer@user:a"))
	r := ds.At(head(t, ds))
	bad := []datastore.Filter{
		{},
		{All: true, ResourceType: "doc"},
		{ResourceID: "1"},
		{ResourceType: "Doc"},
		{ResourceType: "doc", ResourceID: "a b"},
		{ResourceType: "doc", Relation: "View"},
		{Subject: &datastore.SubjectFilter{}},
		{Subject: &datastore.SubjectFilter{Type: "user", ID: "*", NonWildcard: true}},
		{Subject: &datastore.SubjectFilter{Type: "user", ID: "*", Relation: new("member")}},
		{Subject: &datastore.SubjectFilter{Type: "user", Relation: new("Bad")}},
	}
	for _, f := range bad {
		_, err := query(r, f, datastore.Page{})
		if !errors.Is(err, datastore.ErrInvalid) {
			t.Errorf("filter %+v: got %v, want ErrInvalid", f, err)
		}
		_, err = ds.Delete(context.Background(), datastore.DeleteRequest{Filter: f})
		if !errors.Is(err, datastore.ErrInvalid) {
			t.Errorf("delete %+v: got %v, want ErrInvalid", f, err)
		}
		_, err = ds.Write(context.Background(), datastore.WriteRequest{Preconditions: []datastore.Precondition{{Filter: f}}})
		if !errors.Is(err, datastore.ErrInvalid) {
			t.Errorf("precondition %+v: got %v, want ErrInvalid", f, err)
		}
	}
	_, err := ds.Delete(context.Background(), datastore.DeleteRequest{Filter: datastore.Filter{All: true}})
	wantErr(t, err, datastore.ErrInvalid)
	_, err = query(r, datastore.Filter{All: true}, datastore.Page{Limit: -1})
	wantErr(t, err, datastore.ErrInvalid)
	wantKeys(t, all(t, ds), "doc:1#viewer@user:a")
}

func testPaging(t *testing.T, b Backend) {
	ds := open(t, b)
	var rels []string
	for i := range 25 {
		rels = append(rels, fmt.Sprintf("doc:%02d#viewer@user:u%d", i, i%3))
	}
	write(t, ds, touch(rels...))
	r := ds.At(head(t, ds))
	f := datastore.Filter{ResourceType: "doc"}
	var got []string
	after := ""
	for pages := 0; ; pages++ {
		page, err := query(r, f, datastore.Page{After: after, Limit: 7})
		if err != nil {
			t.Fatal(err)
		}
		if len(page) > 7 {
			t.Fatalf("page of %d with limit 7", len(page))
		}
		if pages > 4 {
			t.Fatalf("paging doesn't advance: page %d starts with %v", pages, page[0])
		}
		if len(page) == 0 {
			if pages != 4 {
				t.Fatalf("%d pages, want 4", pages)
			}
			break
		}
		got = append(got, page...)
		after = page[len(page)-1]
	}
	wantKeys(t, got, rels...)
	page, err := query(r, datastore.Filter{Subject: &datastore.SubjectFilter{Type: "user", ID: "u1"}}, datastore.Page{After: "doc:04", Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	wantKeys(t, page, "doc:04#viewer@user:u1", "doc:07#viewer@user:u1")
}

// Reads bigger than a backend's internal batch return every row once, in
// key order, with and without a limit.
func testLargeQuery(t *testing.T, b Backend) {
	ds := open(t, b)
	var all []string
	var ups []datastore.Update
	for i := range 2500 {
		k := fmt.Sprintf("doc:%05d#viewer@user:u", i)
		all = append(all, k)
		ups = append(ups, datastore.Update{Op: datastore.Touch, Rel: rel(k)})
		if len(ups) == 1000 || i == 2499 {
			write(t, ds, ups)
			ups = nil
		}
	}
	r := ds.At(head(t, ds))
	f := datastore.Filter{ResourceType: "doc"}
	for _, c := range []struct {
		page datastore.Page
		want []string
	}{
		{datastore.Page{}, all},
		{datastore.Page{Limit: 1234}, all[:1234]},
		{datastore.Page{Limit: 1000}, all[:1000]},
		{datastore.Page{After: all[499], Limit: 1700}, all[500:2200]},
		{datastore.Page{After: all[1999]}, all[2000:]},
	} {
		got, err := query(r, f, c.page)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, c.want) {
			t.Fatalf("page %+v: %d rows, want %d", c.page, len(got), len(c.want))
		}
	}
}

// Key order is byte order, whatever the database's collation, and paging
// with After follows it.
func testKeyOrder(t *testing.T, b Backend) {
	ds := open(t, b)
	ids := []string{"A", "a", "B", "b", "_", "-", "~", "%", ".", "a.b", "a:b", "a@b", "a|b", "a=b", "a+b", "a-b", "a_b", "Z9", "z0", "0", "9a", "a/b", "a~b"}
	var want []string
	var ups []datastore.Update
	for _, id := range ids {
		k := "doc:" + id + "#viewer@user:u"
		want = append(want, k)
		ups = append(ups, datastore.Update{Op: datastore.Touch, Rel: rel(k)})
	}
	write(t, ds, ups)
	slices.Sort(want)
	r := ds.At(head(t, ds))
	f := datastore.Filter{ResourceType: "doc"}
	wantKeys(t, keys(t, r, f), want...)
	var paged []string
	after := ""
	for range len(want) + 1 {
		page, err := query(r, f, datastore.Page{After: after, Limit: 4})
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		paged = append(paged, page...)
		after = page[len(page)-1]
	}
	if !slices.Equal(paged, want) {
		t.Fatalf("paged in the wrong order:\n got  %v\n want %v", paged, want)
	}
}

func testConditions(t *testing.T, b Backend) {
	ds := open(t, b)
	ctx := context.Background()
	write(t, ds, touch("doc:1#owner@user:a"))
	doc1 := datastore.Filter{ResourceType: "doc", ResourceID: "1"}
	doc2 := datastore.Filter{ResourceType: "doc", ResourceID: "2"}
	cases := []struct {
		pre, post []datastore.Precondition
		fail      bool
		post0     bool
	}{
		{pre: []datastore.Precondition{{Filter: doc1, Must: datastore.Match}}},
		{pre: []datastore.Precondition{{Filter: doc2, Must: datastore.NoMatch}}},
		{pre: []datastore.Precondition{{Filter: doc2, Must: datastore.Match}}, fail: true},
		{pre: []datastore.Precondition{{Filter: doc1, Must: datastore.NoMatch}}, fail: true},
		// After the write, doc:2 exists.
		{post: []datastore.Precondition{{Filter: doc2, Must: datastore.Match}}},
		{post: []datastore.Precondition{{Filter: doc2, Must: datastore.NoMatch}}, fail: true, post0: true},
		{pre: []datastore.Precondition{{Filter: doc2, Must: datastore.NoMatch}}, post: []datastore.Precondition{{Filter: doc2, Must: datastore.Match}}},
	}
	for i, c := range cases {
		h := head(t, ds)
		_, err := ds.Write(ctx, datastore.WriteRequest{
			Updates:        touch(fmt.Sprintf("doc:2#viewer@user:case%d", i)),
			Preconditions:  c.pre,
			Postconditions: c.post,
		})
		if !c.fail {
			if err != nil {
				t.Fatalf("case %d: %v", i, err)
			}
			_ = write(t, ds, del(fmt.Sprintf("doc:2#viewer@user:case%d", i)))
			continue
		}
		wantErr(t, err, datastore.ErrPrecondition)
		var ce *datastore.ConditionError
		if !errors.As(err, &ce) || ce.Post != c.post0 || ce.Index != 0 {
			t.Fatalf("case %d: %v is not the expected *ConditionError", i, err)
		}
		if head(t, ds) != h {
			t.Fatalf("case %d: failed write moved head", i)
		}
	}
	wantKeys(t, all(t, ds), "doc:1#owner@user:a")
}

func ownerFilter(account string) datastore.Filter {
	return datastore.Filter{ResourceType: "account", ResourceID: account, Relation: "owner"}
}

func testKeepOneOwner(t *testing.T, b Backend) {
	ds := open(t, b)
	ctx := context.Background()
	write(t, ds, touch("account:1#owner@user:alice", "account:1#owner@user:bob"))
	keep := []datastore.Precondition{{Filter: ownerFilter("1"), Must: datastore.Match}}
	if _, err := ds.Write(ctx, datastore.WriteRequest{Updates: del("account:1#owner@user:alice"), Postconditions: keep}); err != nil {
		t.Fatal(err)
	}
	_, err := ds.Write(ctx, datastore.WriteRequest{Updates: del("account:1#owner@user:bob"), Postconditions: keep})
	wantErr(t, err, datastore.ErrPrecondition)
	// Handing over in one write keeps an owner throughout.
	if _, err := ds.Write(ctx, datastore.WriteRequest{Updates: slices.Concat(del("account:1#owner@user:bob"), touch("account:1#owner@user:carol")), Postconditions: keep}); err != nil {
		t.Fatal(err)
	}
	wantKeys(t, all(t, ds), "account:1#owner@user:carol")
}

// testOwnerRace runs many concurrent removals of different owners, each
// requiring an owner to remain. Exactly one owner must always remain.
func testOwnerRace(t *testing.T, b Backend) {
	ds := open(t, b)
	ctx := context.Background()
	const owners, rounds = 6, 40
	for round := range rounds {
		account := fmt.Sprintf("r%d", round)
		var all []string
		for i := range owners {
			all = append(all, fmt.Sprintf("account:%s#owner@user:u%d", account, i))
		}
		write(t, ds, touch(all...))
		keep := []datastore.Precondition{{Filter: ownerFilter(account), Must: datastore.Match}}
		var wg sync.WaitGroup
		errs := make([]error, owners)
		for i := range owners {
			wg.Go(func() {
				_, errs[i] = ds.Write(ctx, datastore.WriteRequest{Updates: del(all[i]), Postconditions: keep})
			})
		}
		wg.Wait()
		failed := 0
		for _, err := range errs {
			if err != nil {
				wantErr(t, err, datastore.ErrPrecondition)
				failed++
			}
		}
		left := keys(t, ds.At(head(t, ds)), ownerFilter(account))
		if failed != 1 || len(left) != 1 {
			t.Fatalf("round %d: %d writes failed and %d owners remain; want exactly 1 and 1", round, failed, len(left))
		}
	}
}

func testDelete(t *testing.T, b Backend) {
	ds := open(t, b)
	ctx := context.Background()
	rels := []string{"doc:1#viewer@user:a", "doc:2#viewer@user:a", "doc:3#viewer@user:a", "doc:3#owner@user:b", "folder:1#viewer@user:a"}
	r1 := write(t, ds, touch(rels...))
	docs := datastore.Filter{ResourceType: "doc", Relation: "viewer"}

	_, err := ds.Delete(ctx, datastore.DeleteRequest{Filter: docs, Limit: 2})
	wantErr(t, err, datastore.ErrTooMany)
	wantKeys(t, all(t, ds), rels...)

	_, err = ds.Delete(ctx, datastore.DeleteRequest{Filter: docs, Limit: 2, DryRun: true})
	wantErr(t, err, datastore.ErrTooMany)
	res, err := ds.Delete(ctx, datastore.DeleteRequest{Filter: docs, Limit: 2, AllowPartial: true, DryRun: true})
	if err != nil || res.Count != 2 || !res.More || res.Revision != r1 {
		t.Fatalf("dry run: %+v, %v", res, err)
	}
	res, err = ds.Delete(ctx, datastore.DeleteRequest{Filter: docs, DryRun: true})
	if err != nil || res.Count != 3 || res.More || res.Revision != r1 {
		t.Fatalf("dry run: %+v, %v", res, err)
	}
	wantKeys(t, all(t, ds), rels...)

	res, err = ds.Delete(ctx, datastore.DeleteRequest{Filter: docs, Limit: 2, AllowPartial: true})
	if err != nil || res.Count != 2 || !res.More || res.Revision <= r1 {
		t.Fatalf("partial delete: %+v, %v", res, err)
	}
	wantKeys(t, all(t, ds), rels[2], rels[3], rels[4])
	wantKeys(t, keys(t, ds.At(r1), datastore.Filter{All: true}), rels...)

	h := head(t, ds)
	res, err = ds.Delete(ctx, datastore.DeleteRequest{Filter: datastore.Filter{ResourceType: "nothing"}})
	if err != nil || res.Count != 0 || res.Revision != h {
		t.Fatalf("delete of nothing: %+v, %v", res, err)
	}

	// Remove all of a's grants under doc:3, but only if an owner stays.
	keep := []datastore.Precondition{{Filter: datastore.Filter{ResourceType: "doc", ResourceID: "3", Relation: "owner"}, Must: datastore.Match}}
	res, err = ds.Delete(ctx, datastore.DeleteRequest{
		Filter:         datastore.Filter{ResourceType: "doc", ResourceID: "3", Subject: &datastore.SubjectFilter{Type: "user", ID: "a"}},
		Preconditions:  []datastore.Precondition{{Filter: datastore.Filter{ResourceType: "folder"}, Must: datastore.Match}},
		Postconditions: keep,
	})
	if err != nil || res.Count != 1 {
		t.Fatalf("delete with conditions: %+v, %v", res, err)
	}
	_, err = ds.Delete(ctx, datastore.DeleteRequest{Filter: datastore.Filter{ResourceType: "doc", ResourceID: "3"}, Postconditions: keep})
	wantErr(t, err, datastore.ErrPrecondition)
	_, err = ds.Delete(ctx, datastore.DeleteRequest{Filter: datastore.Filter{ResourceType: "doc"}, Preconditions: []datastore.Precondition{{Filter: datastore.Filter{ResourceType: "folder"}, Must: datastore.NoMatch}}})
	wantErr(t, err, datastore.ErrPrecondition)
	_, err = ds.Delete(ctx, datastore.DeleteRequest{Filter: docs, Limit: -1})
	wantErr(t, err, datastore.ErrInvalid)
	wantKeys(t, all(t, ds), rels[3], rels[4])
}

func testSubjectEndsUpWithNothing(t *testing.T, b Backend) {
	ds := open(t, b)
	ctx := context.Background()
	alice := datastore.Filter{Subject: &datastore.SubjectFilter{Type: "user", ID: "alice"}}
	write(t, ds, touch("doc:1#viewer@user:alice", "doc:2#editor@user:alice", "doc:2#editor@user:bob"))
	res, err := ds.Delete(ctx, datastore.DeleteRequest{Filter: alice})
	if err != nil || res.Count != 2 {
		t.Fatalf("delete: %+v, %v", res, err)
	}
	h := head(t, ds)
	res, err = ds.Delete(ctx, datastore.DeleteRequest{Filter: alice})
	if err != nil || res.Count != 0 || res.Revision != h {
		t.Fatalf("second delete: %+v, %v", res, err)
	}
	if r := write(t, ds, del("doc:1#viewer@user:alice", "doc:2#editor@user:alice")); r != h {
		t.Fatalf("deleting what is gone moved the revision to %d", r)
	}
	wantKeys(t, keys(t, ds.At(h), alice))
	wantKeys(t, all(t, ds), "doc:2#editor@user:bob")
}

func testSchema(t *testing.T, b Backend) {
	ds := open(t, b)
	ctx := context.Background()
	r1, err := ds.WriteSchema(ctx, datastore.SchemaWrite{Text: "definition user {}"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = ds.WriteSchema(ctx, datastore.SchemaWrite{Text: "definition other {}"})
	wantErr(t, err, datastore.ErrSchemaChanged)
	wr := write(t, ds, touch("doc:1#viewer@user:a"))
	_, err = ds.WriteSchema(ctx, datastore.SchemaWrite{Text: "definition b {}", IfSchema: r1, Preconditions: []datastore.Precondition{
		{Filter: datastore.Filter{ResourceType: "doc"}, Must: datastore.NoMatch},
	}})
	wantErr(t, err, datastore.ErrPrecondition)
	// IfHead: refused once anything was written after it, a relationship
	// included, and taken at the head itself.
	_, err = ds.WriteSchema(ctx, datastore.SchemaWrite{Text: "definition b {}", IfSchema: r1, IfHead: r1})
	wantErr(t, err, datastore.ErrHeadMoved)
	r2, err := ds.WriteSchema(ctx, datastore.SchemaWrite{Text: "definition doc {}", IfSchema: r1, IfHead: wr})
	if err != nil {
		t.Fatal(err)
	}
	if r1 >= wr || wr >= r2 {
		t.Fatalf("revisions %d %d %d out of order", r1, wr, r2)
	}
	for _, c := range []struct {
		at   datastore.Revision
		text string
		rev  datastore.Revision
	}{{0, "", 0}, {r1, "definition user {}", r1}, {wr, "definition user {}", r1}, {r2, "definition doc {}", r2}} {
		s, err := ds.At(c.at).Schema(ctx)
		if err != nil || s.Text != c.text || s.Revision != c.rev {
			t.Fatalf("schema at %d: %+v, %v; want %q at %d", c.at, s, err, c.text, c.rev)
		}
	}
	_, err = ds.Write(ctx, datastore.WriteRequest{Updates: touch("doc:2#viewer@user:a"), IfSchema: r1})
	wantErr(t, err, datastore.ErrSchemaChanged)
	if _, err := ds.Write(ctx, datastore.WriteRequest{Updates: touch("doc:2#viewer@user:a"), IfSchema: r2}); err != nil {
		t.Fatal(err)
	}
}

func testWatch(t *testing.T, b Backend) {
	ds := open(t, b)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r1 := write(t, ds, touch("doc:1#viewer@user:b", "doc:1#viewer@user:a"))
	r2 := write(t, ds, del("doc:1#viewer@user:a"), touch("doc:1#viewer@user:a2"), touch("doc:1#viewer@user:b"))
	r3, err := ds.WriteSchema(ctx, datastore.SchemaWrite{Text: "definition doc {}"})
	if err != nil {
		t.Fatal(err)
	}
	type seen struct {
		rev              datastore.Revision
		created, deleted []string
		schema           string
	}
	toSeen := func(c datastore.Change) seen {
		s := seen{rev: c.Revision}
		for _, r := range c.Created {
			s.created = append(s.created, r.String())
		}
		for _, r := range c.Deleted {
			s.deleted = append(s.deleted, r.String())
		}
		if c.Schema != nil {
			s.schema = *c.Schema
		}
		return s
	}
	want := []seen{
		{r1, []string{"doc:1#viewer@user:a", "doc:1#viewer@user:b"}, nil, ""},
		{r2, []string{"doc:1#viewer@user:a2"}, []string{"doc:1#viewer@user:a"}, ""},
		{r3, nil, nil, "definition doc {}"},
		{0, []string{"doc:9#viewer@user:late"}, nil, ""},
	}
	started := make(chan struct{})
	go func() {
		<-started
		time.Sleep(20 * time.Millisecond)
		_, _ = ds.Write(context.Background(), datastore.WriteRequest{Updates: touch("doc:9#viewer@user:late")})
	}()
	var got []seen
	for c, err := range ds.Watch(ctx, 0) {
		if err != nil {
			t.Fatalf("watch: %v after %d changes", err, len(got))
		}
		got = append(got, toSeen(c))
		if len(got) == 3 {
			close(started)
		}
		if len(got) == len(want) {
			break
		}
	}
	want[3].rev = got[3].rev
	if got[3].rev <= r3 {
		t.Fatalf("late change at revision %d, after %d", got[3].rev, r3)
	}
	for i := range want {
		if fmt.Sprint(got[i]) != fmt.Sprint(want[i]) {
			t.Fatalf("change %d: got %+v, want %+v", i, got[i], want[i])
		}
	}

	// From the middle.
	for c, err := range ds.Watch(ctx, r2) {
		if err != nil || c.Revision != r3 {
			t.Fatalf("watch from %d: %+v, %v", r2, c, err)
		}
		break
	}
	// From the future.
	h := head(t, ds)
	for _, err := range ds.Watch(ctx, h+1) {
		wantErr(t, err, datastore.ErrRevisionUnavailable)
		break
	}
	// Cancel ends a waiting watch with the context's error.
	short, stop := context.WithCancel(ctx)
	go func() { time.Sleep(20 * time.Millisecond); stop() }()
	for c, err := range ds.Watch(short, h) {
		if err == nil {
			t.Fatalf("unexpected change %+v", c)
		}
		wantErr(t, err, context.Canceled)
	}
}

func testWatchExpired(t *testing.T, b Backend) {
	if b.Expire == nil {
		t.Skip("backend has no Expire hook")
	}
	ds := open(t, b)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	write(t, ds, touch("doc:1#viewer@user:a"))
	write(t, ds, touch("doc:2#viewer@user:a"))
	r3 := write(t, ds, del("doc:1#viewer@user:a"))
	b.Expire(t, ds)
	for _, err := range ds.Watch(ctx, 0) {
		wantErr(t, err, datastore.ErrRevisionUnavailable)
		break
	}
	_, err := query(ds.At(1), datastore.Filter{All: true}, datastore.Page{})
	wantErr(t, err, datastore.ErrRevisionUnavailable)
	// After expiry the head is the oldest readable revision.
	_, err = query(ds.At(r3-1), datastore.Filter{All: true}, datastore.Page{})
	wantErr(t, err, datastore.ErrRevisionUnavailable)
	_, err = ds.At(r3 - 1).Schema(ctx)
	wantErr(t, err, datastore.ErrRevisionUnavailable)
	for _, err := range ds.Watch(ctx, r3-1) {
		wantErr(t, err, datastore.ErrRevisionUnavailable)
		break
	}
	wantKeys(t, keys(t, ds.At(r3), datastore.Filter{All: true}), "doc:2#viewer@user:a")
	r4 := write(t, ds, touch("doc:3#viewer@user:a"))
	for c, err := range ds.Watch(ctx, r3) {
		if err != nil || c.Revision != r4 {
			t.Fatalf("watch from the oldest revision: %+v, %v", c, err)
		}
		break
	}
}

// testCompactionRace reads a revision while compaction removes it. Every
// read must return the full answer or fail with ErrRevisionUnavailable: a read
// that saw some of its rows deleted and still counted as in range would
// return a subset.
func testCompactionRace(t *testing.T, b Backend) {
	if b.Expire == nil {
		t.Skip("backend has no Expire hook")
	}
	ds := open(t, b)
	// Enough rows per round that deleting them takes a while, so reads land
	// inside a compaction, not just before or after one.
	const rounds, readers, per = 30, 4, 300
	var reads, unavailable atomic.Int64
	for round := range rounds {
		var ks []string
		for i := range per {
			ks = append(ks, fmt.Sprintf("doc:r%02d-%03d#viewer@user:u", round, i))
		}
		old := write(t, ds, touch(ks...))
		write(t, ds, del(ks...), touch(fmt.Sprintf("doc:r%02d-x#viewer@user:u", round)))
		f := datastore.Filter{ResourceType: "doc"}
		want := keys(t, ds.At(old), f)
		var stop atomic.Bool
		var wg sync.WaitGroup
		gone := make(chan struct{}, readers)
		for range readers {
			wg.Go(func() {
				seenGone := false
				for !stop.Load() {
					got, err := query(ds.At(old), f, datastore.Page{})
					reads.Add(1)
					switch {
					case errors.Is(err, datastore.ErrRevisionUnavailable):
						unavailable.Add(1)
						if !seenGone {
							seenGone = true
							gone <- struct{}{}
						}
					case err != nil:
						t.Errorf("read: %v", err)
						return
					case !slices.Equal(got, want):
						t.Errorf("round %d: a read at revision %d returned %d relationships, want %d or ErrRevisionUnavailable", round, old, len(got), len(want))
						return
					}
				}
			})
		}
		// Let the readers get going, however fast the backend is, before
		// compacting under them.
		base := reads.Load()
		for wait := time.Now(); reads.Load()-base < 40 && time.Since(wait) < 10*time.Second; {
			time.Sleep(time.Millisecond)
		}
		b.Expire(t, ds)
		deadline := time.After(10 * time.Second)
		for range readers {
			select {
			case <-gone:
			case <-deadline:
				stop.Store(true)
				wg.Wait()
				t.Fatalf("round %d: revision %d is still readable after expiry", round, old)
			}
		}
		stop.Store(true)
		wg.Wait()
		if t.Failed() {
			return
		}
	}
	t.Logf("%d reads, %d of them after the revision expired", reads.Load(), unavailable.Load())
	if reads.Load() < 1000 {
		t.Fatalf("only %d reads raced the compactions", reads.Load())
	}
}

// testRevisionOrder checks that concurrent writes get distinct revisions in
// commit order: a reader at revision N sees every write up to N and none
// after.
func testRevisionOrder(t *testing.T, b Backend) {
	ds := open(t, b)
	const writers, each = 8, 25
	type done struct {
		key string
		rev datastore.Revision
	}
	results := make(chan done, writers*each)
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			for i := range each {
				k := fmt.Sprintf("doc:w%d-%d#viewer@user:x", w, i)
				r, err := ds.Write(context.Background(), datastore.WriteRequest{Updates: touch(k)})
				if err != nil {
					t.Error(err)
					return
				}
				results <- done{k, r}
			}
		})
	}
	wg.Wait()
	close(results)
	byRev := map[datastore.Revision]string{}
	for d := range results {
		if prev, ok := byRev[d.rev]; ok {
			t.Fatalf("%s and %s both got revision %d", prev, d.key, d.rev)
		}
		byRev[d.rev] = d.key
	}
	if len(byRev) != writers*each {
		t.Fatalf("%d writes recorded", len(byRev))
	}
	var revs []datastore.Revision
	for r := range byRev {
		revs = append(revs, r)
	}
	slices.Sort(revs)
	for i, r := range revs {
		at := keys(t, ds.At(r), datastore.Filter{ResourceType: "doc"})
		if len(at) != i+1 || !slices.Contains(at, byRev[r]) {
			t.Fatalf("at revision %d: %d relationships (want %d), including %s: %v", r, len(at), i+1, byRev[r], slices.Contains(at, byRev[r]))
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var last datastore.Revision
	n := 0
	for c, err := range ds.Watch(ctx, 0) {
		if err != nil {
			t.Fatalf("watch: %v", err)
		}
		if c.Revision <= last {
			t.Fatalf("watch went from %d to %d", last, c.Revision)
		}
		last = c.Revision
		if len(c.Created) != 1 || c.Created[0].String() != byRev[c.Revision] {
			t.Fatalf("change %d: %v, want %s", c.Revision, c.Created, byRev[c.Revision])
		}
		if n++; n == len(revs) {
			break
		}
	}
}

func testCanceled(t *testing.T, b Backend) {
	ds := open(t, b)
	write(t, ds, touch("doc:1#viewer@user:a"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := ds.Head(ctx)
	wantErr(t, err, context.Canceled)
	_, err = ds.Write(ctx, datastore.WriteRequest{Updates: touch("doc:2#viewer@user:a")})
	wantErr(t, err, context.Canceled)
	_, err = ds.Delete(ctx, datastore.DeleteRequest{Filter: datastore.Filter{ResourceType: "doc"}})
	wantErr(t, err, context.Canceled)
	for _, err := range ds.At(1).Query(ctx, datastore.Filter{All: true}, datastore.Page{}) {
		wantErr(t, err, context.Canceled)
	}
	wantKeys(t, all(t, ds), "doc:1#viewer@user:a")
}

func testClosed(t *testing.T, b Backend) {
	ds := open(t, b)
	write(t, ds, touch("doc:1#viewer@user:a"))
	if err := ds.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_, err := ds.Head(ctx)
	wantErr(t, err, datastore.ErrClosed)
	_, err = ds.Write(ctx, datastore.WriteRequest{Updates: touch("doc:2#viewer@user:a")})
	wantErr(t, err, datastore.ErrClosed)
	_, err = query(ds.At(1), datastore.Filter{All: true}, datastore.Page{})
	wantErr(t, err, datastore.ErrClosed)
	for _, err := range ds.Watch(ctx, 0) {
		wantErr(t, err, datastore.ErrClosed)
		break
	}
}

func reopen(t *testing.T, b Backend, ds datastore.Datastore) datastore.Datastore {
	t.Helper()
	if b.Reopen == nil {
		t.Skip("backend has no Reopen hook")
	}
	other := b.Reopen(t, ds)
	t.Cleanup(func() { _ = other.Close() })
	return other
}

// The owner race with the removals split across two handles: writers in
// different processes must serialise too.
func testSharedOwnerRace(t *testing.T, b Backend) {
	if b.Reopen == nil {
		t.Skip("backend has no Reopen hook")
	}
	ds := open(t, b)
	handles := []datastore.Datastore{ds, reopen(t, b, ds)}
	ctx := context.Background()
	const owners, rounds = 6, 20
	for round := range rounds {
		account := fmt.Sprintf("s%d", round)
		var all []string
		for i := range owners {
			all = append(all, fmt.Sprintf("account:%s#owner@user:u%d", account, i))
		}
		write(t, ds, touch(all...))
		keep := []datastore.Precondition{{Filter: ownerFilter(account), Must: datastore.Match}}
		var wg sync.WaitGroup
		errs := make([]error, owners)
		for i := range owners {
			wg.Go(func() {
				_, errs[i] = handles[i%2].Write(ctx, datastore.WriteRequest{Updates: del(all[i]), Postconditions: keep})
			})
		}
		wg.Wait()
		failed := 0
		for _, err := range errs {
			if err != nil {
				wantErr(t, err, datastore.ErrPrecondition)
				failed++
			}
		}
		left := keys(t, handles[1].At(head(t, handles[1])), ownerFilter(account))
		if failed != 1 || len(left) != 1 {
			t.Fatalf("round %d: %d writes failed and %d owners remain; want exactly 1 and 1", round, failed, len(left))
		}
	}
}

// Concurrent writes through two handles get distinct revisions in commit
// order, as seen through either handle.
func testSharedRevisionOrder(t *testing.T, b Backend) {
	if b.Reopen == nil {
		t.Skip("backend has no Reopen hook")
	}
	ds := open(t, b)
	handles := []datastore.Datastore{ds, reopen(t, b, ds)}
	const writers, each = 4, 15
	var mu sync.Mutex
	byRev := map[datastore.Revision]string{}
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			for i := range each {
				k := fmt.Sprintf("doc:h%d-%d#viewer@user:x", w, i)
				r, err := handles[w%2].Write(context.Background(), datastore.WriteRequest{Updates: touch(k)})
				if err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				if prev, ok := byRev[r]; ok {
					t.Errorf("%s and %s both got revision %d", prev, k, r)
				}
				byRev[r] = k
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	revs := slices.Sorted(maps.Keys(byRev))
	for _, h := range handles {
		for i, r := range revs {
			at := keys(t, h.At(r), datastore.Filter{ResourceType: "doc"})
			if len(at) != i+1 || !slices.Contains(at, byRev[r]) {
				t.Fatalf("at revision %d: %d relationships, want %d including %s", r, len(at), i+1, byRev[r])
			}
		}
	}
}

// A watch on one handle sees writes made through another.
func testSharedWatch(t *testing.T, b Backend) {
	if b.Reopen == nil {
		t.Skip("backend has no Reopen hook")
	}
	ds := open(t, b)
	other := reopen(t, b, ds)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := head(t, other)
	go func() {
		time.Sleep(20 * time.Millisecond)
		_, _ = ds.Write(context.Background(), datastore.WriteRequest{Updates: touch("doc:1#viewer@user:far")})
		_, _ = ds.WriteSchema(context.Background(), datastore.SchemaWrite{Text: "definition doc {}"})
	}()
	var got []string
	for c, err := range other.Watch(ctx, start) {
		if err != nil {
			t.Fatalf("watch: %v after %v", err, got)
		}
		for _, r := range c.Created {
			got = append(got, r.String())
		}
		if c.Schema != nil {
			got = append(got, "schema:"+*c.Schema)
			break
		}
	}
	if !slices.Equal(got, []string{"doc:1#viewer@user:far", "schema:definition doc {}"}) {
		t.Fatalf("got %v", got)
	}
}

// Writes survive closing the store; a new handle sees the same history.
func testDurable(t *testing.T, b Backend) {
	if b.Reopen == nil {
		t.Skip("backend has no Reopen hook")
	}
	ds := open(t, b)
	r1 := write(t, ds, touch("doc:1#viewer@user:a"))
	r2, err := ds.WriteSchema(context.Background(), datastore.SchemaWrite{Text: "definition doc {}"})
	if err != nil {
		t.Fatal(err)
	}
	other := reopen(t, b, ds)
	if err := ds.Close(); err != nil {
		t.Fatal(err)
	}
	if h := head(t, other); h != r2 {
		t.Fatalf("head %d after reopening, want %d", h, r2)
	}
	wantKeys(t, keys(t, other.At(r1), datastore.Filter{All: true}), "doc:1#viewer@user:a")
	s, err := other.At(r2).Schema(context.Background())
	if err != nil || s.Text != "definition doc {}" || s.Revision != r2 {
		t.Fatalf("schema after reopening: %+v, %v", s, err)
	}
}

// Each store has its own stable id, and another handle on the same storage
// reports the same one.
func testID(t *testing.T, b Backend) {
	ctx := context.Background()
	ds, other := open(t, b), open(t, b)
	id, err := ds.ID(ctx)
	if err != nil || id == "" {
		t.Fatalf("id %q, %v", id, err)
	}
	write(t, ds, touch("doc:1#viewer@user:a"))
	if again, err := ds.ID(ctx); err != nil || again != id {
		t.Fatalf("id changed from %q to %q (%v)", id, again, err)
	}
	if oid, err := other.ID(ctx); err != nil || oid == id {
		t.Fatalf("two stores share the id %q (%v)", oid, err)
	}
	if b.Reopen != nil {
		if rid, err := reopen(t, b, ds).ID(ctx); err != nil || rid != id {
			t.Fatalf("reopened store has id %q, want %q (%v)", rid, id, err)
		}
	}
}

// Bench measures the reads a check makes, on a store where one document has
// 20,000 viewers and one of them holds 20,000 grants of its own: the worst
// case for a lookup that scans one side instead of using the primary key.
func Bench(b *testing.B, be Backend) {
	const n = 20_000
	ds := be.Open(b)
	b.Cleanup(func() { _ = ds.Close() })
	ctx := context.Background()
	var ups []datastore.Update
	flush := func() {
		if _, err := ds.Write(ctx, datastore.WriteRequest{Updates: ups}); err != nil {
			b.Fatal(err)
		}
		ups = ups[:0]
	}
	add := func(s string) {
		ups = append(ups, datastore.Update{Op: datastore.Touch, Rel: rel(s)})
		if len(ups) == 1000 {
			flush()
		}
	}
	for i := range n {
		add(fmt.Sprintf("doc:big#viewer@user:u%d", i))
		add(fmt.Sprintf("doc:d%d#viewer@user:busy", i))
	}
	add("doc:big#viewer@user:busy")
	add("doc:big#viewer@team:eng#member")
	flush()
	h, err := ds.Head(ctx)
	if err != nil {
		b.Fatal(err)
	}
	r := ds.At(h)
	exact := func(sub string, want bool) func(*testing.B) {
		s, err := tuple.ParseSubject(sub)
		if err != nil {
			b.Fatal(err)
		}
		f := datastore.Filter{ResourceType: "doc", ResourceID: "big", Relation: "viewer",
			Subject: &datastore.SubjectFilter{Type: s.Type, ID: s.ID, Relation: new(s.Relation)}}
		return func(b *testing.B) {
			for b.Loop() {
				got, err := query(r, f, datastore.Page{Limit: 1})
				if err != nil || (len(got) == 1) != want {
					b.Fatalf("%v: %v %v", f, got, err)
				}
			}
		}
	}
	b.Run("ExactBusyHit", exact("user:busy", true))
	b.Run("ExactBusyMiss", func(b *testing.B) {
		f := datastore.Filter{ResourceType: "doc", ResourceID: "other", Relation: "viewer",
			Subject: &datastore.SubjectFilter{Type: "user", ID: "busy", Relation: new("")}}
		for b.Loop() {
			if got, err := query(r, f, datastore.Page{Limit: 1}); err != nil || len(got) != 0 {
				b.Fatal(got, err)
			}
		}
	})
	b.Run("ExactMiss", exact("user:nobody", false))
	b.Run("SubjectSets", func(b *testing.B) {
		f := datastore.Filter{ResourceType: "doc", ResourceID: "big", Relation: "viewer",
			Subject: &datastore.SubjectFilter{Type: "team", Relation: new("member")}}
		for b.Loop() {
			if got, err := query(r, f, datastore.Page{}); err != nil || len(got) != 1 {
				b.Fatal(got, err)
			}
		}
	})
}
