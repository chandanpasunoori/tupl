// Package mongo is a datastore on MongoDB, for apps already running it. It
// needs a replica set (a single node is enough): writes are transactions and
// reads use snapshot read concern.
//
// Each version of a relationship is one document. Its _id is the
// relationship's key, a space and the creating revision in 16 hex digits.
// A space sorts below every character of a key, so the versions of one
// relationship are one contiguous _id range, and an exact lookup is an _id
// index scan.
package mongo

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	mdb "go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/tuple"
)

const live = math.MaxInt64

// Option configures a Store.
type Option func(*config)

type config struct {
	database  string
	retention time.Duration
	now       func() time.Time
	poll      time.Duration
	timeout   time.Duration
	log       *slog.Logger
	monitor   *event.CommandMonitor // tests watch the commands sent
}

// WithDatabase sets the database. Default "tupl".
func WithDatabase(name string) Option { return func(c *config) { c.database = name } }

// WithRetention sets how long a superseded revision stays readable. Default
// one hour.
func WithRetention(d time.Duration) Option { return func(c *config) { c.retention = d } }

// WithClock sets the clock used for retention, instead of the server's. For
// tests.
func WithClock(now func() time.Time) Option { return func(c *config) { c.now = now } }

// WithPollInterval sets how often Watch polls when the change stream is
// quiet. Default 1s.
func WithPollInterval(d time.Duration) Option { return func(c *config) { c.poll = d } }

// WithTimeout bounds every operation, including a transaction's retries.
// Default 30s.
func WithTimeout(d time.Duration) Option { return func(c *config) { c.timeout = d } }

// WithLogger sets where background failures are logged. Default slog.Default().
func WithLogger(l *slog.Logger) Option { return func(c *config) { c.log = l } }

// Store is a MongoDB Datastore.
type Store struct {
	cfg      config
	client   *mdb.Client
	rels     *mdb.Collection
	relsSnap *mdb.Collection // snapshot read concern
	revs     *mdb.Collection
	schemas  *mdb.Collection
	meta     *mdb.Collection

	mu          sync.Mutex
	closed      bool
	notify      chan struct{}
	lastCompact time.Time
	compacting  bool
	background  sync.WaitGroup
	stopWatch   context.CancelFunc
	sweepHook   func() // tests: runs between a sweep's read and its transaction
}

var _ datastore.Datastore = (*Store)(nil)

// relDoc is one version of a relationship.
type relDoc struct {
	ID string `bson:"_id"`
	RT string `bson:"rt"`
	RI string `bson:"ri"`
	RL string `bson:"rl"`
	ST string `bson:"st"`
	SI string `bson:"si"`
	SR string `bson:"sr"`
	C  int64  `bson:"c"`
	D  int64  `bson:"d"`
	// X is the expiration in microseconds, absent for none.
	X int64 `bson:"x,omitempty"`
	// K is the caveat's name and KC its stored context, canonical JSON;
	// each absent for none.
	K  string `bson:"k,omitempty"`
	KC string `bson:"kc,omitempty"`
}

func (d relDoc) rel() tuple.Relationship {
	return tuple.Relationship{
		Resource: tuple.Object{Type: d.RT, ID: d.RI}, Relation: d.RL,
		Subject:    tuple.Subject{Type: d.ST, ID: d.SI, Relation: d.SR},
		Expiration: tuple.Expiration(d.X),
		Caveat:     tuple.Caveat{Name: d.K, Context: d.KC},
	}
}

// unexpired matches a version that hasn't expired at now: one without an
// expiration, or with one after now. $not also matches a missing field.
func unexpired(now time.Time) bson.E {
	return bson.E{Key: "x", Value: bson.D{{Key: "$not", Value: bson.D{{Key: "$lte", Value: now.UnixMicro()}}}}}
}

func (d relDoc) key() string {
	k, _, _ := strings.Cut(d.ID, " ")
	return k
}

func versionID(key string, created datastore.Revision) string {
	return fmt.Sprintf("%s %016x", key, uint64(created))
}

