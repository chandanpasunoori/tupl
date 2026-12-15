package migrate

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/chandanpasunoori/tupl/internal/workload"
)

// BenchmarkCompareTarget times Compare at the spec's target size
// (internal/workload): the schema in use against one where documents no
// longer subtract banned users, so that there are differences to explain.
//
//	go test ./migrate -run '^$' -bench CompareTarget -benchtime 1x
func BenchmarkCompareTarget(b *testing.B) {
	ctx := context.Background()
	start := time.Now()
	a, err := Snapshot(ctx, "target", workload.Schema, slicePairs(workload.Generate(workload.Target)))
	if err != nil {
		b.Fatal(err)
	}
	unbanned := strings.Replace(workload.Schema, "permission view = (viewer + edit + parent->view) - banned", "permission view = viewer + edit + parent->view", 1)
	if unbanned == workload.Schema {
		b.Fatal("the schema change didn't apply")
	}
	nb, err := a.WithSchema(ctx, "unbanned", unbanned)
	if err != nil {
		b.Fatal(err)
	}
	b.Logf("loaded %d relationships twice in %s", len(a.rels), time.Since(start).Round(time.Millisecond))
	b.ResetTimer()
	for range b.N {
		start := time.Now()
		rep, err := Compare(ctx, a, nb, CompareOptions{})
		if err != nil {
			b.Fatal(err)
		}
		b.Logf("%d subjects; A allows %d, B allows %d; %d differ in %d groups; %s",
			rep.Subjects, rep.AllowedA, rep.AllowedB, rep.Differ, len(rep.Groups), time.Since(start).Round(time.Millisecond))
	}
}
