package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/datastore/memory"
	"github.com/chandanpasunoori/tupl/tuple"
)

// A relationship stays stored for the grace after its expiration, so that a
// replica whose clock runs fast never deletes what another still counts.
func TestSweepGrace(t *testing.T) {
	ctx := context.Background()
	ds := memory.New()
	T := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	r := tuple.MustParse("doc:a#viewer@user:u")
	r.Expiration = tuple.ExpiresAt(T)
	if _, err := ds.Write(ctx, datastore.WriteRequest{Updates: []datastore.Update{{Op: datastore.Touch, Rel: r}}, Now: T.Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	h := start(t, ds, func(c *Config) { c.ExpirySweepInterval, c.ExpirySweepGrace = -1, 30*time.Second })
	stored := func() int {
		head, err := ds.Head(ctx)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, err := range ds.At(head).Query(ctx, datastore.Filter{All: true}, datastore.Page{}) {
			if err != nil {
				t.Fatal(err)
			}
			n++
		}
		return n
	}
	h.srv.sweepAt(ctx, T.Add(15*time.Second))
	if n := stored(); n != 1 {
		t.Fatalf("swept within the grace: %d stored, want 1", n)
	}
	h.srv.sweepAt(ctx, T.Add(30*time.Second+time.Microsecond))
	if n := stored(); n != 0 {
		t.Fatalf("swept after the grace: %d stored, want 0", n)
	}
	m := scrape(t, h)
	for _, want := range []string{"tupl_expired_swept_total 1", "tupl_expiry_sweep_lag_seconds 0",
		"tupl_expiry_sweep_last_success_timestamp_seconds " + strconv.FormatFloat(float64(T.Add(30*time.Second).Unix()), 'g', -1, 64)} {
		if !strings.Contains(m, want+"\n") {
			t.Errorf("no %q in /metrics", want)
		}
	}
}

// behind is a store whose sweep reports expired relationships left over,
// as one stopped by its limit or by failing writes would.
type behind struct {
	datastore.Datastore
	next tuple.Expiration
}

func (b behind) DeleteExpired(context.Context, time.Time, int) (datastore.SweepResult, error) {
	return datastore.SweepResult{Next: b.next}, nil
}

// The lag is how long the oldest relationship left has been due: since its
// expiration plus the grace.
func TestSweepLag(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	ds := behind{Datastore: memory.New(), next: tuple.ExpiresAt(now.Add(-100 * time.Second))}
	h := start(t, ds, func(c *Config) { c.ExpirySweepInterval, c.ExpirySweepGrace = -1, 30*time.Second })
	h.srv.sweepAt(context.Background(), now)
	if m := scrape(t, h); !strings.Contains(m, "tupl_expiry_sweep_lag_seconds 70\n") {
		t.Errorf("lag: want 70 s (100 s ago, less the 30 s grace) in /metrics:\n%s", grep(m, "sweep"))
	}
}

// scrape reads the server's /metrics.
func scrape(t *testing.T, h *harness) string {
	t.Helper()
	admin := httptest.NewServer(h.srv.AdminHandler())
	defer admin.Close()
	resp, err := http.Get(admin.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func grep(s, substr string) string {
	var out []string
	for line := range strings.Lines(s) {
		if strings.Contains(line, substr) {
			out = append(out, strings.TrimSpace(line))
		}
	}
	return strings.Join(out, "\n")
}

// A sweep goes on past one batch until a batch comes back short.
func TestSweepBatches(t *testing.T) {
	ctx := context.Background()
	ds := memory.New()
	T := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	var ups []datastore.Update
	for i := range 1500 {
		r := tuple.MustParse("doc:d" + strconv.Itoa(i) + "#viewer@user:u")
		r.Expiration = tuple.ExpiresAt(T)
		ups = append(ups, datastore.Update{Op: datastore.Touch, Rel: r})
		if len(ups) == 1000 || i == 1499 {
			if _, err := ds.Write(ctx, datastore.WriteRequest{Updates: ups, Now: T.Add(-time.Hour)}); err != nil {
				t.Fatal(err)
			}
			ups = nil
		}
	}
	h := start(t, ds, func(c *Config) { c.ExpirySweepInterval = -1 })
	h.srv.sweepAt(ctx, T.Add(time.Hour))
	if m := scrape(t, h); !strings.Contains(m, "tupl_expired_swept_total 1500\n") {
		t.Errorf("want all 1500 swept:\n%s", grep(m, "swept"))
	}
}

// Run sweeps on its own, every interval.
func TestSweepRuns(t *testing.T) {
	ctx := context.Background()
	ds := memory.New()
	r := tuple.MustParse("doc:a#viewer@user:u")
	r.Expiration = tuple.ExpiresAt(time.Now().Add(50 * time.Millisecond))
	if _, err := ds.Write(ctx, datastore.WriteRequest{Updates: []datastore.Update{{Op: datastore.Touch, Rel: r}}}); err != nil {
		t.Fatal(err)
	}
	h := start(t, ds, func(c *Config) { c.ExpirySweepInterval, c.ExpirySweepGrace = 20*time.Millisecond, -1 })
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if strings.Contains(scrape(t, h), "tupl_expired_swept_total 1\n") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the sweep didn't run within 5 s")
		}
	}
}