// Every version of key has an _id in [key+" ", key+"!").
func keyRange(key string) bson.D {
	return bson.D{{Key: "$gte", Value: key + " "}, {Key: "$lt", Value: key + "!"}}
}

// Open connects to uri, which must name a replica set, and creates the
// collections and indexes if they don't exist.
func Open(ctx context.Context, uri string, opts ...Option) (*Store, error) {
	cfg := config{database: "tupl", retention: time.Hour, poll: time.Second, timeout: 30 * time.Second, log: slog.Default()}
	for _, o := range opts {
		o(&cfg)
	}
	copts := options.Client().ApplyURI(uri).SetTimeout(cfg.timeout)
	if cfg.monitor != nil {
		copts.SetMonitor(cfg.monitor)
	}
	client, err := mdb.Connect(copts)
	if err != nil {
		return nil, fmt.Errorf("mongo: %w", err)
	}
	db := client.Database(cfg.database)
	s := &Store{
		cfg:      cfg,
		client:   client,
		rels:     db.Collection("relationships"),
		relsSnap: db.Collection("relationships", options.Collection().SetReadConcern(readconcern.Snapshot())),
		revs:     db.Collection("revisions"),
		schemas:  db.Collection("schemas"),
		meta:     db.Collection("meta"),
		notify:   make(chan struct{}),
	}
	if err := s.setup(ctx); err != nil {
		_ = client.Disconnect(context.Background())
		return nil, err
	}
	watchCtx, stop := context.WithCancel(context.Background())
	s.stopWatch = stop
	s.background.Go(func() { s.follow(watchCtx) })
	return s, nil
}

func (s *Store) setup(ctx context.Context) error {
	idx := func(keys ...string) mdb.IndexModel {
		var d bson.D
		for _, k := range keys {
			d = append(d, bson.E{Key: k, Value: 1})
		}
		return mdb.IndexModel{Keys: d}
	}
	if _, err := s.rels.Indexes().CreateMany(ctx, []mdb.IndexModel{
		idx("rt", "ri", "rl", "st", "sr", "si", "d"),
		idx("st", "si", "rt", "d"),
		idx("c"),
		idx("d"),
		// The live versions that expire, by expiration, for the sweep.
		{Keys: bson.D{{Key: "x", Value: 1}}, Options: options.Index().SetName("x_live").
			SetPartialFilterExpression(bson.D{{Key: "x", Value: bson.D{{Key: "$gt", Value: 0}}}, {Key: "d", Value: int64(live)}})},
	}); err != nil {
		return fmt.Errorf("mongo: create indexes: %w", err)
	}
	for _, doc := range []bson.D{
		{{Key: "_id", Value: "head"}, {Key: "rev", Value: int64(0)}, {Key: "oldest", Value: int64(0)}},
		{{Key: "_id", Value: "id"}, {Key: "value", Value: rand.Text()}},
	} {
		// Concurrent first opens race to insert; whoever loses sees the
		// winner's document.
		_, err := s.meta.UpdateOne(ctx, bson.D{{Key: "_id", Value: doc[0].Value}},
			bson.D{{Key: "$setOnInsert", Value: doc[1:]}}, options.UpdateOne().SetUpsert(true))
		if err != nil && !mdb.IsDuplicateKeyError(err) {
			return fmt.Errorf("mongo: initialise: %w", err)
		}
	}
	return nil
}

func (s *Store) open(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return datastore.ErrClosed
	}
	return nil
}

type headDoc struct {
	Rev    int64 `bson:"rev"`
	Oldest int64 `bson:"oldest"`
}

// Head returns the latest revision.
func (s *Store) Head(ctx context.Context) (datastore.Revision, error) {
	if err := s.open(ctx); err != nil {
		return 0, err
	}
	var h headDoc
	if err := s.meta.FindOne(ctx, bson.D{{Key: "_id", Value: "head"}}).Decode(&h); err != nil {
		return 0, err
	}
	return datastore.Revision(h.Rev), nil
}

// ID returns the id made when the database was set up.
func (s *Store) ID(ctx context.Context) (string, error) {
	if err := s.open(ctx); err != nil {
		return "", err
	}
	var d struct {
		Value string `bson:"value"`
	}
	err := s.meta.FindOne(ctx, bson.D{{Key: "_id", Value: "id"}}).Decode(&d)
	return d.Value, err
}

