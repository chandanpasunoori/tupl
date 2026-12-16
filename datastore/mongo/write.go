package mongo

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	mdb "go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/tuple"
)

// errUnchanged aborts a transaction that changed nothing.
var errUnchanged = errors.New("unchanged")

// txn runs fn in a transaction. Every write transaction first increments the
// head document, so concurrent writers conflict and the driver retries all
// but one: writes are serialised and revisions follow commit order. fn may
// run more than once, so it must have no effects outside the database; those
// go after txn returns.
func (s *Store) txn(ctx context.Context, fn func(ctx context.Context, head, next datastore.Revision) error) error {
	if err := s.open(ctx); err != nil {
		return err
	}
	sess, err := s.client.StartSession()
	if err != nil {
		return err
	}
	defer sess.EndSession(context.Background())
	_, err = sess.WithTransaction(ctx, func(ctx context.Context) (any, error) {
		var h headDoc
		err := s.meta.FindOneAndUpdate(ctx, bson.D{{Key: "_id", Value: "head"}},
			bson.D{{Key: "$inc", Value: bson.D{{Key: "rev", Value: int64(1)}}}}).Decode(&h)
		if err != nil {
			return nil, err
		}
		return nil, fn(ctx, datastore.Revision(h.Rev), datastore.Revision(h.Rev+1))
	}, options.Transaction().SetReadConcern(readconcern.Snapshot()).SetWriteConcern(writeconcern.Majority()))
	return s.txnError(ctx, err)
}

// txnError reports a transaction that ran out of the store's own timeout,
// not the caller's deadline, as a store failure: it doesn't wrap the driver's
// deadline error, so the server answers unavailable.
func (s *Store) txnError(ctx context.Context, err error) error {
	if err != nil && ctx.Err() == nil && mdb.IsTimeout(err) {
		return errors.New("mongo: the transaction didn't commit within " + s.cfg.timeout.String() + ": " + err.Error())
	}
	return err
}

func (s *Store) schemaAt(ctx context.Context, rev datastore.Revision) (datastore.Revision, error) {
	var d struct {
		Rev int64 `bson:"_id"`
	}
	err := s.schemas.FindOne(ctx, bson.D{{Key: "_id", Value: bson.D{{Key: "$lte", Value: int64(rev)}}}},
		options.FindOne().SetSort(bson.D{{Key: "_id", Value: -1}}).SetProjection(bson.D{{Key: "_id", Value: 1}})).Decode(&d)
	if errors.Is(err, mdb.ErrNoDocuments) {
		return 0, nil
	}
	return datastore.Revision(d.Rev), err
}

func (s *Store) anyLive(ctx context.Context, f datastore.Filter, now time.Time) (bool, error) {
	q := append(match(f), bson.E{Key: "d", Value: int64(live)}, unexpired(now))
	err := s.rels.FindOne(ctx, q, options.FindOne().SetProjection(bson.D{{Key: "_id", Value: 1}})).Err()
	if errors.Is(err, mdb.ErrNoDocuments) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) checkConditions(ctx context.Context, list []datastore.Precondition, post bool, now time.Time) error {
	for i, c := range list {
		matched, err := s.anyLive(ctx, c.Filter, now)
		if err != nil {
			return err
		}
		if matched != (c.Must == datastore.Match) {
			return &datastore.ConditionError{Post: post, Index: i, Condition: c}
		}
	}
	return nil
}

// liveVersion returns the id, expiration and caveat of key's live version,
// expired or not.
func (s *Store) liveVersion(ctx context.Context, key string) (string, tuple.Expiration, tuple.Caveat, bool, error) {
	var d struct {
		ID string `bson:"_id"`
		X  int64  `bson:"x,omitempty"`
		K  string `bson:"k,omitempty"`
		KC string `bson:"kc,omitempty"`
	}
	err := s.rels.FindOne(ctx, bson.D{{Key: "_id", Value: keyRange(key)}, {Key: "d", Value: int64(live)}},
		options.FindOne().SetProjection(bson.D{{Key: "_id", Value: 1}, {Key: "x", Value: 1}, {Key: "k", Value: 1}, {Key: "kc", Value: 1}})).Decode(&d)
	if errors.Is(err, mdb.ErrNoDocuments) {
		return "", 0, tuple.Caveat{}, false, nil
	}
	return d.ID, tuple.Expiration(d.X), tuple.Caveat{Name: d.K, Context: d.KC}, err == nil, err
}

