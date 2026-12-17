package server

import (
	"context"
	"fmt"
	"iter"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/datastore/memory"
	tuplv1 "github.com/chandanpasunoori/tupl/gen/tupl/v1"
	"github.com/chandanpasunoori/tupl/tuple"
)

// countingStore is a datastore whose readers read several filters at once,
// one at a time underneath, and count the round trips a store would make.
type countingStore struct {
	datastore.Datastore
	trips atomic.Int64
}

func (s *countingStore) At(rev datastore.Revision) datastore.Reader {
	return &countingReader{Reader: s.Datastore.At(rev), s: s}
}

type countingReader struct {
	datastore.Reader
	s *countingStore
}

func (r *countingReader) Query(ctx context.Context, f datastore.Filter, p datastore.Page) iter.Seq2[tuple.Relationship, error] {
	r.s.trips.Add(1)
	return r.Reader.Query(ctx, f, p)
}

func (r *countingReader) QueryEach(ctx context.Context, fs []datastore.Filter) ([][]tuple.Relationship, error) {
	r.s.trips.Add(1)
	return datastore.QueryOneByOne(ctx, r.Reader, fs)
}

// A BulkCheck prefetches what the checks it doesn't find in the cache will
// read, so 150 checks take a few round trips; each check still has its own
// evaluator, so each answer goes into the cache, and the same BulkCheck
// again reads nothing. The answers are a plain check's.
func TestBulkCheckPrefetches(t *testing.T) {
	ctx := context.Background()
	rels := []string{"team:t1#member@team:t0#member", "team:t2#member@team:t1#member"}
	for u := range 5 {
		rels = append(rels, fmt.Sprintf("team:t%d#member@user:u%d", u%3, u))
	}
	for i := range 30 {
		d := fmt.Sprintf("document:d%02d", i)
		rels = append(rels, fmt.Sprintf("%s#viewer@team:t%d#member", d, i%3), fmt.Sprintf("%s#owner@user:u%d", d, i%5))
		if i%7 == 0 {
			rels = append(rels, fmt.Sprintf("%s#banned@user:u%d", d, i%5))
		}
	}
	store := &countingStore{Datastore: memory.New()}
	// No decision log: a logged line's explanation reads the store too.
	h := start(t, store, func(c *Config) { c.Decisions = nil })
	tok := h.setup(rels...)
	plain := start(t, memory.New(), nil)
	ptok := plain.setup(rels...)

	var items []*tuplv1.BulkCheckItem
	for i := range 30 {
		for u := range 5 {
			items = append(items, &tuplv1.BulkCheckItem{Resource: obj("document", fmt.Sprintf("d%02d", i)), Permission: "view", Subject: sub(fmt.Sprintf("user:u%d", u))})
		}
	}
	bulk := func() ([]*tuplv1.BulkCheckResult, int64) {
		t.Helper()
		before := store.trips.Load()
		resp, err := h.as(ScopeCheck).perms.BulkCheck(ctx, connect.NewRequest(&tuplv1.BulkCheckRequest{Items: items, Consistency: fresh(tok)}))
		if err != nil {
			t.Fatal(err)
		}
		return resp.Msg.GetResults(), store.trips.Load() - before
	}
	got, trips := bulk()
	allowed := 0
	for i, it := range items {
		req := &tuplv1.CheckRequest{Resource: it.GetResource(), Permission: it.GetPermission(), Subject: it.GetSubject(), Consistency: fresh(ptok)}
		want, err := plain.as(ScopeCheck).perms.Check(ctx, connect.NewRequest(req))
		if err != nil {
			t.Fatal(err)
		}
		if got[i].GetAllowed() != want.Msg.GetAllowed() || got[i].GetResult() != want.Msg.GetResult() || got[i].GetError() != nil {
			t.Errorf("item %d: got %+v, want %+v", i, got[i], want.Msg)
		}
		if want.Msg.GetAllowed() {
			allowed++
		}
	}
	t.Logf("%d checks, %d allowed, in %d round trips", len(items), allowed, trips)
	if trips > 8 || allowed == 0 || allowed == len(items) {
		t.Errorf("%d checks took %d round trips; %d allowed", len(items), trips, allowed)
	}
	if again, trips := bulk(); trips != 0 || len(again) != len(items) {
		t.Errorf("the same bulk check again read the store %d times", trips)
	}
}