// At returns a reader pinned to rev.
func (s *Store) At(rev datastore.Revision) datastore.Reader { return &reader{s: s, rev: rev} }

type reader struct {
	s   *Store
	rev datastore.Revision
}

func (r *reader) Revision() datastore.Revision { return r.rev }

func readable(rev datastore.Revision, h headDoc) error {
	if int64(rev) > h.Rev || int64(rev) < h.Oldest {
		return fmt.Errorf("%w: revision %d (readable: %d to %d)", datastore.ErrRevisionUnavailable, rev, h.Oldest, h.Rev)
	}
	return nil
}

// match turns a valid filter into a query on relationship documents.
func match(f datastore.Filter) bson.D {
	if f.All {
		return bson.D{}
	}
	if sub := f.Subject; f.ResourceType != "" && f.ResourceID != "" && f.Relation != "" && sub != nil && sub.ID != "" && sub.Relation != nil {
		key := tuple.Relationship{
			Resource: tuple.Object{Type: f.ResourceType, ID: f.ResourceID}, Relation: f.Relation,
			Subject: tuple.Subject{Type: sub.Type, ID: sub.ID, Relation: *sub.Relation},
		}.String()
		return bson.D{{Key: "_id", Value: keyRange(key)}}
	}
	var q bson.D
	add := func(k string, v any) { q = append(q, bson.E{Key: k, Value: v}) }
	if f.ResourceType != "" {
		add("rt", f.ResourceType)
	}
	if f.ResourceID != "" {
		add("ri", f.ResourceID)
	}
	if f.Relation != "" {
		add("rl", f.Relation)
	}
	if sub := f.Subject; sub != nil {
		add("st", sub.Type)
		switch {
		case sub.ID != "":
			add("si", sub.ID)
		case sub.NonWildcard:
			add("si", bson.D{{Key: "$ne", Value: tuple.Wildcard}})
		}
		if sub.Relation != nil {
			add("sr", *sub.Relation)
		}
	}
	return q
}

// visibleAt restricts a query to the versions that exist at rev.
func visibleAt(q bson.D, rev datastore.Revision) bson.D {
	return append(slices.Clone(q),
		bson.E{Key: "c", Value: bson.D{{Key: "$lte", Value: int64(rev)}}},
		bson.E{Key: "d", Value: bson.D{{Key: "$gt", Value: int64(rev)}}})
}

const queryBatch = 1000

// readPipeline is one batch of a read at rev. The head document comes from
// the same aggregation, read at the same snapshot, so a page and the range
// it is checked against always agree.
func readPipeline(f datastore.Filter, rev datastore.Revision, after string, n int) mdb.Pipeline {
	q := visibleAt(match(f), rev)
	if after != "" {
		// Past every version of the after relationship. An exact filter has
		// its own _id range, so the two are combined with $and.
		q = bson.D{{Key: "$and", Value: bson.A{q, bson.D{{Key: "_id", Value: bson.D{{Key: "$gte", Value: after + "!"}}}}}}}
	}
	return mdb.Pipeline{
		{{Key: "$match", Value: q}},
		{{Key: "$sort", Value: bson.D{{Key: "_id", Value: 1}}}},
		{{Key: "$limit", Value: n}},
		{{Key: "$unionWith", Value: headUnion}},
	}
}

// eachRead is one aggregation of a batched read, and the index it is told
// to use, by name, or "" for the planner to choose.
type eachRead struct {
	pipe mdb.Pipeline
	hint string
}

// maxOneOr is how many clauses a batched read sends as one $or. A batch with
// more is sent as one aggregation for each index, told to use it: the
// planner plans every branch of a big $or against every index, which took
// 2 s for the 4,000 branches of a bulk check's hop on 100,000
// relationships, against 35 ms told to use _id.
const maxOneOr = 16

const (
	idIndex       = "_id_"
	resourceIndex = "rt_1_ri_1_rl_1_st_1_sr_1_si_1_d_1"
	subjectIndex  = "st_1_si_1_rt_1_d_1"
)