func (s *Store) markDeleted(ctx context.Context, ids []string, rev datastore.Revision) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := s.rels.UpdateMany(ctx, bson.D{{Key: "_id", Value: bson.D{{Key: "$in", Value: ids}}}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "d", Value: int64(rev)}}}})
	return err
}

// commitRevision records rev and its commit time: the server's clock, so
// instances with skewed clocks agree on what has expired, unless a test
// clock is set.
func (s *Store) commitRevision(ctx context.Context, rev datastore.Revision) error {
	if s.cfg.now != nil {
		_, err := s.revs.InsertOne(ctx, bson.D{{Key: "_id", Value: int64(rev)}, {Key: "t", Value: s.cfg.now().UnixMilli()}})
		return err
	}
	_, err := s.revs.UpdateOne(ctx, bson.D{{Key: "_id", Value: int64(rev)}},
		mdb.Pipeline{{{Key: "$set", Value: bson.D{{Key: "t", Value: bson.D{{Key: "$toLong", Value: "$$NOW"}}}}}}},
		options.UpdateOne().SetUpsert(true))
	return err
}

// Write applies req atomically.
func (s *Store) Write(ctx context.Context, req datastore.WriteRequest) (datastore.Revision, error) {
	if err := datastore.ValidateWrite(req); err != nil {
		return 0, err
	}
	var rev datastore.Revision
	err := s.txn(ctx, func(ctx context.Context, head, next datastore.Revision) error {
		rev = head
		if req.IfSchema != 0 {
			cur, err := s.schemaAt(ctx, head)
			if err != nil {
				return err
			}
			if cur != req.IfSchema {
				return fmt.Errorf("%w: write expects the schema of revision %d, current is %d", datastore.ErrSchemaChanged, req.IfSchema, cur)
			}
		}
		now := req.At()
		if err := s.checkConditions(ctx, req.Preconditions, false, now); err != nil {
			return err
		}
		var inserts []any
		var deletes []string
		for _, u := range req.Updates {
			k := u.Rel.String()
			id, exp, cav, stored, err := s.liveVersion(ctx, k)
			if err != nil {
				return err
			}
			// An expired version still stored is absent: Create and Touch
			// replace it, and Delete removes it.
			exists := stored && !exp.Expired(now)
			switch {
			case u.Op == datastore.Create && exists:
				return fmt.Errorf("%w: %s", datastore.ErrAlreadyExists, k)
			case u.Op == datastore.Delete:
				if stored {
					deletes = append(deletes, id)
				}
			case exists && exp == u.Rel.Expiration && cav == u.Rel.Caveat:
			default:
				if stored {
					deletes = append(deletes, id)
				}
				r := u.Rel
				inserts = append(inserts, relDoc{ID: versionID(k, next), RT: r.Resource.Type, RI: r.Resource.ID, RL: r.Relation,
					ST: r.Subject.Type, SI: r.Subject.ID, SR: r.Subject.Relation, C: int64(next), D: live, X: int64(r.Expiration),
					K: r.Caveat.Name, KC: r.Caveat.Context})
			}
		}
		if len(inserts) > 0 {
			if _, err := s.rels.InsertMany(ctx, inserts); err != nil {
				return err
			}
		}
		if err := s.markDeleted(ctx, deletes, next); err != nil {
			return err
		}
		if err := s.checkConditions(ctx, req.Postconditions, true, now); err != nil {
			return err
		}
		if len(inserts) == 0 && len(deletes) == 0 {
			return errUnchanged
		}
		rev = next
		return s.commitRevision(ctx, next)
	})
	switch {
	case errors.Is(err, errUnchanged):
		return rev, nil
	case err != nil:
		return 0, err
	}
	s.committed()
	return rev, nil
}

