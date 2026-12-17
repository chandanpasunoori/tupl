package sqlite

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/datastore/conformance"
	"github.com/chandanpasunoori/tupl/datastore/internal/sqlstore"
	"github.com/chandanpasunoori/tupl/tuple"
)

func BenchmarkConformance(b *testing.B) {
	conformance.Bench(b, conformance.Backend{Open: func(t testing.TB) datastore.Datastore {
		s, err := Open(filepath.Join(t.TempDir(), "bench.db"))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}})
}

// An exact relationship is a primary-key read: the planner must not scan an
// index range or sort.
func TestExactLookupUsesPrimaryKey(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "plan.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	for _, sub := range []datastore.SubjectFilter{
		{Type: "user", ID: "alice", Relation: new("")},
		{Type: "team", ID: "eng", Relation: new("member")},
		{Type: "user", ID: "*", Relation: new("")},
	} {
		f := datastore.Filter{ResourceType: "doc", ResourceID: "1", Relation: "viewer", Subject: &sub}
		q, args := sqlstore.QuerySQL(f, 1, "", 1)
		rows, err := s.read.Query("EXPLAIN QUERY PLAN "+q, args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		_ = rows.Close()
		got := strings.Join(plan, "; ")
		if !strings.Contains(got, "USING PRIMARY KEY (key=?") || strings.Contains(got, "TEMP B-TREE") {
			t.Errorf("%v: plan %q, want a primary-key search without a sort", f, got)
		}
	}
}

// A check's batched read of one relation searches the primary key for the
// subject and its wildcard and an index for the subject sets: it never
// scans the table.
func TestBatchedReadUsesIndexes(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "plan.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	plan := func(q string, args []any) string {
		t.Helper()
		rows, err := s.read.Query("EXPLAIN QUERY PLAN "+q, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		return strings.Join(plan, "; ")
	}
	batches := datastore.Coalesce(checkFilters(), 100)
	if len(batches) != 1 || len(batches[0]) != 3 {
		t.Fatalf("a check's filters coalesced into %v, want three shapes in one batch", batches)
	}
	got := plan(sqlstore.QueryEachSQL(batches[0], 1, "", 1001))
	if !strings.Contains(got, "MULTI-INDEX OR") || strings.Count(got, "USING PRIMARY KEY (key=?") != 2 ||
		!strings.Contains(got, "USING INDEX") || strings.Contains(got, "SCAN relationships") {
		t.Errorf("plan %q, want two primary-key searches and an index search, ORed, and no scan", got)
	}

	// A lookup's wave: one IN list for each of its four shapes, read on
	// from a key.
	wave := datastore.Coalesce(conformance.WaveFilters(50), 4000)
	if len(wave) != 1 || len(wave[0]) != 4 || len(wave[0][0].IDs) != 50 {
		t.Fatalf("a wave coalesced into %d batches, want one of four shapes with 50 ids each", len(wave))
	}
	got = plan(sqlstore.QueryEachSQL(wave[0], 1, "doc:w00010#parent@folder:f", 5001))
	if !strings.Contains(got, "MULTI-INDEX OR") || strings.Count(got, "USING INDEX") != 4 || strings.Contains(got, "SCAN relationships") {
		t.Errorf("wave plan %q, want four index searches, ORed, and no scan", got)
	}

	// A walk's level: an IN list of subject ids for each of its two shapes.
	walk := datastore.Coalesce(conformance.WalkFilters(50), 4000)
	if len(walk) != 1 || len(walk[0]) != 2 || !walk[0][0].BySubject || !walk[0][1].BySubject {
		t.Fatalf("a walk's level coalesced into %v, want two shapes by subject id", walk)
	}
	got = plan(sqlstore.QueryEachSQL(walk[0], 1, "", 5001))
	if strings.Count(got, "USING INDEX rel_reverse") != 2 || strings.Contains(got, "SCAN relationships") {
		t.Errorf("walk plan %q, want two searches of rel_reverse and no scan", got)
	}
}