// eachReads reads, at rev, every version that matches a filter of a batch
// from datastore.Coalesce, and the head document: in one aggregation when
// the batch has few clauses, else in one for each index. The filters of a
// shape share one clause, with their resource or subject ids in $in. They
// don't sort, and read does: an $or sorted by _id leads the planner to walk
// the _id index rather than search each clause's own.
func eachReads(batch []datastore.Shape, rev datastore.Revision) []eachRead {
	clauses := map[string]bson.A{}
	var order []string
	for _, s := range batch {
		q, idx := clause(s)
		if len(batch) <= maxOneOr {
			idx = ""
		}
		if _, ok := clauses[idx]; !ok {
			order = append(order, idx)
		}
		clauses[idx] = append(clauses[idx], q)
	}
	out := make([]eachRead, len(order))
	for i, idx := range order {
		out[i] = eachRead{pipe: mdb.Pipeline{
			{{Key: "$match", Value: visibleAt(bson.D{{Key: "$or", Value: clauses[idx]}}, rev)}},
			{{Key: "$unionWith", Value: headUnion}},
		}, hint: idx}
	}
	return out
}

// clause is a shape's $or clause, and the index that serves it: _id for one
// relationship, the resource index for resource ids, the subject index for
// subject ids, else none in particular.
func clause(s datastore.Shape) (bson.D, string) {
	f, q := s.Filter, match(s.Filter)
	if len(q) == 1 && q[0].Key == "_id" {
		return q, idIndex
	}
	if len(s.IDs) > 0 {
		key := "ri"
		if s.BySubject {
			key = "si"
		}
		q = append(q, bson.E{Key: key, Value: bson.D{{Key: "$in", Value: s.IDs}}})
	}
	switch {
	case f.ResourceID != "" || len(s.IDs) > 0 && !s.BySubject:
		return q, resourceIndex
	case f.Subject != nil && f.Subject.ID != "" || len(s.IDs) > 0 && s.BySubject:
		return q, subjectIndex
	}
	return q, ""
}

var headUnion = bson.D{
	{Key: "coll", Value: "meta"},
	{Key: "pipeline", Value: bson.A{bson.D{{Key: "$match", Value: bson.D{{Key: "_id", Value: "head"}}}}}},
}

func (r *reader) Query(ctx context.Context, f datastore.Filter, p datastore.Page) iter.Seq2[tuple.Relationship, error] {
	return func(yield func(tuple.Relationship, error) bool) {
		fail := func(err error) { yield(tuple.Relationship{}, err) }
		if err := r.s.open(ctx); err != nil {
			fail(err)
			return
		}
		if err := f.Validate(); err != nil {
			fail(err)
			return
		}
		if p.Limit < 0 {
			fail(datastore.Invalid("negative limit"))
			return
		}
		after, left := p.After, p.Limit
		for {
			n := queryBatch
			if p.Limit > 0 {
				n = min(n, left)
			}
			batch, err := r.batch(ctx, f, after, n)
			if err != nil {
				fail(err)
				return
			}
			for _, d := range batch {
				if !yield(d.rel(), nil) {
					return
				}
			}
			if len(batch) < n {
				return
			}
			after = batch[len(batch)-1].key()
			if p.Limit > 0 {
				if left -= len(batch); left == 0 {
					return
				}
			}
		}
	}
}

// eachSize is how many filters one aggregation of a batched read asks for.
const eachSize = 4000

