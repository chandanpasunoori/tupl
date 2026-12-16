package eval

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/datastore/memory"
	"github.com/chandanpasunoori/tupl/datastore/sqlite"
	"github.com/chandanpasunoori/tupl/internal/workload"
	"github.com/chandanpasunoori/tupl/schema"
	"github.com/chandanpasunoori/tupl/tuple"
)

var (
	targetOnce sync.Once
	targetRels []tuple.Relationship
	targetDS   = map[string]datastore.Datastore{}
)

// loadTarget returns a store of the given kind holding the target-size
// dataset, loaded once per test binary.
func loadTarget(b *testing.B, kind string) datastore.Datastore {
	targetOnce.Do(func() { targetRels = workload.Generate(workload.Target) })
	if ds := targetDS[kind]; ds != nil {
		return ds
	}
	var ds datastore.Datastore
	switch kind {
	case "memory":
		ds = memory.New()
	case "sqlite":
		s, err := sqlite.Open(filepath.Join(b.TempDir(), "target.db"))
		if err != nil {
			b.Fatal(err)
		}
		ds = s
	}
	start := time.Now()
	for i := 0; i < len(targetRels); i += 1000 {
		var ups []datastore.Update
		for _, r := range targetRels[i:min(i+1000, len(targetRels))] {
			ups = append(ups, datastore.Update{Op: datastore.Touch, Rel: r})
		}
		if _, err := ds.Write(context.Background(), datastore.WriteRequest{Updates: ups}); err != nil {
			b.Fatal(err)
		}
	}
	b.Logf("%s: loaded %d relationships in %s", kind, len(targetRels), time.Since(start).Round(time.Millisecond))
	targetDS[kind] = ds
	return ds
}

// BenchmarkLookupTarget times LookupResources at the spec's target size
// (internal/workload): every document a user can view, read in pages of
// 1000 as a client reads them, for users spread over the dataset. It
// reports the median and the 99th percentile of one whole lookup.
//
//	go test ./eval -run '^$' -bench LookupTarget -benchtime 50x
func BenchmarkLookupTarget(b *testing.B) {
	s, err := schema.Load(workload.Schema)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	for _, kind := range []string{"memory", "sqlite"} {
		b.Run(kind, func(b *testing.B) {
			ds := loadTarget(b, kind)
			head, err := ds.Head(ctx)
			if err != nil {
				b.Fatal(err)
			}
			reader := ds.At(head)
			var times []time.Duration
			found := 0
			b.ResetTimer()
			for i := range b.N {
				sub := tuple.Subject{Type: "user", ID: fmt.Sprintf("u%d", (i*97)%workload.Target.Users)}
				start := time.Now()
				after := ""
				for {
					ids, next, err := New(s, reader, Options{}).LookupResources(ctx, "document", "view", sub, after, 1000)
					if err != nil {
						b.Fatal(err)
					}
					found += len(ids)
					if next == "" {
						break
					}
					after = next
				}
				times = append(times, time.Since(start))
			}
			b.StopTimer()
			slices.Sort(times)
			ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
			b.ReportMetric(ms(times[len(times)/2]), "p50-ms")
			b.ReportMetric(ms(times[min(len(times)-1, len(times)*99/100)]), "p99-ms")
			b.ReportMetric(float64(found)/float64(b.N), "docs/lookup")
		})
	}
}

// BenchmarkLookupSubjectsTarget lists who can view a document at the
// target size, in pages of 1000: with the forward walk ("walk"), and as it
// was done before, checking every user the store mentions ("known"), to
// show what the walk saves. Both must find the same users.
func BenchmarkLookupSubjectsTarget(b *testing.B) {
	s, err := schema.Load(workload.Schema)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	for _, how := range []string{"walk", "known"} {
		b.Run("memory/"+how, func(b *testing.B) {
			ds := loadTarget(b, "memory")
			head, err := ds.Head(ctx)
			if err != nil {
				b.Fatal(err)
			}
			reader := ds.At(head)
			var times []time.Duration
			found := 0
			b.ResetTimer()
			for i := range b.N {
				res := tuple.Object{Type: "document", ID: fmt.Sprintf("d%d", (i*7919)%workload.Target.Documents)}
				start := time.Now()
				ev := New(s, reader, Options{})
				if how == "walk" {
					for after := ""; ; {
						ids, next, err := ev.LookupSubjects(ctx, res, "view", "user", after, 1000)
						if err != nil {
							b.Fatal(err)
						}
						found += len(ids)
						if next == "" {
							break
						}
						after = next
					}
				} else {
					known, err := ev.KnownSubjects(ctx, "user")
					if err != nil {
						b.Fatal(err)
					}
					for _, id := range known {
						r, err := ev.Check(ctx, Request{Resource: res, Permission: "view", Subject: tuple.Subject{Type: "user", ID: id}})
						if err != nil {
							b.Fatal(err)
						}
						if r == Allowed {
							found++
						}
					}
				}
				times = append(times, time.Since(start))
			}
			b.StopTimer()
			slices.Sort(times)
			ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
			b.ReportMetric(ms(times[len(times)/2]), "p50-ms")
			b.ReportMetric(ms(times[min(len(times)-1, len(times)*99/100)]), "p99-ms")
			b.ReportMetric(float64(found)/float64(b.N), "users/lookup")
		})
	}
}