// checkFilters is what a check reads of one relation: the subject, its
// type's wildcard, and a subject set.
func checkFilters() []datastore.Filter {
	node := func(sf datastore.SubjectFilter) datastore.Filter {
		return datastore.Filter{ResourceType: "doc", ResourceID: "1", Relation: "viewer", Subject: &sf}
	}
	return []datastore.Filter{
		node(datastore.SubjectFilter{Type: "user", ID: "alice", Relation: new("")}),
		node(datastore.SubjectFilter{Type: "user", ID: "*", Relation: new("")}),
		node(datastore.SubjectFilter{Type: "team", Relation: new("member")}),
	}
}

// Writes start compaction in the background, with nothing to do it returns
// nil, and Close waits for it.
func TestBackgroundCompaction(t *testing.T) {
	c := &clock{now: time.Unix(1_000_000, 0)}
	s, err := Open(filepath.Join(t.TempDir(), "gc.db"), WithClock(c.Now), WithRetention(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err := s.Compact(t.Context()); err != nil {
		t.Fatalf("compaction with nothing to do: %v", err)
	}
	ctx := t.Context()
	touch := func(k string) datastore.Revision {
		r, err := s.Write(ctx, datastore.WriteRequest{Updates: []datastore.Update{{Op: datastore.Touch, Rel: tuple.MustParse(k)}}})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	first := touch("doc:1#viewer@user:a")
	touch("doc:2#viewer@user:a")
	c.advance(2 * time.Minute)
	touch("doc:3#viewer@user:a")
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err := s.At(first).Schema(ctx)
		if errors.Is(err, datastore.ErrRevisionUnavailable) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("revision %d still readable: %v", first, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Processes that open the same new file at the same moment all succeed.
// Separate pools lock like separate processes. Without Open's retry, about
// one round in six fails with SQLITE_BUSY, so 40 rounds catch that.
func TestConcurrentFirstOpen(t *testing.T) {
	for round := range 40 {
		concurrentFirstOpen(t, filepath.Join(t.TempDir(), fmt.Sprintf("fresh%d.db", round)))
	}
}

func concurrentFirstOpen(t *testing.T, path string) {
	const n = 8
	start := make(chan struct{})
	errs := make(chan error, n)
	stores := make(chan *Store, n)
	for range n {
		go func() {
			<-start
			s, err := Open(path)
			if err == nil {
				_, err = s.Head(t.Context())
				stores <- s
			}
			errs <- err
		}()
	}
	close(start)
	for range n {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	close(stores)
	var id string
	for s := range stores {
		got, err := s.ID(t.Context())
		if err != nil || (id != "" && got != id) {
			t.Fatalf("store ids %q and %q (%v)", id, got, err)
		}
		id = got
		_ = s.Close()
	}
}

func TestOpenRejectsQuestionMark(t *testing.T) {
	if _, err := Open(filepath.Join(t.TempDir(), "a?b.db")); err == nil {
		t.Fatal("a path with '?' was accepted")
	}
}

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func TestConformance(t *testing.T) {
	var mu sync.Mutex
	clocks := map[datastore.Datastore]*clock{}
	paths := map[datastore.Datastore]string{}
	conformance.Run(t, conformance.Backend{
		SweepHook: func(ds datastore.Datastore, hook func()) { ds.(*Store).SetSweepHook(hook) },
		Open: func(t testing.TB) datastore.Datastore {
			c := &clock{now: time.Unix(1_000_000, 0)}
			path := filepath.Join(t.TempDir(), "tupl.db")
			s, err := Open(path, WithClock(c.Now), WithRetention(time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			clocks[s], paths[s] = c, path
			mu.Unlock()
			return s
		},
		Reopen: func(t testing.TB, ds datastore.Datastore) datastore.Datastore {
			mu.Lock()
			c, path := clocks[ds], paths[ds]
			mu.Unlock()
			s, err := Open(path, WithClock(c.Now), WithRetention(time.Minute), WithPollInterval(10*time.Millisecond))
			if err != nil {
				t.Fatal(err)
			}
			return s
		},
		Expire: func(t testing.TB, ds datastore.Datastore) {
			mu.Lock()
			c := clocks[ds]
			mu.Unlock()
			c.advance(2 * time.Minute)
			if err := ds.(*Store).Compact(t.Context()); err != nil {
				t.Fatal(err)
			}
		},
	})
}
