package redis

import (
	"context"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/tuple"
)

// The x index only suggests what to sweep: an entry that went stale, here
// one left at the old expiration of a relationship a Touch refreshed, must
// not get it deleted, and the sweep puts the entry right.
func TestSweepTrustsVersionsNotTheIndex(t *testing.T) {
	ctx := context.Background()
	url, prefix := freshPrefix(t)
	s := open(t, url, WithPrefix(prefix))
	defer func() { _ = s.Close() }()
	base := time.Now().UTC().Truncate(time.Second)
	old, refreshed := tuple.MustParse("doc:a#viewer@user:u"), tuple.MustParse("doc:a#viewer@user:u")
	old.Expiration, refreshed.Expiration = tuple.ExpiresAt(base.Add(time.Hour)), tuple.ExpiresAt(base.Add(3*time.Hour))
	for _, r := range []tuple.Relationship{old, refreshed} {
		if _, err := s.Write(ctx, datastore.WriteRequest{Updates: []datastore.Update{{Op: datastore.Touch, Rel: r}}, Now: base}); err != nil {
			t.Fatal(err)
		}
	}
	index := s.keys[0] + "x"
	if err := s.client.ZAdd(ctx, index, goredis.Z{Score: float64(old.Expiration), Member: old.String()}).Err(); err != nil {
		t.Fatal(err)
	}
	res, err := s.DeleteExpired(ctx, base.Add(2*time.Hour), 10)
	if err != nil || res.Count != 0 || res.Next != refreshed.Expiration {
		t.Fatalf("sweep: %+v, %v; want nothing deleted and next %v", res, err, refreshed.Expiration)
	}
	score, err := s.client.ZScore(ctx, index, old.String()).Result()
	if err != nil || int64(score) != int64(refreshed.Expiration) {
		t.Fatalf("the index entry is %v, %v; want it put right at %d", score, err, refreshed.Expiration)
	}
	for r, err := range s.At(res.Revision).Query(ctx, datastore.Filter{All: true}, datastore.Page{}) {
		if err != nil || r != refreshed {
			t.Fatalf("stored: %v, %v; want %s", r.Full(), err, refreshed.Full())
		}
	}
}