// Delete removes the relationships that match req.Filter.
func (s *Store) Delete(ctx context.Context, req datastore.DeleteRequest) (datastore.DeleteResult, error) {
	if req.Filter.All {
		return datastore.DeleteResult{}, datastore.Invalid("delete doesn't accept All")
	}
	if err := req.Filter.Validate(); err != nil {
		return datastore.DeleteResult{}, err
	}
	if req.Limit < 0 {
		return datastore.DeleteResult{}, datastore.Invalid("negative limit")
	}
	if err := datastore.ValidateConditions(req.Preconditions, req.Postconditions); err != nil {
		return datastore.DeleteResult{}, err
	}
	var res datastore.DeleteResult
	err := s.txn(ctx, func(ctx context.Context, head, next datastore.Revision) error {
		res = datastore.DeleteResult{Revision: head}
		now := req.At()
		if err := s.checkConditions(ctx, req.Preconditions, false, now); err != nil {
			return err
		}
		cur, err := s.rels.Find(ctx, append(match(req.Filter), bson.E{Key: "d", Value: int64(live)}, unexpired(now)),
			options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}).SetProjection(bson.D{{Key: "_id", Value: 1}}))
		if err != nil {
			return err
		}
		var ids []string
		for cur.Next(ctx) {
			id, _ := cur.Current.Lookup("_id").StringValueOK()
			ids = append(ids, id)
		}
		if err := errors.Join(cur.Err(), cur.Close(ctx)); err != nil {
			return err
		}
		if req.Limit > 0 && len(ids) > req.Limit {
			if !req.AllowPartial {
				return fmt.Errorf("%w: %d match, limit %d", datastore.ErrTooMany, len(ids), req.Limit)
			}
			ids, res.More = ids[:req.Limit], true
		}
		res.Count = len(ids)
		if err := s.markDeleted(ctx, ids, next); err != nil {
			return err
		}
		if err := s.checkConditions(ctx, req.Postconditions, true, now); err != nil {
			return err
		}
		if req.DryRun || len(ids) == 0 {
			return errUnchanged
		}
		res.Revision = next
		return s.commitRevision(ctx, next)
	})
	switch {
	case errors.Is(err, errUnchanged):
		return res, nil
	case err != nil:
		return datastore.DeleteResult{}, err
	}
	s.committed()
	return res, nil
}

// expiredBy matches a live version that expires, by b in microseconds.
func expiredBy(b int64) bson.D {
	return bson.D{{Key: "d", Value: int64(live)}, {Key: "x", Value: bson.D{{Key: "$gt", Value: int64(0)}, {Key: "$lte", Value: b}}}}
}

