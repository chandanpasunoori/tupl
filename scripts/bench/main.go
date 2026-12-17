// Command bench measures tupl at the spec's target size (internal/workload)
// and writes a markdown report. For each datastore it loads the dataset,
// starts a server in this process, and measures through the Go client over
// loopback HTTP, as an application would: a fixed sample of checks asked
// cold and then again from the server's cache, bulk checks of 1,000 other
// checks, cold, and every document a sample of users can view, in pages of
// 1000. Then it times Compare in memory.
//
// make bench runs it with throwaway PostgreSQL, MongoDB and Redis, named by
// TUPL_TEST_POSTGRES, TUPL_TEST_MONGO and TUPL_TEST_REDIS as for the tests.
package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/chandanpasunoori/tupl"
	"github.com/chandanpasunoori/tupl/client"
	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/datastore/memory"
	"github.com/chandanpasunoori/tupl/datastore/mongo"
	"github.com/chandanpasunoori/tupl/datastore/postgres"
	"github.com/chandanpasunoori/tupl/datastore/redis"
	"github.com/chandanpasunoori/tupl/datastore/sqlite"
	"github.com/chandanpasunoori/tupl/eval"
	"github.com/chandanpasunoori/tupl/internal/workload"
	"github.com/chandanpasunoori/tupl/migrate"
	"github.com/chandanpasunoori/tupl/schema"
	"github.com/chandanpasunoori/tupl/server"
	"github.com/chandanpasunoori/tupl/tuple"
)

var (
	out      = flag.String("out", "", "also write the report to this file")
	checks   = flag.Int("checks", 2000, "distinct checks to ask")
	lookups  = flag.Int("lookups", 50, "users whose documents to look up")
	bulks    = flag.Int("bulks", 5, "bulk checks of 1,000 checks each to ask")
	backends = flag.String("backends", "memory,sqlite,postgres,mongo,redis", "datastores to measure")
	compare  = flag.Bool("compare", true, "time Compare too")
)

func main() {
	flag.Parse()
	if err := run(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, "bench:", err)
		os.Exit(1)
	}
}

// row is one datastore's results.
type row struct {
	name                     string
	load                     time.Duration
	cold, cached             []time.Duration
	bulk                     []time.Duration
	allowed, hitsBefore, hit int
	lookup, firstPage, walk  []time.Duration
	docs, pages              int
	// The server's walk cache over the lookups, and the slowest lookup
	// taken apart: its pages, its first page (a walk and checks), its
	// later pages (checks only) and its walk alone.
	walkHits, walkMisses, walkEvictions int
	slowPages                           int
	slowFirst, slowRest, slowWalk       time.Duration
	err                                 error
}

func run(ctx context.Context) error {
	rels := workload.Generate(workload.Target)
	var rows []*row
	for name := range strings.SplitSeq(*backends, ",") {
		fmt.Fprintf(os.Stderr, "bench: %s\n", name)
		start := time.Now()
		r, err := measure(ctx, name, rels)
		if err != nil {
			// A failure is reported in its row, and the rest still run.
			r = &row{name: name, err: err}
		}
		fmt.Fprintf(os.Stderr, "bench: %s took %s: %s", name, time.Since(start).Round(time.Second), line(r))
		rows = append(rows, r)
	}
	var cmpLine string
	if *compare {
		fmt.Fprintln(os.Stderr, "bench: compare")
		line, err := timeCompare(ctx, rels)
		if err != nil {
			return fmt.Errorf("compare: %w", err)
		}
		cmpLine = line
	}
	report := write(rows, len(rels), cmpLine)
	fmt.Print(report)
	if *out != "" {
		return os.WriteFile(*out, []byte(report), 0o644)
	}
	return nil
}

