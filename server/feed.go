package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"example.com/zbar/datastore"
	zbarv1 "example.com/zbar/gen/zbar/v1"
)

// feed follows the store's changes. seen is the newest revision delivered
// by Watch; freshAt is when seen was last confirmed to be the head.
type feed struct {
	ds       datastore.Datastore
	maxStale time.Duration
	log      *slog.Logger
	metrics  *metrics
	reset    func()
	now      func() time.Time

	mu      sync.Mutex
	seen    datastore.Revision
	freshAt time.Time
}

func newFeed(ds datastore.Datastore, maxStale time.Duration, log *slog.Logger, m *metrics, reset func()) *feed {
	return &feed{ds: ds, maxStale: maxStale, log: log, metrics: m, reset: reset, now: time.Now}
}

// run watches the store until ctx is done. When the watch fails, the view
// may be stale: the cache is flushed and the feed starts again from the head.
func (f *feed) run(ctx context.Context) {
	go f.confirm(ctx)
	for ctx.Err() == nil {
		head, err := f.ds.Head(ctx)
		if err != nil {
			f.failed(ctx, err)
			continue
		}
		f.advance(head, true)
		for c, err := range f.ds.Watch(ctx, head) {
			if err != nil {
				if ctx.Err() == nil {
					f.failed(ctx, err)
				}
				break
			}
			f.advance(c.Revision, false)
		}
	}
}

func (f *feed) failed(ctx context.Context, err error) {
	f.log.Warn("change feed interrupted; flushing the cache", "error", err)
	f.metrics.feedResets.Inc()
	f.reset()
	select {
	case <-ctx.Done():
	case <-time.After(250 * time.Millisecond):
	}
}

// confirm checks the head regularly; when the feed has caught up with it,
// the feed counts as fresh.
func (f *feed) confirm(ctx context.Context) {
	t := time.NewTicker(max(f.maxStale/4, 10*time.Millisecond))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		head, err := f.ds.Head(ctx)
		if err != nil {
			continue
		}
		f.mu.Lock()
		if head <= f.seen {
			f.freshAt = f.now()
		}
		f.mu.Unlock()
	}
}

func (f *feed) advance(rev datastore.Revision, fresh bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if rev > f.seen {
		f.seen = rev
		f.metrics.feedRevision.Set(float64(rev))
	}
	if fresh {
		f.freshAt = f.now()
	}
}

// current returns the revision for a minimize_latency read: the newest one
// the feed has seen, if the feed was confirmed current within max staleness,
// or else the head.
func (f *feed) current(ctx context.Context) (datastore.Revision, error) {
	f.mu.Lock()
	seen, fresh := f.seen, !f.freshAt.IsZero() && f.now().Sub(f.freshAt) <= f.maxStale
	f.mu.Unlock()
	if fresh {
		return seen, nil
	}
	head, err := f.ds.Head(ctx)
	if err != nil {
		return 0, err
	}
	f.advance(head, false)
	return head, nil
}

// errFutureToken marks a token for a revision the store hasn't reached.
var errFutureToken = errors.New("revision token is newer than the store's head")

// resolve picks the revision a read uses.
func (s *Server) resolve(ctx context.Context, c *zbarv1.Consistency) (datastore.Revision, error) {
	checkToken := func(tok string) (datastore.Revision, error) {
		rev, err := s.tokens.decode(tok)
		if err != nil {
			return 0, err
		}
		if s.feed.seenAtLeast(rev) {
			return rev, nil
		}
		head, err := s.cfg.Datastore.Head(ctx)
		if err != nil {
			return 0, err
		}
		if rev > head {
			return 0, fmt.Errorf("%w: it may be forged or from another store", errFutureToken)
		}
		return rev, nil
	}
	switch r := c.GetRequirement().(type) {
	case *zbarv1.Consistency_FullyConsistent:
		return s.cfg.Datastore.Head(ctx)
	case *zbarv1.Consistency_AtExactSnapshot:
		rev, err := checkToken(r.AtExactSnapshot)
		if err != nil {
			return 0, err
		}
		// Check the history even when a cached answer exists, so the same
		// request gets the same outcome either way.
		if _, err := s.cfg.Datastore.At(rev).Schema(ctx); err != nil {
			return 0, err
		}
		return rev, nil
	case *zbarv1.Consistency_AtLeastAsFresh:
		rev, err := checkToken(r.AtLeastAsFresh)
		if err != nil {
			return 0, err
		}
		cur, err := s.feed.current(ctx)
		if err != nil {
			return 0, err
		}
		return max(rev, cur), nil
	}
	return s.feed.current(ctx)
}

func (f *feed) seenAtLeast(rev datastore.Revision) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return rev <= f.seen
}