// DeleteExpired removes up to limit live relationships expired by before,
// the earliest first, in one revision. Its candidates come from a read of
// x_live outside the transaction; the transaction deletes each one only if
// it is still live and still expired, so a Touch that extended it in
// between is never undone.
func (s *Store) DeleteExpired(ctx context.Context, before time.Time, limit int) (datastore.SweepResult, error) {
	if err := datastore.ValidateSweep(limit); err != nil {
		return datastore.SweepResult{}, err
	}
	b := before.UnixMicro()
	cur, err := s.rels.Find(ctx, expiredBy(b), options.Find().SetSort(bson.D{{Key: "x", Value: 1}, {Key: "_id", Value: 1}}).
		SetLimit(int64(limit)).SetProjection(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return datastore.SweepResult{}, err
	}
	var ids []string
	for cur.Next(ctx) {
		id, _ := cur.Current.Lookup("_id").StringValueOK()
		ids = append(ids, id)
	}
	if err := errors.Join(cur.Err(), cur.Close(ctx)); err != nil {
		return datastore.SweepResult{}, err
	}
	if s.sweepHook != nil {
		s.sweepHook()
	}
	var res datastore.SweepResult
	err = s.txn(ctx, func(ctx context.Context, head, next datastore.Revision) error {
		res = datastore.SweepResult{Revision: head}
		if len(ids) == 0 {
			return errUnchanged
		}
		q := append(bson.D{{Key: "_id", Value: bson.D{{Key: "$in", Value: ids}}}}, expiredBy(b)...)
		u, err := s.rels.UpdateMany(ctx, q, bson.D{{Key: "$set", Value: bson.D{{Key: "d", Value: int64(next)}}}})
		if err != nil {
			return err
		}
		if res.Count = int(u.ModifiedCount); res.Count == 0 {
			return errUnchanged
		}
		res.Revision = next
		return s.commitRevision(ctx, next)
	})
	switch {
	case errors.Is(err, errUnchanged):
	case err != nil:
		return datastore.SweepResult{}, err
	default:
		s.committed()
	}
	var d struct {
		X int64 `bson:"x"`
	}
	err = s.rels.FindOne(ctx, bson.D{{Key: "d", Value: int64(live)}, {Key: "x", Value: bson.D{{Key: "$gt", Value: int64(0)}}}},
		options.FindOne().SetSort(bson.D{{Key: "x", Value: 1}}).SetProjection(bson.D{{Key: "x", Value: 1}})).Decode(&d)
	switch {
	case errors.Is(err, mdb.ErrNoDocuments):
	case err != nil:
		return datastore.SweepResult{}, err
	default:
		res.Next = tuple.Expiration(d.X)
	}
	return res, nil
}

// WriteSchema stores a new schema version.
func (s *Store) WriteSchema(ctx context.Context, req datastore.SchemaWrite) (datastore.Revision, error) {
	if err := datastore.ValidateConditions(req.Preconditions); err != nil {
		return 0, err
	}
	var rev datastore.Revision
	err := s.txn(ctx, func(ctx context.Context, head, next datastore.Revision) error {
		cur, err := s.schemaAt(ctx, head)
		if err != nil {
			return err
		}
		if cur != req.IfSchema {
			return fmt.Errorf("%w: schema write expects revision %d, current is %d", datastore.ErrSchemaChanged, req.IfSchema, cur)
		}
		if req.IfHead != 0 && head != req.IfHead {
			return fmt.Errorf("%w: schema write expects head %d, current is %d", datastore.ErrHeadMoved, req.IfHead, head)
		}
		if err := s.checkConditions(ctx, req.Preconditions, false, time.Now()); err != nil {
			return err
		}
		if _, err := s.schemas.InsertOne(ctx, bson.D{{Key: "_id", Value: int64(next)}, {Key: "text", Value: req.Text}}); err != nil {
			return err
		}
		rev = next
		return s.commitRevision(ctx, next)
	})
	if err != nil {
		return 0, err
	}
	s.committed()
	return rev, nil
}

// Wake makes watchers look for new revisions now.
func (s *Store) Wake() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		close(s.notify)
		s.notify = make(chan struct{})
	}
}

func (s *Store) now() time.Time {
	if s.cfg.now != nil {
		return s.cfg.now()
	}
	return time.Now()
}

// committed runs after a write commits: it wakes watchers and, at most once
// a second, starts a compaction in the background.
func (s *Store) committed() {
	s.Wake()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.compacting || s.closed || s.now().Sub(s.lastCompact) < time.Second {
		return
	}
	s.lastCompact, s.compacting = s.now(), true
	s.background.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := s.Compact(ctx); err != nil && !errors.Is(err, datastore.ErrClosed) {
			s.cfg.log.Error("mongo compaction failed", "error", err)
		}
		s.mu.Lock()
		s.compacting = false
		s.mu.Unlock()
	})
}

