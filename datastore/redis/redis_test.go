package redis

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/datastore/conformance"
	"github.com/chandanpasunoori/tupl/tuple"
)

// testURL returns the test server from TUPL_TEST_REDIS. Tests skip only when
// it is unset; `make check` sets it.
func testURL(t testing.TB) string {
	url := os.Getenv("TUPL_TEST_REDIS")
	if url == "" {
		t.Skip("TUPL_TEST_REDIS is not set")
	}
	return url
}

// freshPrefix returns a key prefix whose keys are deleted when the test ends.
func freshPrefix(t testing.TB) (string, string) {
	url := testURL(t)
	opts, err := goredis.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	client := goredis.NewClient(opts)
	if err := client.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("TUPL_TEST_REDIS is set but the server doesn't answer: %v", err)
	}
	prefix := "t_" + strings.ToLower(rand.Text()[:12])
	t.Cleanup(func() {
		ctx := context.Background()
		var keys []string
		for k := range client.Scan(ctx, 0, "{"+prefix+"}:*", 1000).Iterator().Vals(ctx) {
			keys = append(keys, k)
		}
		for len(keys) > 0 {
			n := min(len(keys), 1000)
			_ = client.Del(ctx, keys[:n]...).Err()
			keys = keys[n:]
		}
		_ = client.Close()
	})
	return url, prefix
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

