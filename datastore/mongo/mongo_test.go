package mongo

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	mdb "go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"example.com/zbar/datastore"
	"example.com/zbar/datastore/conformance"
	"example.com/zbar/tuple"
)

// testURI returns the test server from ZBAR_TEST_MONGO. Tests skip only when
// it is unset; `make check` sets it.
func testURI(t testing.TB) string {
	uri := os.Getenv("ZBAR_TEST_MONGO")
	if uri == "" {
		t.Skip("ZBAR_TEST_MONGO is not set")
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
		t.Fatalf("ZBAR_TEST_MONGO is set but the server doesn't answer: %v", err)
	}
	name := "zbar_t_" + strings.ToLower(rand.Text()[:12])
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

func TestUnreachableServerFails(t *testing.T) {
	testURI(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := Open(ctx, "mongodb://127.0.0.1:1/?replicaSet=rs0&directConnection=true", WithTimeout(time.Second)); err == nil {
		t.Fatal("Open of an unreachable server succeeded")
	}
}