// QueryEach reads for every filter in fs with as few aggregations as it
// can: filters that differ only in their resource or subject ids share a
// clause, with the ids in $in, eachSize filters to a batch, and a batch of
// many clauses is one aggregation per index (eachReads). An aggregation's
// cursor reads at one snapshot to its end, which the driver fetches in
// batches.
func (r *reader) QueryEach(ctx context.Context, fs []datastore.Filter) ([][]tuple.Relationship, error) {
	if err := r.s.open(ctx); err != nil {
		return nil, err
	}
	if err := datastore.ValidateEach(fs); err != nil {
		return nil, err
	}
	batches := datastore.Coalesce(fs, eachSize)
	var all []relDoc
	reads := 0
	for _, b := range batches {
		for _, e := range eachReads(b, r.rev) {
			docs, err := r.readHinted(ctx, e.pipe, e.hint)
			if err != nil {
				return nil, err
			}
			all = append(all, docs...)
			reads++
		}
	}
	if reads > 1 {
		// Two aggregations may both find a version that matches filters of
		// each.
		slices.SortFunc(all, func(a, b relDoc) int { return strings.Compare(a.ID, b.ID) })
		all = slices.CompactFunc(all, func(a, b relDoc) bool { return a.ID == b.ID })
	}
	rels := make([]tuple.Relationship, len(all))
	for i, d := range all {
		rels[i] = d.rel()
	}
	return datastore.Split(fs, rels), nil
}

func (r *reader) batch(ctx context.Context, f datastore.Filter, after string, n int) ([]relDoc, error) {
	return r.read(ctx, readPipeline(f, r.rev, after, n))
}

// read runs a pipeline that ends with the head document, checks the
// reader's revision against it, and returns the versions in key order.
func (r *reader) read(ctx context.Context, pipe mdb.Pipeline) ([]relDoc, error) {
	return r.readHinted(ctx, pipe, "")
}

// readHinted is read, telling the planner to use the index named hint, if
// any.
func (r *reader) readHinted(ctx context.Context, pipe mdb.Pipeline, hint string) ([]relDoc, error) {
	o := options.Aggregate()
	if hint != "" {
		o.SetHint(hint)
	}
	cur, err := r.s.relsSnap.Aggregate(ctx, pipe, o)
	if err != nil {
		return nil, err
	}
	defer func() { _ = cur.Close(ctx) }()
	var out []relDoc
	var head *headDoc
	for cur.Next(ctx) {
		if id, _ := cur.Current.Lookup("_id").StringValueOK(); id == "head" {
			var h headDoc
			if err := cur.Decode(&h); err != nil {
				return nil, err
			}
			head = &h
			continue
		}
		var d relDoc
		if err := cur.Decode(&d); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	if err := cur.Err(); err != nil {
		return nil, err
	}
	if head == nil {
		return nil, errors.New("mongo: the head document is missing")
	}
	if err := readable(r.rev, *head); err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b relDoc) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

func (r *reader) Schema(ctx context.Context) (datastore.StoredSchema, error) {
	if err := r.s.open(ctx); err != nil {
		return datastore.StoredSchema{}, err
	}
	snap := r.s.schemas.Database().Collection("schemas", options.Collection().SetReadConcern(readconcern.Snapshot()))
	cur, err := snap.Aggregate(ctx, mdb.Pipeline{
		{{Key: "$match", Value: bson.D{{Key: "_id", Value: bson.D{{Key: "$lte", Value: int64(r.rev)}}}}}},
		{{Key: "$sort", Value: bson.D{{Key: "_id", Value: -1}}}},
		{{Key: "$limit", Value: 1}},
		{{Key: "$unionWith", Value: headUnion}},
	})
	if err != nil {
		return datastore.StoredSchema{}, err
	}
	defer func() { _ = cur.Close(ctx) }()
	var out datastore.StoredSchema
	var head *headDoc
	for cur.Next(ctx) {
		if id, ok := cur.Current.Lookup("_id").StringValueOK(); ok && id == "head" {
			var h headDoc
			if err := cur.Decode(&h); err != nil {
				return datastore.StoredSchema{}, err
			}
			head = &h
			continue
		}
		var d struct {
			Rev  int64  `bson:"_id"`
			Text string `bson:"text"`
		}
		if err := cur.Decode(&d); err != nil {
			return datastore.StoredSchema{}, err
		}
		out = datastore.StoredSchema{Text: d.Text, Revision: datastore.Revision(d.Rev)}
	}
	if err := cur.Err(); err != nil {
		return datastore.StoredSchema{}, err
	}
	if head == nil {
		return datastore.StoredSchema{}, errors.New("mongo: the head document is missing")
	}
	if err := readable(r.rev, *head); err != nil {
		return datastore.StoredSchema{}, err
	}
	return out, nil
}