func open(t testing.TB, url string, opts ...Option) *Store {
	t.Helper()
	s, err := Open(context.Background(), url, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestConformance(t *testing.T) {
	type handle struct {
		url, prefix string
		c           *clock
	}
	var mu sync.Mutex
	handles := map[datastore.Datastore]handle{}
	opts := func(h handle) []Option {
		return []Option{WithPrefix(h.prefix), WithClock(h.c.Now), WithRetention(time.Minute), WithPollInterval(50 * time.Millisecond)}
	}
	conformance.Run(t, conformance.Backend{
		Open: func(t testing.TB) datastore.Datastore {
			url, prefix := freshPrefix(t)
			h := handle{url: url, prefix: prefix, c: &clock{now: time.Unix(1_000_000, 0)}}
			s := open(t, url, opts(h)...)
			mu.Lock()
			handles[s] = h
			mu.Unlock()
			return s
		},
		Reopen: func(t testing.TB, ds datastore.Datastore) datastore.Datastore {
			mu.Lock()
			h := handles[ds]
			mu.Unlock()
			return open(t, h.url, opts(h)...)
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
		url, prefix := freshPrefix(t)
		return open(t, url, WithPrefix(prefix))
	}})
}

func touches(n int, format string) []datastore.Update {
	out := make([]datastore.Update, n)
	for i := range n {
		out[i] = datastore.Update{Op: datastore.Touch, Rel: tuple.MustParse(fmt.Sprintf(format, i))}
	}
	return out
}

// A script blocks the server, so one Delete removes at most MaxDelete.
func TestDeleteCap(t *testing.T) {
	url, prefix := freshPrefix(t)
	s := open(t, url, WithPrefix(prefix))
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	all := touches(MaxDelete+5, "doc:%05d#viewer@user:u")
	for len(all) > 0 {
		n := min(len(all), 1000)
		if _, err := s.Write(ctx, datastore.WriteRequest{Updates: all[:n]}); err != nil {
			t.Fatal(err)
		}
		all = all[n:]
	}
	f := datastore.Filter{ResourceType: "doc"}
	_, err := s.Delete(ctx, datastore.DeleteRequest{Filter: f})
	if !errors.Is(err, datastore.ErrTooMany) || !strings.Contains(err.Error(), "at most 10000") {
		t.Fatalf("delete over the cap: %v", err)
	}
	res, err := s.Delete(ctx, datastore.DeleteRequest{Filter: f, AllowPartial: true})
	if err != nil || res.Count != MaxDelete || !res.More {
		t.Fatalf("partial delete: %+v %v", res, err)
	}
	res, err = s.Delete(ctx, datastore.DeleteRequest{Filter: f})
	if err != nil || res.Count != 5 || res.More {
		t.Fatalf("the rest: %+v %v", res, err)
	}
}

// With appendfsync always, an acknowledged write survives the server being
// killed. The test runs its own server, so killing it disturbs nothing else.
func TestSurvivesServerCrash(t *testing.T) {
	testURL(t)
	dir := t.TempDir()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	start := func() *exec.Cmd {
		cmd := exec.Command("redis-server", "--port", fmt.Sprint(port), "--bind", "127.0.0.1", "--dir", dir,
			"--appendonly", "yes", "--appendfsync", "always", "--save", "", "--logfile", filepath.Join(dir, "log"))
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return cmd
	}
	url := fmt.Sprintf("redis://127.0.0.1:%d/0", port)
	connect := func() *Store {
		deadline := time.Now().Add(10 * time.Second)
		for {
			s, err := Open(context.Background(), url)
			if err == nil {
				return s
			}
			if time.Now().After(deadline) {
				t.Fatalf("server didn't come up: %v", err)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	cmd := start()
	s := connect()
	ctx := context.Background()
	rev, err := s.Write(ctx, datastore.WriteRequest{Updates: touches(3, "doc:%d#viewer@user:durable")})
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	_ = cmd.Process.Signal(syscall.SIGKILL)
	_ = cmd.Wait()

	cmd = start()
	defer func() {
		_ = cmd.Process.Signal(syscall.SIGKILL)
		_ = cmd.Wait()
	}()
	s = connect()
	defer func() { _ = s.Close() }()
	head, err := s.Head(ctx)
	if err != nil || head != rev {
		t.Fatalf("head %d after the crash, want %d (%v)", head, rev, err)
	}
	n := 0
	for _, err := range s.At(head).Query(ctx, datastore.Filter{ResourceType: "doc"}, datastore.Page{}) {
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
	if n != 3 {
		t.Fatalf("%d relationships after the crash, want 3", n)
	}
}

// Compaction frees what history no longer needs: a relationship deleted
// before the oldest readable revision leaves no keys behind.
func TestCompactionFreesVersions(t *testing.T) {
	url, prefix := freshPrefix(t)
	c := &clock{now: time.Unix(1_000_000, 0)}
	s := open(t, url, WithPrefix(prefix), WithClock(c.Now), WithRetention(time.Minute))
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	gone := tuple.MustParse("doc:1#viewer@user:gone")
	kept := tuple.MustParse("doc:1#viewer@user:kept")
	if _, err := s.Write(ctx, datastore.WriteRequest{Updates: []datastore.Update{{Op: datastore.Touch, Rel: gone}, {Op: datastore.Touch, Rel: kept}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Write(ctx, datastore.WriteRequest{Updates: []datastore.Update{{Op: datastore.Delete, Rel: gone}}}); err != nil {
		t.Fatal(err)
	}
	c.advance(2 * time.Minute)
	if _, err := s.Write(ctx, datastore.WriteRequest{Updates: []datastore.Update{{Op: datastore.Touch, Rel: tuple.MustParse("doc:2#viewer@user:x")}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Compact(ctx); err != nil {
		t.Fatal(err)
	}
	if n, err := s.client.Exists(ctx, s.key("v:"+gone.String())).Result(); err != nil || n != 0 {
		t.Fatalf("the deleted relationship's versions are still stored (%d, %v)", n, err)
	}
	if n, err := s.client.ZScore(ctx, s.key("all"), gone.String()).Result(); !errors.Is(err, goredis.Nil) {
		t.Fatalf("the deleted relationship is still indexed (%v, %v)", n, err)
	}
	if n, err := s.client.Exists(ctx, s.key("v:"+kept.String())).Result(); err != nil || n != 1 {
		t.Fatalf("a live relationship lost its versions (%d, %v)", n, err)
	}
}

// A batched read works after the server drops its scripts, as a restart or
// SCRIPT FLUSH does: it loads the query script again.
func TestBatchedReadAfterScriptFlush(t *testing.T) {
	url, prefix := freshPrefix(t)
	s := open(t, url, WithPrefix(prefix))
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	rev, err := s.Write(ctx, datastore.WriteRequest{Updates: []datastore.Update{{Op: datastore.Touch, Rel: tuple.MustParse("doc:1#viewer@user:a")}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.client.ScriptFlush(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	viewer := func(id string) datastore.Filter {
		return datastore.Filter{ResourceType: "doc", ResourceID: "1", Relation: "viewer",
			Subject: &datastore.SubjectFilter{Type: "user", ID: id, Relation: new("")}}
	}
	got, err := s.At(rev).(datastore.BatchReader).QueryEach(ctx, []datastore.Filter{viewer("a"), viewer("b")})
	if err != nil || len(got) != 2 || len(got[0]) != 1 || len(got[1]) != 0 {
		t.Fatalf("after a script flush: %v, %v; want a's relationship and nothing for b", got, err)
	}
}

func TestUnreachableServerFails(t *testing.T) {
	testURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := Open(ctx, "redis://127.0.0.1:1/0"); err == nil {
		t.Fatal("Open of an unreachable server succeeded")
	}
}

// A batched read whose calls run out of budget, so that some filters are
// read in part and some not reached at all, goes on in further rounds and
// gives each filter what reading it alone does.
func TestBatchedReadUnderASmallBudget(t *testing.T) {
	url, prefix := freshPrefix(t)
	s := open(t, url, WithPrefix(prefix))
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	var ups []datastore.Update
	for i := range 60 {
		ups = append(ups, datastore.Update{Op: datastore.Touch, Rel: tuple.MustParse(fmt.Sprintf("doc:%02d#viewer@user:u%d", i%12, i))})
	}
	rev, err := s.Write(ctx, datastore.WriteRequest{Updates: ups})
	if err != nil {
		t.Fatal(err)
	}
	old := eachBudget
	eachBudget = 7
	t.Cleanup(func() { eachBudget = old })
	var fs []datastore.Filter
	for i := range 12 {
		fs = append(fs, datastore.Filter{ResourceType: "doc", ResourceID: fmt.Sprintf("%02d", i), Relation: "viewer"},
			datastore.Filter{ResourceType: "doc", ResourceID: fmt.Sprintf("%02d", i), Relation: "viewer",
				Subject: &datastore.SubjectFilter{Type: "user", ID: fmt.Sprintf("u%d", i), Relation: new("")}})
	}
	fs = append(fs, datastore.Filter{ResourceType: "doc"}, datastore.Filter{Subject: &datastore.SubjectFilter{Type: "user", ID: "u5"}})
	r := s.At(rev)
	got, err := r.(datastore.BatchReader).QueryEach(ctx, fs)
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for i, f := range fs {
		var want []string
		for rel, err := range r.Query(ctx, f, datastore.Page{}) {
			if err != nil {
				t.Fatal(err)
			}
			want = append(want, rel.String())
		}
		var have []string
		for _, rel := range got[i] {
			have = append(have, rel.String())
		}
		if !slices.Equal(have, want) {
			t.Errorf("filter %d, %v: got %v, want %v", i, f, have, want)
		}
		total += len(want)
	}
	if total < 60 {
		t.Fatalf("the filters matched only %d relationships", total)
	}
}
