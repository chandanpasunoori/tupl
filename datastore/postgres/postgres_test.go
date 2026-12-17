package postgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/datastore/conformance"
	"github.com/chandanpasunoori/tupl/datastore/internal/sqlstore"
	"github.com/chandanpasunoori/tupl/tuple"
)

// testDSN returns the test server from TUPL_TEST_POSTGRES. Tests skip only
// when it is unset; `make test-all` and `make check` set it.
func testDSN(t testing.TB) string {
	dsn := os.Getenv("TUPL_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("TUPL_TEST_POSTGRES is not set")
	}
	return dsn
}

// freshSchema creates an empty schema and returns a DSN whose search_path is
// it. The schema is dropped when the test ends.
func freshSchema(t testing.TB) string {
	dsn := testDSN(t)
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	if err := admin.Ping(); err != nil {
		t.Fatalf("TUPL_TEST_POSTGRES is set but the server doesn't answer: %v", err)
	}
	name := "tupl_t_" + strings.ToLower(rand.Text()[:12])
	if _, err := admin.Exec("CREATE SCHEMA " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec("DROP SCHEMA " + name + " CASCADE")
		_ = admin.Close()
	})
	return withSearchPath(dsn, name)
}

func withSearchPath(dsn, schema string) string {
	if u, err := url.Parse(dsn); err == nil && (u.Scheme == "postgres" || u.Scheme == "postgresql") {
		q := u.Query()
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
		return u.String()
	}
	return dsn + " search_path=" + schema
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

func open(t testing.TB, dsn string, opts ...Option) *Store {
	t.Helper()
	s, err := Open(context.Background(), dsn, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestConformance(t *testing.T) {
	type handle struct {
		dsn string
		c   *clock
	}
	var mu sync.Mutex
	handles := map[datastore.Datastore]handle{}
	conformance.Run(t, conformance.Backend{
		SweepHook: func(ds datastore.Datastore, hook func()) { ds.(*Store).SetSweepHook(hook) },
		Open: func(t testing.TB) datastore.Datastore {
			h := handle{dsn: freshSchema(t), c: &clock{now: time.Unix(1_000_000, 0)}}
			s := open(t, h.dsn, WithClock(h.c.Now), WithRetention(time.Minute), WithPollInterval(50*time.Millisecond))
			mu.Lock()
			handles[s] = h
			mu.Unlock()
			return s
		},
		Reopen: func(t testing.TB, ds datastore.Datastore) datastore.Datastore {
			mu.Lock()
			h := handles[ds]
			mu.Unlock()
			return open(t, h.dsn, WithClock(h.c.Now), WithRetention(time.Minute), WithPollInterval(50*time.Millisecond))
		},
		Expire: func(t testing.TB, ds datastore.Datastore) {
			mu.Lock()
			h := handles[ds]
			mu.Unlock()
			h.c.advance(2 * time.Minute)
			if err := ds.(*Store).Compact(context.Background()); err != nil {
				t.Fatal(err)
			}
		},
	})
}

func BenchmarkConformance(b *testing.B) {
	conformance.Bench(b, conformance.Backend{Open: func(t testing.TB) datastore.Datastore {
		return open(t, freshSchema(t))
	}})
}

// An exact relationship is a primary-key read.
func TestExactLookupUsesPrimaryKey(t *testing.T) {
	s := open(t, freshSchema(t))
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	// Tiny tables make a sequential scan cheapest; rule it out, so the plan
	// shows which index the query can use.
	if _, err := conn.ExecContext(ctx, "SET enable_seqscan = off"); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []datastore.SubjectFilter{
		{Type: "user", ID: "alice", Relation: new("")},
		{Type: "team", ID: "eng", Relation: new("member")},
		{Type: "user", ID: "*", Relation: new("")},
	} {
		f := datastore.Filter{ResourceType: "doc", ResourceID: "1", Relation: "viewer", Subject: &sub}
		q, args := sqlstore.QuerySQL(f, 1, "", 1)
		rows, err := conn.QueryContext(ctx, "EXPLAIN "+rebind(q), args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, strings.TrimSpace(line))
		}
		_ = rows.Close()
		got := strings.Join(plan, "; ")
		if !strings.Contains(got, "relationships_pkey") || strings.Contains(got, "Sort") {
			t.Errorf("%v: plan %q, want a relationships_pkey scan without a sort", f, got)
		}
	}
}

// A check's batched read of one relation uses the primary key for the
// subject and its wildcard and an index for the subject sets: it never
// scans the table.
func TestBatchedReadUsesIndexes(t *testing.T) {
	s := open(t, freshSchema(t))
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, "SET enable_seqscan = off"); err != nil {
		t.Fatal(err)
	}
	plan := func(q string, args []any) string {
		t.Helper()
		rows, err := conn.QueryContext(ctx, "EXPLAIN "+rebind(q), args...)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		var plan []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, strings.TrimSpace(line))
		}
		return strings.Join(plan, "; ")
	}
	node := func(sf datastore.SubjectFilter) datastore.Filter {
		return datastore.Filter{ResourceType: "doc", ResourceID: "1", Relation: "viewer", Subject: &sf}
	}
	check := datastore.Coalesce([]datastore.Filter{
		node(datastore.SubjectFilter{Type: "user", ID: "alice", Relation: new("")}),
		node(datastore.SubjectFilter{Type: "user", ID: "*", Relation: new("")}),
		node(datastore.SubjectFilter{Type: "team", Relation: new("member")}),
	}, 100)
	got := plan(sqlstore.QueryEachSQL(check[0], 1, "", 1001))
	if !strings.Contains(got, "relationships_pkey") || strings.Contains(got, "Seq Scan on relationships") {
		t.Errorf("plan %q, want the primary key and no scan of the table", got)
	}
	// A lookup's wave: an IN list for each shape, read on from a key.
	wave := datastore.Coalesce(conformance.WaveFilters(50), 4000)
	got = plan(sqlstore.QueryEachSQL(wave[0], 1, "doc:w00010#parent@folder:f", 5001))
	if !strings.Contains(got, "rel_forward") || strings.Contains(got, "Seq Scan on relationships") {
		t.Errorf("wave plan %q, want a search of rel_forward and no scan of the table", got)
	}
	// A walk's level: an IN list of subject ids for each shape.
	walk := datastore.Coalesce(conformance.WalkFilters(50), 4000)
	got = plan(sqlstore.QueryEachSQL(walk[0], 1, "", 5001))
	if !strings.Contains(got, "rel_reverse") || strings.Contains(got, "Seq Scan on relationships") {
		t.Errorf("walk plan %q, want a search of rel_reverse and no scan of the table", got)
	}
}