// serverNow returns the server's clock in Unix milliseconds, or the test
// clock's.
func (s *Store) serverNow(ctx context.Context) (int64, error) {
	if s.cfg.now != nil {
		return s.cfg.now().UnixMilli(), nil
	}
	var hello struct {
		LocalTime time.Time `bson:"localTime"`
	}
	if err := s.client.Database("admin").RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}).Decode(&hello); err != nil {
		return 0, err
	}
	return hello.LocalTime.UnixMilli(), nil
}

// Compact drops history older than the retention window. It advances the
// oldest readable revision first and only then deletes old versions, so a
// read never sees a revision as readable after its versions start to go.
func (s *Store) Compact(ctx context.Context) error {
	if err := s.open(ctx); err != nil {
		return err
	}
	now, err := s.serverNow(ctx)
	if err != nil {
		return err
	}
	horizon := now - s.cfg.retention.Milliseconds()
	var d struct {
		Rev int64 `bson:"_id"`
	}
	err = s.revs.FindOne(ctx, bson.D{{Key: "t", Value: bson.D{{Key: "$lt", Value: horizon}}}},
		options.FindOne().SetSort(bson.D{{Key: "_id", Value: -1}})).Decode(&d)
	if errors.Is(err, mdb.ErrNoDocuments) {
		return nil
	}
	if err != nil {
		return err
	}
	m := d.Rev
	res, err := s.meta.UpdateOne(ctx, bson.D{{Key: "_id", Value: "head"}, {Key: "oldest", Value: bson.D{{Key: "$lt", Value: m}}}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "oldest", Value: m}}}})
	if err != nil {
		return err
	}
	if res.ModifiedCount == 0 {
		return nil
	}
	if _, err := s.rels.DeleteMany(ctx, bson.D{{Key: "d", Value: bson.D{{Key: "$lte", Value: m}}}}); err != nil {
		return err
	}
	if _, err := s.revs.DeleteMany(ctx, bson.D{{Key: "_id", Value: bson.D{{Key: "$lte", Value: m}}}}); err != nil {
		return err
	}
	keep, err := s.schemaAt(ctx, datastore.Revision(m))
	if err != nil {
		return err
	}
	_, err = s.schemas.DeleteMany(ctx, bson.D{{Key: "_id", Value: bson.D{{Key: "$lt", Value: int64(keep)}}}})
	return err
}

