package memory

import (
	"sync"
	"testing"
	"time"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/datastore/conformance"
)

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

func BenchmarkConformance(b *testing.B) {
	conformance.Bench(b, conformance.Backend{Open: func(testing.TB) datastore.Datastore { return New() }})
}

func TestConformance(t *testing.T) {
	clocks := map[datastore.Datastore]*clock{}
	var mu sync.Mutex
	conformance.Run(t, conformance.Backend{
		Open: func(t testing.TB) datastore.Datastore {
			c := &clock{now: time.Unix(1_000_000, 0)}
			s := New(WithClock(c.Now), WithRetention(time.Minute))
			mu.Lock()
			clocks[s] = c
			mu.Unlock()
			return s
		},
		Expire: func(t testing.TB, ds datastore.Datastore) {
			mu.Lock()
			c := clocks[ds]
			mu.Unlock()
			c.advance(2 * time.Minute)
			ds.(*Store).Compact()
		},
	})
}