// open returns an empty store of the named kind, and what to do after.
func open(ctx context.Context, name string) (datastore.Datastore, func(), error) {
	id := fmt.Sprintf("tupl_bench_%d", rand.Uint64())
	switch name {
	case "memory":
		s := memory.New()
		return s, func() { _ = s.Close() }, nil
	case "sqlite":
		dir, err := os.MkdirTemp("", "tupl-bench-")
		if err != nil {
			return nil, nil, err
		}
		s, err := sqlite.Open(filepath.Join(dir, "bench.db"))
		if err != nil {
			return nil, nil, err
		}
		return s, func() { _ = s.Close(); _ = os.RemoveAll(dir) }, nil
	case "postgres":
		dsn := os.Getenv("TUPL_TEST_POSTGRES")
		if dsn == "" {
			return nil, nil, fmt.Errorf("TUPL_TEST_POSTGRES is not set; run make bench")
		}
		admin, err := sql.Open("pgx", dsn)
		if err != nil {
			return nil, nil, err
		}
		if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+id); err != nil {
			return nil, nil, err
		}
		s, err := postgres.Open(ctx, dsn+" search_path="+id)
		if err != nil {
			return nil, nil, err
		}
		return s, func() {
			_ = s.Close()
			_, _ = admin.ExecContext(context.Background(), "DROP SCHEMA "+id+" CASCADE")
			_ = admin.Close()
		}, nil
	case "mongo":
		uri := os.Getenv("TUPL_TEST_MONGO")
		if uri == "" {
			return nil, nil, fmt.Errorf("TUPL_TEST_MONGO is not set; run make bench")
		}
		s, err := mongo.Open(ctx, uri, mongo.WithDatabase(id))
		if err != nil {
			return nil, nil, err
		}
		return s, func() { _ = s.Close() }, nil
	case "redis":
		url := os.Getenv("TUPL_TEST_REDIS")
		if url == "" {
			return nil, nil, fmt.Errorf("TUPL_TEST_REDIS is not set; run make bench")
		}
		s, err := redis.Open(ctx, url, redis.WithPrefix(id))
		if err != nil {
			return nil, nil, err
		}
		return s, func() { _ = s.Close() }, nil
	}
	return nil, nil, fmt.Errorf("unknown datastore %q", name)
}