// Notifications sent while the listener is disconnected are lost. The
// listener polls again when it reconnects, so a waiting watcher still sees a
// write made while it was down, though its poll interval is an hour.
func TestWatchSurvivesListenerLoss(t *testing.T) {
	dsn := freshSchema(t)
	watcher := open(t, dsn, WithPollInterval(time.Hour), WithReconnectDelay(500*time.Millisecond))
	defer func() { _ = watcher.Close() }()
	writer := open(t, dsn)
	defer func() { _ = writer.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	deadline := time.Now().Add(5 * time.Second)
	for watcher.listenerPID.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the listener never connected")
		}
		time.Sleep(10 * time.Millisecond)
	}
	write := func(k string) {
		if _, err := writer.Write(ctx, datastore.WriteRequest{Updates: []datastore.Update{{Op: datastore.Touch, Rel: tuple.MustParse(k)}}}); err != nil {
			t.Error(err)
		}
	}
	start, err := watcher.Head(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pid := watcher.listenerPID.Load()
	go func() {
		time.Sleep(100 * time.Millisecond)
		write("doc:1#viewer@user:early")
	}()
	for c, err := range watcher.Watch(ctx, start) {
		if err != nil {
			t.Fatalf("watch: %v", err)
		}
		switch c.Created[0].String() {
		case "doc:1#viewer@user:early":
			// The watcher is waiting again once this body returns. Then cut
			// the listener and write while it is down.
			go func() {
				time.Sleep(300 * time.Millisecond)
				if _, err := writer.db.ExecContext(ctx, `SELECT pg_terminate_backend($1)`, int(pid)); err != nil {
					t.Error(err)
				}
				write("doc:1#viewer@user:late")
			}()
		case "doc:1#viewer@user:late":
			if watcher.listenerPID.Load() == pid {
				t.Fatal("the change arrived without the listener reconnecting")
			}
			return
		}
	}
}

// Without a test clock, commit times and the compaction horizon come from
// the database, so instances with skewed clocks agree.
func TestDatabaseClock(t *testing.T) {
	s := open(t, freshSchema(t), WithRetention(time.Hour))
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	write := func(k string) datastore.Revision {
		r, err := s.Write(ctx, datastore.WriteRequest{Updates: []datastore.Update{{Op: datastore.Touch, Rel: tuple.MustParse(k)}}})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r1 := write("doc:1#viewer@user:a")
	r2 := write("doc:2#viewer@user:a")
	var skew float64
	if err := s.db.QueryRowContext(ctx, `SELECT abs(committed_at / 1e9 - extract(epoch from clock_timestamp())) FROM revisions WHERE rev = $1`, int64(r2)).Scan(&skew); err != nil {
		t.Fatal(err)
	}
	if skew > 5 {
		t.Fatalf("committed_at is %.0fs from the database's clock", skew)
	}
	// Age the second commit by the database's clock: compaction must see it.
	if _, err := s.db.ExecContext(ctx, `UPDATE revisions SET committed_at = committed_at - 7200000000000 WHERE rev = $1`, int64(r2)); err != nil {
		t.Fatal(err)
	}
	if err := s.Compact(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.At(r1).Schema(ctx); !errors.Is(err, datastore.ErrRevisionUnavailable) {
		t.Fatalf("revision %d after compaction: %v", r1, err)
	}
}

func TestUnreachableServerFails(t *testing.T) {
	testDSN(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := Open(ctx, "host=/nonexistent-socket-dir port=1 user=nobody dbname=none sslmode=disable connect_timeout=2")
	if err == nil {
		t.Fatal("Open of an unreachable server succeeded")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Open hung until the deadline: %v", err)
	}
}
