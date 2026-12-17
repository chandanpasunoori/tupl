package mongo

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	mdb "go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/datastore/conformance"
	"github.com/chandanpasunoori/tupl/tuple"
)

// testURI returns the test server from TUPL_TEST_MONGO. Tests skip only when
// it is unset; `make check` sets it.
func testURI(t testing.TB) string {
	uri := os.Getenv("TUPL_TEST_MONGO")
	if uri == "" {
		t.Skip("TUPL_TEST_MONGO is not set")
	}
	return uri
}

// freshDatabase returns the name of a database that is dropped when the
// test ends.
func freshDatabase(t testing.TB) (string, string) {
	uri := testURI(t)
	client, err := mdb.Connect(options.Client().ApplyURI(uri).SetTimeout(10 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Ping(context.Background(), nil); err != nil {
		t.Fatalf("TUPL_TEST_MONGO is set but the server doesn't answer: %v", err)
	}
	name := "tupl_t_" + strings.ToLower(rand.Text()[:12])
	t.Cleanup(func() {
		_ = client.Database(name).Drop(context.Background())
		_ = client.Disconnect(context.Background())
	})
	return uri, name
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

func open(t testing.TB, uri string, opts ...Option) *Store {
	t.Helper()
	s, err := Open(context.Background(), uri, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestConformance(t *testing.T) {
	type handle struct {
		uri, db string
		c       *clock
	}
	var mu sync.Mutex
	handles := map[datastore.Datastore]handle{}
	opts := func(h handle) []Option {
		return []Option{WithDatabase(h.db), WithClock(h.c.Now), WithRetention(time.Minute), WithPollInterval(50 * time.Millisecond)}
	}
	conformance.Run(t, conformance.Backend{
		SweepHook: func(ds datastore.Datastore, hook func()) { ds.(*Store).sweepHook = hook },
		Open: func(t testing.TB) datastore.Datastore {
			uri, db := freshDatabase(t)
			h := handle{uri: uri, db: db, c: &clock{now: time.Unix(1_000_000, 0)}}
			s := open(t, uri, opts(h)...)
			mu.Lock()
			handles[s] = h
			mu.Unlock()
			return s
		},
		Reopen: func(t testing.TB, ds datastore.Datastore) datastore.Datastore {
			mu.Lock()
			h := handles[ds]
			mu.Unlock()
			return open(t, h.uri, opts(h)...)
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
		uri, db := freshDatabase(t)
		return open(t, uri, WithDatabase(db))
	}})
}

// An exact relationship is an _id index scan.
func TestExactLookupUsesID(t *testing.T) {
	uri, db := freshDatabase(t)
	s := open(t, uri, WithDatabase(db))
	defer func() { _ = s.Close() }()
	for _, sub := range []datastore.SubjectFilter{
		{Type: "user", ID: "alice", Relation: new("")},
		{Type: "team", ID: "eng", Relation: new("member")},
	} {
		f := datastore.Filter{ResourceType: "doc", ResourceID: "1", Relation: "viewer", Subject: &sub}
		var plan bson.Raw
		err := s.rels.Database().RunCommand(context.Background(), bson.D{
			{Key: "explain", Value: bson.D{{Key: "aggregate", Value: "relationships"}, {Key: "pipeline", Value: readPipeline(f, 1, "", 1)}, {Key: "cursor", Value: bson.D{}}}},
			{Key: "verbosity", Value: "queryPlanner"},
		}).Decode(&plan)
		if err != nil {
			t.Fatal(err)
		}
		// The key's own range must be the _id index bounds: the _id index
		// also appears when it only serves the sort.
		key := "doc:1#viewer@" + (tuple.Subject{Type: sub.Type, ID: sub.ID, Relation: *sub.Relation}).String()
		text := plan.String()
		if !strings.Contains(text, `"indexName": "_id_"`) || !strings.Contains(text, key+`!`) || strings.Contains(text, "COLLSCAN") {
			t.Errorf("%v: the plan doesn't scan the key's _id range:\n%s", f, text)
		}
	}
}

// A check's batched read of one relation scans the _id index for the
// subject and its wildcard and the resource index for the subject sets: it
// never scans the collection.
func TestBatchedReadUsesIndexes(t *testing.T) {
	uri, db := freshDatabase(t)
	s := open(t, uri, WithDatabase(db))
	defer func() { _ = s.Close() }()
	node := func(sf datastore.SubjectFilter) datastore.Filter {
		return datastore.Filter{ResourceType: "doc", ResourceID: "1", Relation: "viewer", Subject: &sf}
	}
	fs := []datastore.Filter{
		node(datastore.SubjectFilter{Type: "user", ID: "alice", Relation: new("")}),
		node(datastore.SubjectFilter{Type: "user", ID: "*", Relation: new("")}),
		node(datastore.SubjectFilter{Type: "team", Relation: new("member")}),
	}
	explainHinted := func(pipe any, hint string) string {
		t.Helper()
		cmd := bson.D{{Key: "aggregate", Value: "relationships"}, {Key: "pipeline", Value: pipe}, {Key: "cursor", Value: bson.D{}}}
		if hint != "" {
			cmd = append(cmd, bson.E{Key: "hint", Value: hint})
		}
		var plan bson.Raw
		err := s.rels.Database().RunCommand(context.Background(), bson.D{
			{Key: "explain", Value: cmd},
			{Key: "verbosity", Value: "queryPlanner"},
		}).Decode(&plan)
		if err != nil {
			t.Fatal(err)
		}
		// The relationships' plan, without the $unionWith's, which reads
		// the head document by _id.
		text, _, ok := strings.Cut(plan.String(), `"$unionWith"`)
		if !ok {
			t.Fatalf("no $unionWith stage in the plan:\n%s", plan)
		}
		return text
	}
	// One batch of few clauses is one aggregation, the planner choosing.
	explain := func(batch []datastore.Shape) string {
		t.Helper()
		reads := eachReads(batch, 1)
		if len(reads) != 1 || reads[0].hint != "" {
			t.Fatalf("a batch of %d shapes was read as %d aggregations", len(batch), len(reads))
		}
		return explainHinted(reads[0].pipe, "")
	}
	text := explain(datastore.Coalesce(fs, 100)[0])
	if !strings.Contains(text, `"indexName": "_id_"`) || !strings.Contains(text, `"indexName": "rt_1_ri_1_rl_1_st_1_sr_1_si_1_d_1"`) ||
		!strings.Contains(text, "doc:1#viewer@user:alice!") || strings.Contains(text, "COLLSCAN") {
		t.Errorf("the plan doesn't scan the _id and resource indexes:\n%s", text)
	}
	// A lookup's wave: $in for each shape. It must search the resource
	// index, not walk the _id index.
	wave := datastore.Coalesce(conformance.WaveFilters(50), 4000)
	text = explain(wave[0])
	if !strings.Contains(text, `"indexName": "rt_1_ri_1_rl_1_st_1_sr_1_si_1_d_1"`) || strings.Contains(text, `"indexName": "_id_"`) || strings.Contains(text, "COLLSCAN") {
		t.Errorf("the wave's plan doesn't scan only the resource index:\n%s", text)
	}
	// A walk's level: $in on subject ids. It must search the subject index.
	walk := datastore.Coalesce(conformance.WalkFilters(50), 4000)
	text = explain(walk[0])
	if !strings.Contains(text, `"indexName": "st_1_si_1_rt_1_d_1"`) || strings.Contains(text, `"indexName": "_id_"`) || strings.Contains(text, "COLLSCAN") {
		t.Errorf("the walk's plan doesn't search the subject index:\n%s", text)
	}

	// A bulk check's hop: hundreds of exact filters, each its own clause,
	// and shapes of both kinds. It is read as one aggregation per index,
	// each told to use it, and none scans the collection.
	var bulk []datastore.Filter
	for i := range 300 {
		bulk = append(bulk, datastore.Filter{ResourceType: "doc", ResourceID: fmt.Sprintf("d%d", i), Relation: "viewer",
			Subject: &datastore.SubjectFilter{Type: "user", ID: fmt.Sprintf("u%d", i), Relation: new("")}})
	}
	bulk = append(bulk, conformance.WaveFilters(50)...)
	bulk = append(bulk, conformance.WalkFilters(20)...)
	batch := datastore.Coalesce(bulk, 4000)[0]
	want := map[string]bool{idIndex: true, resourceIndex: true, subjectIndex: true}
	reads := eachReads(batch, 1)
	if len(reads) != len(want) {
		t.Fatalf("a batch of %d shapes was read as %d aggregations, want one per index", len(batch), len(reads))
	}
	for _, rd := range reads {
		if !want[rd.hint] {
			t.Fatalf("an aggregation told to use %q", rd.hint)
		}
		delete(want, rd.hint)
		text := explainHinted(rd.pipe, rd.hint)
		if !strings.Contains(text, `"indexName": "`+rd.hint+`"`) || strings.Contains(text, "COLLSCAN") {
			t.Errorf("the aggregation for %s doesn't search it:\n%s", rd.hint, text)
		}
	}
}

// Polling, not the change stream, makes Watch correct: with the stream
// stopped, a watcher still sees another handle's writes.
func TestWatchPollsWithoutChangeStream(t *testing.T) {
	uri, db := freshDatabase(t)
	watcher := open(t, uri, WithDatabase(db), WithPollInterval(50*time.Millisecond))
	defer func() { _ = watcher.Close() }()
	writer := open(t, uri, WithDatabase(db))
	defer func() { _ = writer.Close() }()
	watcher.stopWatch()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start, err := watcher.Head(ctx)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		_, _ = writer.Write(ctx, datastore.WriteRequest{Updates: []datastore.Update{{Op: datastore.Touch, Rel: tuple.MustParse("doc:1#viewer@user:polled")}}})
	}()
	for c, err := range watcher.Watch(ctx, start) {
		if err != nil {
			t.Fatalf("watch: %v", err)
		}
		if len(c.Created) == 1 && c.Created[0].String() == "doc:1#viewer@user:polled" {
			return
		}
	}
}

// Without a test clock, commit times and the compaction horizon come from the
// server, so instances with skewed clocks agree.
func TestServerClock(t *testing.T) {
	uri, db := freshDatabase(t)
	s := open(t, uri, WithDatabase(db), WithRetention(time.Hour))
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
	var rev struct {
		T int64 `bson:"t"`
	}
	if err := s.revs.FindOne(ctx, bson.D{{Key: "_id", Value: int64(r2)}}).Decode(&rev); err != nil {
		t.Fatal(err)
	}
	server, err := s.serverNow(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if d := server - rev.T; d < 0 || d > 5000 {
		t.Fatalf("commit time is %dms from the server's clock", d)
	}
	// Age the second commit by the server's clock: compaction must see it.
	if _, err := s.revs.UpdateOne(ctx, bson.D{{Key: "_id", Value: int64(r2)}}, bson.D{{Key: "$inc", Value: bson.D{{Key: "t", Value: int64(-7_200_000)}}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Compact(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.At(r1).Schema(ctx); !errors.Is(err, datastore.ErrRevisionUnavailable) {
		t.Fatalf("revision %d after compaction: %v", r1, err)
	}
}

// A transaction that runs out of the store's timeout is an unavailable
// store, not the caller's deadline; the caller's own deadline stays one.
func TestTransactionTimeout(t *testing.T) {
	s := &Store{cfg: config{timeout: 30 * time.Second}}
	timeout := fmt.Errorf("retrying: %w", context.DeadlineExceeded)
	err := s.txnError(context.Background(), timeout)
	if errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "didn't commit within 30s") {
		t.Fatalf("store timeout: %v", err)
	}
	done, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.txnError(done, timeout); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("caller's deadline: %v", err)
	}
	if err := s.txnError(context.Background(), errors.New("other")); err.Error() != "other" {
		t.Fatalf("other errors pass through: %v", err)
	}
}

// Each read batch must be exactly one aggregate at snapshot read concern
// that also returns the head document, so its rows and its range check come
// from one snapshot. CompactionRace can't hit the window a split read leaves,
// so this checks the commands themselves.
func TestOneSnapshotPerRead(t *testing.T) {
	uri, db := freshDatabase(t)
	var mu sync.Mutex
	var cmds []*event.CommandStartedEvent
	monitor := &event.CommandMonitor{Started: func(_ context.Context, e *event.CommandStartedEvent) {
		if e.DatabaseName == db {
			mu.Lock()
			cmds = append(cmds, e)
			mu.Unlock()
		}
	}}
	s := open(t, uri, WithDatabase(db))
	defer func() { _ = s.Close() }()
	watched := open(t, uri, WithDatabase(db), func(c *config) { c.monitor = monitor })
	defer func() { _ = watched.Close() }()
	ctx := context.Background()
	var ups []datastore.Update
	for i := range 2500 {
		ups = append(ups, datastore.Update{Op: datastore.Touch, Rel: tuple.MustParse(fmt.Sprintf("doc:%04d#viewer@user:u", i))})
	}
	for len(ups) > 0 {
		n := min(len(ups), 1000)
		if _, err := s.Write(ctx, datastore.WriteRequest{Updates: ups[:n]}); err != nil {
			t.Fatal(err)
		}
		ups = ups[n:]
	}
	if _, err := s.WriteSchema(ctx, datastore.SchemaWrite{Text: "definition doc {}"}); err != nil {
		t.Fatal(err)
	}
	rev, err := s.Head(ctx)
	if err != nil {
		t.Fatal(err)
	}
	reads := []struct {
		name    string
		batches int
		read    func() error
		// hinted says each aggregate tells the planner which index to use.
		hinted bool
	}{
		{"exact query", 1, func() error {
			for _, err := range watched.At(rev).Query(ctx, datastore.Filter{ResourceType: "doc", ResourceID: "0001", Relation: "viewer",
				Subject: &datastore.SubjectFilter{Type: "user", ID: "u", Relation: new("")}}, datastore.Page{}) {
				if err != nil {
					return err
				}
			}
			return nil
		}, false},
		{"query of three batches", 3, func() error {
			n := 0
			for _, err := range watched.At(rev).Query(ctx, datastore.Filter{ResourceType: "doc"}, datastore.Page{}) {
				if err != nil {
					return err
				}
				n++
			}
			if n != 2500 {
				return fmt.Errorf("%d rows", n)
			}
			return nil
		}, false},
		{"paged query", 1, func() error {
			for _, err := range watched.At(rev).Query(ctx, datastore.Filter{ResourceType: "doc"}, datastore.Page{After: "doc:0100#viewer@user:u", Limit: 10}) {
				if err != nil {
					return err
				}
			}
			return nil
		}, false},
		{"schema read", 1, func() error {
			_, err := watched.At(rev).Schema(ctx)
			return err
		}, false},
		{"bulk-sized batched read", 3, func() error {
			var fs []datastore.Filter
			for i := range 300 {
				fs = append(fs, datastore.Filter{ResourceType: "doc", ResourceID: fmt.Sprintf("%04d", i), Relation: "viewer",
					Subject: &datastore.SubjectFilter{Type: "user", ID: fmt.Sprintf("u%d", i), Relation: new("")}})
			}
			fs[0].Subject.ID = "u"
			fs = append(fs, conformance.WaveFilters(20)...)
			fs = append(fs, conformance.WalkFilters(20)...)
			got, err := datastore.QueryEach(ctx, watched.At(rev), fs)
			if err != nil {
				return err
			}
			if len(got[0]) != 1 || len(got[1]) != 0 {
				return fmt.Errorf("the exact filters found %d and %d, want 1 and 0", len(got[0]), len(got[1]))
			}
			return nil
		}, true},
	}
	for _, r := range reads {
		mu.Lock()
		cmds = nil
		mu.Unlock()
		if err := r.read(); err != nil {
			t.Fatalf("%s: %v", r.name, err)
		}
		mu.Lock()
		got := slices.Clone(cmds)
		mu.Unlock()
		aggregates := 0
		for _, c := range got {
			switch c.CommandName {
			case "getMore":
				// More of the same cursor, at the same snapshot.
			case "aggregate":
				aggregates++
				level, _ := c.Command.Lookup("readConcern", "level").StringValueOK()
				if level != "snapshot" {
					t.Errorf("%s: aggregate at read concern %q, want snapshot", r.name, level)
				}
				if _, err := c.Command.LookupErr("hint"); (err == nil) != r.hinted {
					t.Errorf("%s: aggregate with a hint %v, want %v", r.name, err == nil, r.hinted)
				}
				text := c.Command.String()
				if !strings.Contains(text, `"$unionWith"`) || !strings.Contains(text, `"coll": "meta"`) || !strings.Contains(text, `"_id": "head"`) {
					t.Errorf("%s: aggregate doesn't also read the head document: %s", r.name, text)
				}
			default:
				t.Errorf("%s: sent %s besides its aggregates", r.name, c.CommandName)
			}
		}
		if aggregates != r.batches {
			t.Errorf("%s: %d aggregates, want one per batch (%d)", r.name, aggregates, r.batches)
		}
	}
}

func TestUnreachableServerFails(t *testing.T) {
	testURI(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := Open(ctx, "mongodb://127.0.0.1:1/?replicaSet=rs0&directConnection=true", WithTimeout(time.Second)); err == nil {
		t.Fatal("Open of an unreachable server succeeded")
	}
}