// follow wakes watchers on every new revision the change stream reports,
// and after every (re)start of the stream, since events can be missed while
// it is down. Polling, not the stream, is what makes Watch correct.
func (s *Store) follow(ctx context.Context) {
	for ctx.Err() == nil {
		cs, err := s.revs.Watch(ctx, mdb.Pipeline{})
		if err == nil {
			s.Wake()
			for cs.Next(ctx) {
				s.Wake()
			}
			err = errors.Join(cs.Err(), cs.Close(context.Background()))
		}
		if ctx.Err() != nil {
			return
		}
		s.cfg.log.Warn("mongo change stream stopped; restarting", "error", err)
		select {
		case <-ctx.Done():
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// Watch yields changes after `after`, then waits for more.
func (s *Store) Watch(ctx context.Context, after datastore.Revision) iter.Seq2[datastore.Change, error] {
	return func(yield func(datastore.Change, error) bool) {
		for {
			s.mu.Lock()
			notify := s.notify
			s.mu.Unlock()
			changes, err := s.changesAfter(ctx, after)
			if err != nil {
				yield(datastore.Change{}, err)
				return
			}
			for _, c := range changes {
				if !yield(c, nil) {
					return
				}
				after = c.Revision
			}
			if len(changes) > 0 {
				continue
			}
			t := time.NewTimer(s.cfg.poll)
			select {
			case <-ctx.Done():
				t.Stop()
				yield(datastore.Change{}, ctx.Err())
				return
			case <-notify:
			case <-t.C:
			}
			t.Stop()
		}
	}
}

const watchBatch = 1000

// changesAfter rebuilds the changes of up to watchBatch revisions after
// `after` from the version fields, all read at one snapshot.
func (s *Store) changesAfter(ctx context.Context, after datastore.Revision) ([]datastore.Change, error) {
	if err := s.open(ctx); err != nil {
		return nil, err
	}
	sess, err := s.client.StartSession(options.Session().SetSnapshot(true))
	if err != nil {
		return nil, err
	}
	defer sess.EndSession(context.Background())
	ctx = mdb.NewSessionContext(ctx, sess)
	var h headDoc
	if err := s.meta.FindOne(ctx, bson.D{{Key: "_id", Value: "head"}}).Decode(&h); err != nil {
		return nil, err
	}
	if int64(after) < h.Oldest || int64(after) > h.Rev {
		return nil, fmt.Errorf("%w: can't watch after revision %d (history: %d to %d)", datastore.ErrRevisionUnavailable, after, h.Oldest, h.Rev)
	}
	lo, hi := int64(after), min(h.Rev, int64(after)+watchBatch)
	if lo == hi {
		return nil, nil
	}
	inRange := bson.D{{Key: "$gt", Value: lo}, {Key: "$lte", Value: hi}}
	byRev := map[int64]*datastore.Change{}
	var order []int64
	cur, err := s.revs.Find(ctx, bson.D{{Key: "_id", Value: inRange}}, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return nil, err
	}
	for cur.Next(ctx) {
		r, _ := cur.Current.Lookup("_id").AsInt64OK()
		order = append(order, r)
		byRev[r] = &datastore.Change{Revision: datastore.Revision(r)}
	}
	if err := errors.Join(cur.Err(), cur.Close(ctx)); err != nil {
		return nil, err
	}
	cur, err = s.rels.Find(ctx, bson.D{{Key: "$or", Value: bson.A{bson.D{{Key: "c", Value: inRange}}, bson.D{{Key: "d", Value: inRange}}}}},
		options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return nil, err
	}
	for cur.Next(ctx) {
		var d relDoc
		if err := cur.Decode(&d); err != nil {
			return nil, err
		}
		if c := byRev[d.C]; c != nil {
			c.Created = append(c.Created, d.rel())
		}
		if c := byRev[d.D]; c != nil {
			c.Deleted = append(c.Deleted, d.rel())
		}
	}
	if err := errors.Join(cur.Err(), cur.Close(ctx)); err != nil {
		return nil, err
	}
	cur, err = s.schemas.Find(ctx, bson.D{{Key: "_id", Value: inRange}})
	if err != nil {
		return nil, err
	}
	for cur.Next(ctx) {
		var d struct {
			Rev  int64  `bson:"_id"`
			Text string `bson:"text"`
		}
		if err := cur.Decode(&d); err != nil {
			return nil, err
		}
		if c := byRev[d.Rev]; c != nil {
			text := d.Text
			c.Schema = &text
		}
	}
	if err := errors.Join(cur.Err(), cur.Close(ctx)); err != nil {
		return nil, err
	}
	out := make([]datastore.Change, 0, len(order))
	for _, r := range order {
		c := byRev[r]
		sortRels(c.Created)
		sortRels(c.Deleted)
		out = append(out, *c)
	}
	return out, nil
}

func sortRels(rs []tuple.Relationship) {
	slices.SortFunc(rs, func(a, b tuple.Relationship) int { return strings.Compare(a.String(), b.String()) })
}

// Drop deletes the store's database. For tests and decommissioning.
func (s *Store) Drop(ctx context.Context) error {
	if err := s.open(ctx); err != nil {
		return err
	}
	return s.rels.Database().Drop(ctx)
}

// Close stops the change stream and background work and disconnects.
func (s *Store) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	close(s.notify)
	s.mu.Unlock()
	s.stopWatch()
	s.background.Wait()
	return s.client.Disconnect(context.Background())
}