func measure(ctx context.Context, name string, rels []tuple.Relationship) (*row, error) {
	ds, closeStore, err := open(ctx, name)
	if err != nil {
		return nil, err
	}
	defer closeStore()
	r := &row{name: name}
	start := time.Now()
	if _, err := tupl.New(ds).WriteSchema(ctx, workload.Schema); err != nil {
		return nil, err
	}
	for i := 0; i < len(rels); i += 1000 {
		var ups []datastore.Update
		for _, rel := range rels[i:min(i+1000, len(rels))] {
			ups = append(ups, datastore.Update{Op: datastore.Touch, Rel: rel})
		}
		if _, err := ds.Write(ctx, datastore.WriteRequest{Updates: ups}); err != nil {
			return nil, err
		}
	}
	r.load = time.Since(start)

	srv, err := server.New(ctx, server.Config{Datastore: ds, AllowUnauthenticated: true, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		return nil, err
	}
	sctx, stop := context.WithCancel(ctx)
	defer stop()
	go srv.Run(sctx)
	api := httptest.NewServer(srv.Handler())
	defer api.Close()
	admin := httptest.NewServer(srv.AdminHandler())
	defer admin.Close()
	// A page of a lookup on a slow store can take longer than the
	// client's default 10s.
	c := client.New(api.URL, "", client.WithTimeout(10*time.Minute))

	// The same checks twice: the first time each is cold, the second time
	// it's in the server's cache.
	reqs := make([]tupl.CheckRequest, *checks)
	for i := range reqs {
		u, d := (i*7919)%workload.Target.Users, (i*104729)%workload.Target.Documents
		reqs[i] = tupl.User(fmt.Sprintf("u%d", u)).Can("view").On("document", fmt.Sprintf("d%d", d))
	}
	if r.hitsBefore, err = cacheHits(admin.URL); err != nil {
		return nil, err
	}
	for _, req := range reqs {
		t := time.Now()
		ok, err := c.Check(ctx, req)
		if err != nil {
			return nil, err
		}
		r.cold = append(r.cold, time.Since(t))
		if ok {
			r.allowed++
		}
	}
	hitsCold, err := cacheHits(admin.URL)
	if err != nil {
		return nil, err
	}
	for _, req := range reqs {
		t := time.Now()
		if _, err := c.Check(ctx, req); err != nil {
			return nil, err
		}
		r.cached = append(r.cached, time.Since(t))
	}
	hitsAfter, err := cacheHits(admin.URL)
	if err != nil {
		return nil, err
	}
	if hitsCold != r.hitsBefore {
		return nil, fmt.Errorf("%d of the first checks came from the cache", hitsCold-r.hitsBefore)
	}
	r.hit = hitsAfter - hitsCold

	// Bulk checks of 1,000 other checks each, all cold: none may come from
	// the cache.
	for b := range *bulks {
		batch := make([]tupl.CheckRequest, 1000)
		for i := range batch {
			n := b*len(batch) + i + 1
			u, d := (n*104723+17)%workload.Target.Users, (n*7907+31)%workload.Target.Documents
			batch[i] = tupl.User(fmt.Sprintf("u%d", u)).Can("view").On("document", fmt.Sprintf("d%d", d))
		}
		t := time.Now()
		if _, err := c.CheckAll(ctx, batch...); err != nil {
			return nil, err
		}
		r.bulk = append(r.bulk, time.Since(t))
	}
	if hitsBulk, err := cacheHits(admin.URL); err != nil {
		return nil, err
	} else if hitsBulk != hitsAfter {
		return nil, fmt.Errorf("%d checks of the bulk checks came from the cache", hitsBulk-hitsAfter)
	}

	// Lookups, whole, and their first page; and the walk alone, which
	// every page repeats.
	s, err := schema.Load(workload.Schema)
	if err != nil {
		return nil, err
	}
	head, err := ds.Head(ctx)
	if err != nil {
		return nil, err
	}
	h0, m0, e0, err := walkCache(admin.URL)
	if err != nil {
		return nil, err
	}
	for i := range *lookups {
		sub := tupl.User(fmt.Sprintf("u%d", (i*97)%workload.Target.Users))
		lr := sub.Can("view").All("document")
		t, n := time.Now(), 0
		var first time.Duration
		for _, err := range c.Lookup(ctx, lr) {
			if err != nil {
				return nil, err
			}
			n++
			if n == 1000 {
				first = time.Since(t)
			}
		}
		total := time.Since(t)
		if first == 0 {
			first = total
		}
		r.lookup, r.firstPage = append(r.lookup, total), append(r.firstPage, first)
		r.docs += n
		pages := n/1000 + 1
		r.pages += pages
		t = time.Now()
		var found atomic.Int64
		if err := eval.New(s, ds.At(head), eval.Options{}).Reach(ctx, tuple.Subject(sub), func(tuple.Object, string) { found.Add(1) }); err != nil {
			return nil, err
		}
		walk := time.Since(t)
		r.walk = append(r.walk, walk)
		if total > r.slowFirst+r.slowRest {
			r.slowPages, r.slowFirst, r.slowRest, r.slowWalk = pages, first, total-first, walk
		}
	}
	h1, m1, e1, err := walkCache(admin.URL)
	if err != nil {
		return nil, err
	}
	r.walkHits, r.walkMisses, r.walkEvictions = h1-h0, m1-m0, e1-e0
	// Each lookup walks once, on its first page, and its later pages find
	// that walk in the cache: anything else is a bug, not a slow store.
	if r.walkMisses != *lookups || r.walkHits != r.pages-*lookups {
		return nil, fmt.Errorf("the walk cache missed %d times and hit %d times in %d lookups of %d pages; want %d misses and %d hits",
			r.walkMisses, r.walkHits, *lookups, r.pages, *lookups, r.pages-*lookups)
	}
	return r, nil
}

// cacheHits reads tupl_check_cache_requests_total{outcome="hit"}.
func cacheHits(admin string) (int, error) {
	return counter(admin, `tupl_check_cache_requests_total{outcome="hit"}`)
}

// walkCache reads the walk cache's hits, misses and evictions.
func walkCache(admin string) (hits, misses, evictions int, err error) {
	if hits, err = counter(admin, `tupl_walk_cache_requests_total{outcome="hit"}`); err != nil {
		return
	}
	if misses, err = counter(admin, `tupl_walk_cache_requests_total{outcome="miss"}`); err != nil {
		return
	}
	evictions, err = counter(admin, `tupl_walk_cache_evictions_total`)
	return
}

// counter reads one series from the server's /metrics.
func counter(admin, series string) (int, error) {
	resp, err := httpGet(admin + "/metrics")
	if err != nil {
		return 0, err
	}
	for line := range strings.Lines(resp) {
		if v, ok := strings.CutPrefix(line, series+" "); ok {
			var n float64
			if _, err := fmt.Sscan(v, &n); err != nil {
				return 0, err
			}
			return int(n), nil
		}
	}
	return 0, fmt.Errorf("no %s in /metrics", series)
}

func httpGet(url string) (string, error) {
	resp, err := http.Get(url)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return string(b), err
}

func timeCompare(ctx context.Context, rels []tuple.Relationship) (string, error) {
	a, err := migrate.Snapshot(ctx, "target", workload.Schema, func(yield func(tuple.Relationship, error) bool) {
		for _, r := range rels {
			if !yield(r, nil) {
				return
			}
		}
	})
	if err != nil {
		return "", err
	}
	unbanned := strings.Replace(workload.Schema, "permission view = (viewer + edit + parent->view) - banned", "permission view = viewer + edit + parent->view", 1)
	b, err := a.WithSchema(ctx, "unbanned", unbanned)
	if err != nil {
		return "", err
	}
	var peak atomic.Uint64
	done := make(chan struct{})
	go func() {
		sample := []metrics.Sample{{Name: "/memory/classes/total:bytes"}}
		for {
			metrics.Read(sample)
			if v := sample[0].Value.Uint64(); v > peak.Load() {
				peak.Store(v)
			}
			select {
			case <-done:
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}()
	start := time.Now()
	rep, err := migrate.Compare(ctx, a, b, migrate.CompareOptions{})
	took := time.Since(start)
	close(done)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Compare, the schema against one that no longer subtracts banned users, in memory with %d workers: **%s** for %d subjects; each side allows about %.1f million accesses; %d differ, in %d groups; peak memory of the Go runtime %.1f GB.",
		runtime.GOMAXPROCS(0), took.Round(time.Second), rep.Subjects, float64(rep.AllowedA)/1e6, rep.Differ, len(rep.Groups), float64(peak.Load())/1e9), nil
}

func pct(ds []time.Duration, p int) time.Duration {
	s := slices.Clone(ds)
	slices.Sort(s)
	return s[min(len(s)-1, len(s)*p/100)]
}

func ms(d time.Duration) string {
	switch {
	case d < time.Millisecond:
		return fmt.Sprintf("%.2f ms", float64(d.Microseconds())/1000)
	case d < 100*time.Millisecond:
		return fmt.Sprintf("%.1f ms", float64(d.Microseconds())/1000)
	case d < 10*time.Second:
		return fmt.Sprintf("%.0f ms", float64(d.Microseconds())/1000)
	}
	return fmt.Sprintf("%.1f s", d.Seconds())
}

// line is a row of the table.
func line(r *row) string {
	if r.err != nil {
		return fmt.Sprintf("| %s | failed: %v | | | | | | |\n", r.name, r.err)
	}
	return fmt.Sprintf("| %s | %s | %s / %s | %s / %s | %s / %s | %s / %s | %s / %s | %s / %s |\n", r.name, ms(r.load),
		ms(pct(r.cold, 50)), ms(pct(r.cold, 99)), ms(pct(r.cached, 50)), ms(pct(r.cached, 99)),
		ms(pct(r.bulk, 50)), ms(pct(r.bulk, 99)),
		ms(pct(r.lookup, 50)), ms(pct(r.lookup, 99)), ms(pct(r.firstPage, 50)), ms(pct(r.firstPage, 99)),
		ms(pct(r.walk, 50)), ms(pct(r.walk, 99)))
}

func write(rows []*row, rels int, cmpLine string) string {
	var b strings.Builder
	commit, _ := exec.Command("git", "rev-parse", "--short", "HEAD").Output()
	dirty := ""
	if st, _ := exec.Command("git", "status", "--porcelain", "--untracked-files=no").Output(); len(st) > 0 {
		dirty = " with uncommitted changes"
	}
	model, _ := exec.Command("sysctl", "-n", "machdep.cpu.brand_string").Output()
	mem, _ := exec.Command("sysctl", "-n", "hw.memsize").Output()
	var memGB float64
	_, _ = fmt.Sscan(strings.TrimSpace(string(mem)), &memGB)
	fmt.Fprintf(&b, "Measured %s at commit %s%s, on %s with %d CPUs and %.0f GB, %s/%s, %s.\n\n",
		time.Now().Format("2006-01-02"), strings.TrimSpace(string(commit)), dirty, strings.TrimSpace(string(model)),
		runtime.NumCPU(), memGB/(1<<30), runtime.GOOS, runtime.GOARCH, runtime.Version())
	fmt.Fprintf(&b, "Dataset: internal/workload at the target size, %d relationships: %d users, %d groups, %d folders and %d documents.\n\n",
		rels, workload.Target.Users, workload.Target.Groups, workload.Target.Folders, workload.Target.Documents)
	b.WriteString("| Datastore | Load | Check, cold p50 / p99 | Check, cached p50 / p99 | Bulk check of 1,000, cold p50 / max | Lookup p50 / p99 | First page p50 / p99 | Walk p50 / p99 |\n")
	b.WriteString("| :-- | --: | --: | --: | --: | --: | --: | --: |\n")
	for _, r := range rows {
		b.WriteString(line(r))
	}
	if len(rows) > 0 && rows[0].err == nil {
		r := rows[0]
		fmt.Fprintf(&b, "\nEach check sample is %d checks, %d of them allowed; the second pass took %d of them from the cache. A lookup returned %.0f documents on average, in %.1f pages.\n",
			len(r.cold), r.allowed, r.hit, float64(r.docs)/float64(len(r.lookup)), float64(r.pages)/float64(len(r.lookup)))
	}
	b.WriteString("\nThe server's walk cache over the lookups, and the slowest lookup taken apart: its first page walks and checks, its later pages only check.\n\n")
	b.WriteString("| Datastore | Walk cache hits / misses / evictions | Slowest lookup | Pages | First page | Later pages | Its walk |\n")
	b.WriteString("| :-- | --: | --: | --: | --: | --: | --: |\n")
	for _, r := range rows {
		if r.err != nil {
			continue
		}
		fmt.Fprintf(&b, "| %s | %d / %d / %d | %s | %d | %s | %s | %s |\n", r.name, r.walkHits, r.walkMisses, r.walkEvictions,
			ms(r.slowFirst+r.slowRest), r.slowPages, ms(r.slowFirst), ms(r.slowRest), ms(r.slowWalk))
	}
	if cmpLine != "" {
		b.WriteString("\n" + cmpLine + "\n")
	}
	return b.String()
}
