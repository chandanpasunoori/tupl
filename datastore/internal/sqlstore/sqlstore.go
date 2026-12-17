// Package sqlstore is the datastore logic shared by the SQL backends. Each
// relationship row carries the revisions that created and deleted it; reads
// at a revision filter on them, and Watch rebuilds changes from them.
//
// The tables (see the backends' DDL): relationships(key, res_type, res_id,
// relation, subj_type, subj_id, subj_rel, created, deleted) with primary key
// (key, created), schemas(rev, text), revisions(rev, committed_at),
// head(id = 1, rev, oldest) and meta(key, value).
package sqlstore

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/tuple"
)

// Live marks a relationship that hasn't been deleted.
const Live = math.MaxInt64

// Config is what a backend supplies.
type Config struct {
	// Read runs reads and Write runs writes. They may be the same pool.
	Read, Write *sql.DB
	// BeginWrite starts a transaction that holds the store's write lock, so
	// writers run one at a time. BeginRead starts a transaction that reads one
	// snapshot.
	BeginWrite, BeginRead func(ctx context.Context) (*sql.Tx, error)
	// Rebind turns ? placeholders into the driver's. Default: unchanged.
	Rebind func(string) string
	// Committing runs inside every write transaction that makes a revision,
	// just before commit.
	Committing func(ctx context.Context, tx *sql.Tx) error
	// Compacted runs after a compaction that removed history.
	Compacted func(ctx context.Context) error
	// Closing runs once on Close, after background work stops.
	Closing func() error

	// NowSQL, if set, is an SQL expression for the database's current time
	// in Unix nanoseconds. Commit times and the compaction horizon then come
	// from the database, so instances with skewed clocks agree on what has
	// expired. An explicit Now overrides it.
	NowSQL string

	Retention time.Duration
	Now       func() time.Time
	Poll      time.Duration
	Log       *slog.Logger
}

// Store implements datastore.Datastore on a Config.
type Store struct {
	cfg Config

	mu          sync.Mutex
	closed      bool
	notify      chan struct{}
	lastCompact time.Time
	compacting  bool
	background  sync.WaitGroup
	stmts       sync.Map // query text to *sql.Stmt on Read
	sweepHook   func()   // tests: runs between a sweep's read and its write
}

// SetSweepHook makes DeleteExpired run hook after it reads its candidates
// and before it takes the write lock. It is for tests: a write the hook
// makes lands exactly where a concurrent one could.
func (s *Store) SetSweepHook(hook func()) { s.sweepHook = hook }

var _ datastore.Datastore = (*Store)(nil)

// New returns a store on cfg. The tables must exist.
func New(cfg Config) *Store {
	if cfg.Retention == 0 {
		cfg.Retention = time.Hour
	}
	if cfg.Poll == 0 {
		cfg.Poll = 100 * time.Millisecond
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Rebind == nil {
		cfg.Rebind = func(q string) string { return q }
	}
	return &Store{cfg: cfg, notify: make(chan struct{})}
}

// Init stores a new random id unless the store has one. Backends call it
// after creating the tables.
func Init(ctx context.Context, db *sql.DB, rebind func(string) string) error {
	q := `INSERT INTO meta (key, value) VALUES ('id', ?) ON CONFLICT DO NOTHING`
	if rebind != nil {
		q = rebind(q)
	}
	_, err := db.ExecContext(ctx, q, rand.Text())
	return err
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

type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (s *Store) row(ctx context.Context, q querier, query string, args ...any) *sql.Row {
	return q.QueryRowContext(ctx, s.cfg.Rebind(query), args...)
}

func (s *Store) rows(ctx context.Context, q querier, query string, args ...any) (*sql.Rows, error) {
	return q.QueryContext(ctx, s.cfg.Rebind(query), args...)
}

// prepared returns a statement on the read pool, prepared once per query
// shape: reads are the hot path and preparing costs more than running.
func (s *Store) prepared(ctx context.Context, query string) (*sql.Stmt, error) {
	if st, ok := s.stmts.Load(query); ok {
		return st.(*sql.Stmt), nil
	}
	st, err := s.cfg.Read.PrepareContext(ctx, s.cfg.Rebind(query))
	if err != nil {
		return nil, err
	}
	if prev, loaded := s.stmts.LoadOrStore(query, st); loaded {
		_ = st.Close()
		return prev.(*sql.Stmt), nil
	}
	return st, nil
}

func (s *Store) exec(ctx context.Context, q querier, query string, args ...any) error {
	_, err := q.ExecContext(ctx, s.cfg.Rebind(query), args...)
	return err
}

// Head returns the latest revision.
func (s *Store) Head(ctx context.Context) (datastore.Revision, error) {
	if err := s.open(ctx); err != nil {
		return 0, err
	}
	var rev int64
	if err := s.row(ctx, s.cfg.Read, `SELECT rev FROM head`).Scan(&rev); err != nil {
		return 0, err
	}
	return datastore.Revision(rev), nil
}

// ID returns the id stored when the tables were created.
func (s *Store) ID(ctx context.Context) (string, error) {
	if err := s.open(ctx); err != nil {
		return "", err
	}
	var id string
	err := s.row(ctx, s.cfg.Read, `SELECT value FROM meta WHERE key = 'id'`).Scan(&id)
	return id, err
}

// At returns a reader pinned to rev.
func (s *Store) At(rev datastore.Revision) datastore.Reader { return &reader{s: s, rev: rev} }

type reader struct {
	s   *Store
	rev datastore.Revision
}

func (r *reader) Revision() datastore.Revision { return r.rev }

// readable checks rev against the history the head row reports.
func readable(rev datastore.Revision, head, oldest int64) error {
	if int64(rev) > head || int64(rev) < oldest {
		return fmt.Errorf("%w: revision %d (readable: %d to %d)", datastore.ErrRevisionUnavailable, rev, oldest, head)
	}
	return nil
}

// ExactKey returns the key of the one relationship a filter pins down.
func ExactKey(f datastore.Filter) (string, bool) {
	sub := f.Subject
	if f.ResourceType == "" || f.ResourceID == "" || f.Relation == "" || sub == nil || sub.ID == "" || sub.Relation == nil {
		return "", false
	}
	return tuple.Relationship{
		Resource: tuple.Object{Type: f.ResourceType, ID: f.ResourceID},
		Relation: f.Relation,
		Subject:  tuple.Subject{Type: sub.Type, ID: sub.ID, Relation: *sub.Relation},
	}.String(), true
}

// Where turns a valid filter into a condition with ? placeholders and its
// arguments. A filter that pins one relationship becomes a primary-key
// lookup.
func Where(f datastore.Filter) (string, []any) {
	if f.All {
		return "1 = 1", nil
	}
	if key, ok := ExactKey(f); ok {
		return "key = ?", []any{key}
	}
	var conds []string
	var args []any
	add := func(cond string, arg any) {
		conds = append(conds, cond)
		args = append(args, arg)
	}
	if f.ResourceType != "" {
		add("res_type = ?", f.ResourceType)
	}
	if f.ResourceID != "" {
		add("res_id = ?", f.ResourceID)
	}
	if f.Relation != "" {
		add("relation = ?", f.Relation)
	}
	if sub := f.Subject; sub != nil {
		add("subj_type = ?", sub.Type)
		if sub.ID != "" {
			add("subj_id = ?", sub.ID)
		}
		if sub.Relation != nil {
			add("subj_rel = ?", *sub.Relation)
		}
		if sub.NonWildcard {
			add("subj_id <> ?", tuple.Wildcard)
		}
	}
	return strings.Join(conds, " AND "), args
}

const relColumns = "res_type, res_id, relation, subj_type, subj_id, subj_rel, expires, caveat, caveat_ctx"

// ExpiresIndex indexes the live rows that expire, by expiration, for the
// sweep. Backends create it after making sure the column exists.
const ExpiresIndex = `CREATE INDEX IF NOT EXISTS rel_expires ON relationships (expires) WHERE expires > 0 AND deleted = 9223372036854775807`

// scanRel scans the relationship columns followed by extra ones.
func scanRel(rows *sql.Rows, extra ...any) (tuple.Relationship, error) {
	var r tuple.Relationship
	dst := slices.Concat([]any{&r.Resource.Type, &r.Resource.ID, &r.Relation, &r.Subject.Type, &r.Subject.ID, &r.Subject.Relation, (*int64)(&r.Expiration),
		&r.Caveat.Name, &r.Caveat.Context}, extra)
	err := rows.Scan(dst...)
	return r, err
}

// queryBatch is how many rows one read transaction returns.
const queryBatch = 1000

// QuerySQL returns the statement for one batch of a read at rev, with ?
// placeholders. It is one round trip: the head row, LEFT JOINed with the
// batch, so every row carries the history range to check rev against, and a
// batch with no rows still returns the head row. One statement reads one
// snapshot in both SQLite (WAL) and PostgreSQL.
func QuerySQL(f datastore.Filter, rev datastore.Revision, after string, limit int) (string, []any) {
	cond, args := Where(f)
	return querySQL(cond, args, rev, after, limit)
}

// QueryEachSQL returns the statement that reads, at rev, the first limit
// relationships after the key after that match any filter of a batch from
// datastore.Coalesce, in one round trip like QuerySQL's. The filters of a
// shape share one condition, with their resource or subject ids in an IN
// list.
func QueryEachSQL(batch []datastore.Shape, rev datastore.Revision, after string, limit int) (string, []any) {
	conds := make([]string, len(batch))
	var args []any
	for i, s := range batch {
		c, a := Where(s.Filter)
		if len(s.IDs) > 0 {
			col := "res_id"
			if s.BySubject {
				col = "subj_id"
			}
			c += " AND " + col + " IN (?" + strings.Repeat(", ?", len(s.IDs)-1) + ")"
			for _, id := range s.IDs {
				a = append(a, id)
			}
		}
		conds[i] = "(" + c + ")"
		args = append(args, a...)
	}
	return querySQL("("+strings.Join(conds, " OR ")+")", args, rev, after, limit)
}

func querySQL(cond string, args []any, rev datastore.Revision, after string, limit int) (string, []any) {
	inner := "SELECT key, " + relColumns + " FROM relationships WHERE " + cond + " AND created <= ? AND deleted > ?"
	args = append(args, int64(rev), int64(rev))
	if after != "" {
		inner += " AND key > ?"
		args = append(args, after)
	}
	inner += " ORDER BY key LIMIT ?"
	args = append(args, limit)
	return "SELECT h.rev, h.oldest, r.key, r.res_type, r.res_id, r.relation, r.subj_type, r.subj_id, r.subj_rel, r.expires, r.caveat, r.caveat_ctx" +
		" FROM (SELECT rev, oldest FROM head) h LEFT JOIN (" + inner + ") r ON 1 = 1", args
}

// Query reads in batches of queryBatch rows, each one statement at the same
// revision, so a long read never pins a snapshot or a connection.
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
			batch, keys, err := r.batch(ctx, f, after, n)
			if err != nil {
				fail(err)
				return
			}
			for _, rel := range batch {
				if !yield(rel, nil) {
					return
				}
			}
			if len(batch) < n {
				return
			}
			after = keys[len(keys)-1]
			if p.Limit > 0 {
				if left -= len(batch); left == 0 {
					return
				}
			}
		}
	}
}

const (
	// eachSize is how many filters one statement of a batched read asks
	// for, which keeps its arguments well under SQLite's 32,766.
	eachSize = 4000
	// eachBatch is how many rows one statement of a batched read returns.
	eachBatch = 5 * queryBatch
	// maxPrepared is how many filters a batched read may have and still be
	// prepared: a check's reads have a few shapes, which the schema bounds,
	// while a lookup's waves vary every time.
	maxPrepared = 16
)

// QueryEach reads for every filter in fs with as few statements as it can:
// filters that differ only in their resource ids share a condition, with
// the ids in an IN list, eachSize filters to a statement, and a statement
// is read eachBatch rows at a time, in key order, all at the reader's
// revision.
func (r *reader) QueryEach(ctx context.Context, fs []datastore.Filter) ([][]tuple.Relationship, error) {
	if err := r.s.open(ctx); err != nil {
		return nil, err
	}
	if err := datastore.ValidateEach(fs); err != nil {
		return nil, err
	}
	batches := datastore.Coalesce(fs, eachSize)
	type found struct {
		key string
		rel tuple.Relationship
	}
	var all []found
	for _, b := range batches {
		prepare := len(b) <= maxPrepared && !slices.ContainsFunc(b, func(s datastore.Shape) bool { return s.IDs != nil })
		for after := ""; ; {
			q, args := QueryEachSQL(b, r.rev, after, eachBatch)
			rels, keys, err := r.read(ctx, q, args, prepare)
			if err != nil {
				return nil, err
			}
			for i, rel := range rels {
				all = append(all, found{keys[i], rel})
			}
			if len(rels) < eachBatch {
				break
			}
			after = keys[len(keys)-1]
		}
	}
	if len(batches) > 1 {
		// Two statements may both find a relationship that matches filters
		// of each.
		slices.SortFunc(all, func(a, b found) int { return strings.Compare(a.key, b.key) })
		all = slices.CompactFunc(all, func(a, b found) bool { return a.key == b.key })
	}
	rels := make([]tuple.Relationship, len(all))
	for i, x := range all {
		rels[i] = x.rel
	}
	return datastore.Split(fs, rels), nil
}

func (r *reader) batch(ctx context.Context, f datastore.Filter, after string, n int) ([]tuple.Relationship, []string, error) {
	if err := r.s.open(ctx); err != nil {
		return nil, nil, err
	}
	q, args := QuerySQL(f, r.rev, after, n)
	return r.read(ctx, q, args, true)
}

// read runs a statement from querySQL: the head row, LEFT JOINed with the
// relationships, which come back in key order. A statement whose text
// varies from call to call isn't prepared, so as not to keep each one.
func (r *reader) read(ctx context.Context, q string, args []any, prepare bool) ([]tuple.Relationship, []string, error) {
	var rows *sql.Rows
	var err error
	if prepare {
		var st *sql.Stmt
		if st, err = r.s.prepared(ctx, q); err != nil {
			return nil, nil, err
		}
		rows, err = st.QueryContext(ctx, args...)
	} else {
		rows, err = r.s.rows(ctx, r.s.cfg.Read, q, args...)
	}
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	type found struct {
		key string
		rel tuple.Relationship
	}
	var out []found
	headRow := false
	for rows.Next() {
		var head, oldest int64
		var key, rt, rid, rel, st, sid, sr, cav, cctx sql.NullString
		var exp sql.NullInt64
		if err := rows.Scan(&head, &oldest, &key, &rt, &rid, &rel, &st, &sid, &sr, &exp, &cav, &cctx); err != nil {
			return nil, nil, err
		}
		if !headRow {
			if err := readable(r.rev, head, oldest); err != nil {
				return nil, nil, err
			}
			headRow = true
		}
		if key.Valid {
			out = append(out, found{key.String, tuple.Relationship{
				Resource: tuple.Object{Type: rt.String, ID: rid.String}, Relation: rel.String,
				Subject:    tuple.Subject{Type: st.String, ID: sid.String, Relation: sr.String},
				Expiration: tuple.Expiration(exp.Int64),
				Caveat:     tuple.Caveat{Name: cav.String, Context: cctx.String},
			}})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if !headRow {
		return nil, nil, errors.New("the head row is missing")
	}
	// The join keeps the batch's rows but not necessarily their order.
	slices.SortFunc(out, func(a, b found) int { return strings.Compare(a.key, b.key) })
	rels, keys := make([]tuple.Relationship, len(out)), make([]string, len(out))
	for i, x := range out {
		rels[i], keys[i] = x.rel, x.key
	}
	return rels, keys, nil
}

// Schema reads the head row and the schema in effect at the reader's
// revision in one statement.
func (r *reader) Schema(ctx context.Context) (datastore.StoredSchema, error) {
	if err := r.s.open(ctx); err != nil {
		return datastore.StoredSchema{}, err
	}
	var head, oldest int64
	var at sql.NullInt64
	var text sql.NullString
	st, err := r.s.prepared(ctx, `SELECT h.rev, h.oldest, s.rev, s.text FROM (SELECT rev, oldest FROM head) h
		LEFT JOIN (SELECT rev, text FROM schemas WHERE rev <= ? ORDER BY rev DESC LIMIT 1) s ON 1 = 1`)
	if err != nil {
		return datastore.StoredSchema{}, err
	}
	if err := st.QueryRowContext(ctx, int64(r.rev)).Scan(&head, &oldest, &at, &text); err != nil {
		return datastore.StoredSchema{}, err
	}
	if err := readable(r.rev, head, oldest); err != nil {
		return datastore.StoredSchema{}, err
	}
	if !at.Valid {
		return datastore.StoredSchema{}, nil
	}
	return datastore.StoredSchema{Text: text.String, Revision: datastore.Revision(at.Int64)}, nil
}

func (s *Store) schemaAt(ctx context.Context, q querier, rev datastore.Revision) (datastore.StoredSchema, error) {
	var out datastore.StoredSchema
	var at int64
	err := s.row(ctx, q, `SELECT rev, text FROM schemas WHERE rev <= ? ORDER BY rev DESC LIMIT 1`, int64(rev)).Scan(&at, &out.Text)
	if errors.Is(err, sql.ErrNoRows) {
		return datastore.StoredSchema{}, nil
	}
	out.Revision = datastore.Revision(at)
	return out, err
}

// write runs fn in a write transaction and commits it unless fn fails.
func (s *Store) write(ctx context.Context, fn func(tx *sql.Tx) error) error {
	if err := s.open(ctx); err != nil {
		return err
	}
	tx, err := s.cfg.BeginWrite(ctx)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// errUnchanged rolls back a write that changed nothing.
var errUnchanged = errors.New("unchanged")

func (s *Store) headOf(ctx context.Context, tx *sql.Tx) (datastore.Revision, error) {
	var head int64
	err := s.row(ctx, tx, `SELECT rev FROM head`).Scan(&head)
	return datastore.Revision(head), err
}

// unexpired is the condition that a live row hasn't expired at a moment,
// given in microseconds.
const unexpired = " AND deleted = ? AND (expires = 0 OR expires > ?)"

func (s *Store) checkConditions(ctx context.Context, tx *sql.Tx, list []datastore.Precondition, post bool, now time.Time) error {
	for i, c := range list {
		cond, args := Where(c.Filter)
		var one int
		err := s.row(ctx, tx, "SELECT 1 FROM relationships WHERE "+cond+unexpired+" LIMIT 1", append(args, int64(Live), now.UnixMicro())...).Scan(&one)
		matched := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if matched != (c.Must == datastore.Match) {
			return &datastore.ConditionError{Post: post, Index: i, Condition: c}
		}
	}
	return nil
}

// live reports whether key has a live row, expired or not, and its
// expiration and caveat.
func (s *Store) live(ctx context.Context, tx *sql.Tx, key string) (bool, tuple.Expiration, tuple.Caveat, error) {
	var exp int64
	var cav tuple.Caveat
	err := s.row(ctx, tx, `SELECT expires, caveat, caveat_ctx FROM relationships WHERE key = ? AND deleted = ?`, key, int64(Live)).Scan(&exp, &cav.Name, &cav.Context)
	if errors.Is(err, sql.ErrNoRows) {
		return false, 0, tuple.Caveat{}, nil
	}
	return err == nil, tuple.Expiration(exp), cav, err
}

func (s *Store) insert(ctx context.Context, tx *sql.Tx, r tuple.Relationship, rev datastore.Revision) error {
	return s.exec(ctx, tx, `INSERT INTO relationships (key, `+relColumns+`, created, deleted) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.String(), r.Resource.Type, r.Resource.ID, r.Relation, r.Subject.Type, r.Subject.ID, r.Subject.Relation, int64(r.Expiration),
		r.Caveat.Name, r.Caveat.Context, int64(rev), int64(Live))
}

func (s *Store) markDeleted(ctx context.Context, tx *sql.Tx, key string, rev datastore.Revision) error {
	return s.exec(ctx, tx, `UPDATE relationships SET deleted = ? WHERE key = ? AND deleted = ?`, int64(rev), key, int64(Live))
}

// clock reports whether commit times come from the client's clock.
func (s *Store) clock() bool { return s.cfg.Now != nil || s.cfg.NowSQL == "" }

func (s *Store) now() time.Time {
	if s.cfg.Now != nil {
		return s.cfg.Now()
	}
	return time.Now()
}

func (s *Store) commitRevision(ctx context.Context, tx *sql.Tx, rev datastore.Revision) error {
	var err error
	if s.clock() {
		err = s.exec(ctx, tx, `INSERT INTO revisions (rev, committed_at) VALUES (?, ?)`, int64(rev), s.now().UnixNano())
	} else {
		err = s.exec(ctx, tx, `INSERT INTO revisions (rev, committed_at) VALUES (?, `+s.cfg.NowSQL+`)`, int64(rev))
	}
	if err != nil {
		return err
	}
	if err := s.exec(ctx, tx, `UPDATE head SET rev = ?`, int64(rev)); err != nil {
		return err
	}
	if s.cfg.Committing != nil {
		return s.cfg.Committing(ctx, tx)
	}
	return nil
}

// committed wakes watchers and, at most once a second, starts a compaction
// in the background, outside the writer's request.
func (s *Store) committed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	close(s.notify)
	s.notify = make(chan struct{})
	if s.compacting || s.closed || s.now().Sub(s.lastCompact) < time.Second {
		return
	}
	s.lastCompact, s.compacting = s.now(), true
	s.background.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := s.Compact(ctx); err != nil && !errors.Is(err, datastore.ErrClosed) {
			s.cfg.Log.Error("datastore compaction failed", "error", err)
		}
		s.mu.Lock()
		s.compacting = false
		s.mu.Unlock()
	})
}

// Write applies req atomically.
func (s *Store) Write(ctx context.Context, req datastore.WriteRequest) (datastore.Revision, error) {
	if err := datastore.ValidateWrite(req); err != nil {
		return 0, err
	}
	var rev datastore.Revision
	err := s.write(ctx, func(tx *sql.Tx) error {
		head, err := s.headOf(ctx, tx)
		if err != nil {
			return err
		}
		rev = head
		if req.IfSchema != 0 {
			cur, err := s.schemaAt(ctx, tx, head)
			if err != nil {
				return err
			}
			if cur.Revision != req.IfSchema {
				return fmt.Errorf("%w: write expects the schema of revision %d, current is %d", datastore.ErrSchemaChanged, req.IfSchema, cur.Revision)
			}
		}
		now := req.At()
		if err := s.checkConditions(ctx, tx, req.Preconditions, false, now); err != nil {
			return err
		}
		next := head + 1
		changed := false
		for _, u := range req.Updates {
			k := u.Rel.String()
			stored, exp, cav, err := s.live(ctx, tx, k)
			if err != nil {
				return err
			}
			// An expired row still stored is absent: Create and Touch
			// replace it, and Delete removes it.
			exists := stored && !exp.Expired(now)
			switch {
			case u.Op == datastore.Create && exists:
				return fmt.Errorf("%w: %s", datastore.ErrAlreadyExists, k)
			case u.Op == datastore.Delete:
				if !stored {
					continue
				}
				err = s.markDeleted(ctx, tx, k, next)
			case exists && exp == u.Rel.Expiration && cav == u.Rel.Caveat:
				continue
			default:
				if stored {
					if err := s.markDeleted(ctx, tx, k, next); err != nil {
						return err
					}
				}
				err = s.insert(ctx, tx, u.Rel, next)
			}
			if err != nil {
				return err
			}
			changed = true
		}
		if err := s.checkConditions(ctx, tx, req.Postconditions, true, now); err != nil {
			return err
		}
		if !changed {
			return errUnchanged
		}
		rev = next
		return s.commitRevision(ctx, tx, next)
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
	err := s.write(ctx, func(tx *sql.Tx) error {
		head, err := s.headOf(ctx, tx)
		if err != nil {
			return err
		}
		res.Revision = head
		now := req.At()
		if err := s.checkConditions(ctx, tx, req.Preconditions, false, now); err != nil {
			return err
		}
		cond, args := Where(req.Filter)
		rows, err := s.rows(ctx, tx, "SELECT key FROM relationships WHERE "+cond+unexpired+" ORDER BY key", append(args, int64(Live), now.UnixMicro())...)
		if err != nil {
			return err
		}
		var keys []string
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err != nil {
				_ = rows.Close()
				return err
			}
			keys = append(keys, k)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		_ = rows.Close()
		if req.Limit > 0 && len(keys) > req.Limit {
			if !req.AllowPartial {
				return fmt.Errorf("%w: %d match, limit %d", datastore.ErrTooMany, len(keys), req.Limit)
			}
			keys, res.More = keys[:req.Limit], true
		}
		res.Count = len(keys)
		next := head + 1
		for _, k := range keys {
			if err := s.markDeleted(ctx, tx, k, next); err != nil {
				return err
			}
		}
		if err := s.checkConditions(ctx, tx, req.Postconditions, true, now); err != nil {
			return err
		}
		if req.DryRun || len(keys) == 0 {
			return errUnchanged
		}
		res.Revision = next
		return s.commitRevision(ctx, tx, next)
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

// DeleteExpired removes up to limit live relationships expired by before,
// the earliest first, in one revision. Its candidates come from an indexed
// read outside the write lock, which stays short; inside it, each one is
// deleted only if it is still live and still expired, so a Touch that
// extended it in between is never undone.
func (s *Store) DeleteExpired(ctx context.Context, before time.Time, limit int) (datastore.SweepResult, error) {
	if err := datastore.ValidateSweep(limit); err != nil {
		return datastore.SweepResult{}, err
	}
	if err := s.open(ctx); err != nil {
		return datastore.SweepResult{}, err
	}
	b := before.UnixMicro()
	keys, err := s.expiredKeys(ctx, b, limit)
	if err != nil {
		return datastore.SweepResult{}, err
	}
	if s.sweepHook != nil {
		s.sweepHook()
	}
	var res datastore.SweepResult
	err = s.write(ctx, func(tx *sql.Tx) error {
		head, err := s.headOf(ctx, tx)
		if err != nil {
			return err
		}
		res.Revision = head
		next := head + 1
		for _, k := range keys {
			r, err := tx.ExecContext(ctx, s.cfg.Rebind(`UPDATE relationships SET deleted = ? WHERE key = ? AND deleted = ? AND expires > 0 AND expires <= ?`), int64(next), k, int64(Live), b)
			if err != nil {
				return err
			}
			n, err := r.RowsAffected()
			if err != nil {
				return err
			}
			res.Count += int(n)
		}
		if res.Count == 0 {
			return errUnchanged
		}
		res.Revision = next
		return s.commitRevision(ctx, tx, next)
	})
	switch {
	case errors.Is(err, errUnchanged):
	case err != nil:
		return datastore.SweepResult{}, err
	default:
		s.committed()
	}
	if res.Next, err = s.nextExpiration(ctx); err != nil {
		return datastore.SweepResult{}, err
	}
	return res, nil
}

// expiredKeys reads, through rel_expires, the keys of up to limit live rows
// expired by b, the earliest first.
func (s *Store) expiredKeys(ctx context.Context, b int64, limit int) ([]string, error) {
	tx, err := s.cfg.BeginRead(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := s.rows(ctx, tx, `SELECT key FROM relationships WHERE deleted = ? AND expires > 0 AND expires <= ? ORDER BY expires, key LIMIT ?`, int64(Live), b, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

// nextExpiration returns the earliest expiration of a live row, or zero.
func (s *Store) nextExpiration(ctx context.Context) (tuple.Expiration, error) {
	tx, err := s.cfg.BeginRead(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	var next sql.NullInt64
	if err := s.row(ctx, tx, `SELECT MIN(expires) FROM relationships WHERE deleted = ? AND expires > 0`, int64(Live)).Scan(&next); err != nil {
		return 0, err
	}
	return tuple.Expiration(next.Int64), nil
}

// WriteSchema stores a new schema version.
func (s *Store) WriteSchema(ctx context.Context, req datastore.SchemaWrite) (datastore.Revision, error) {
	if err := datastore.ValidateConditions(req.Preconditions); err != nil {
		return 0, err
	}
	var rev datastore.Revision
	err := s.write(ctx, func(tx *sql.Tx) error {
		head, err := s.headOf(ctx, tx)
		if err != nil {
			return err
		}
		cur, err := s.schemaAt(ctx, tx, head)
		if err != nil {
			return err
		}
		if cur.Revision != req.IfSchema {
			return fmt.Errorf("%w: schema write expects revision %d, current is %d", datastore.ErrSchemaChanged, req.IfSchema, cur.Revision)
		}
		if req.IfHead != 0 && head != req.IfHead {
			return fmt.Errorf("%w: schema write expects head %d, current is %d", datastore.ErrHeadMoved, req.IfHead, head)
		}
		if err := s.checkConditions(ctx, tx, req.Preconditions, false, time.Now()); err != nil {
			return err
		}
		rev = head + 1
		if err := s.exec(ctx, tx, `INSERT INTO schemas (rev, text) VALUES (?, ?)`, int64(rev), req.Text); err != nil {
			return err
		}
		return s.commitRevision(ctx, tx, rev)
	})
	if err != nil {
		return 0, err
	}
	s.committed()
	return rev, nil
}

// Compact drops history older than the retention window. Writes start it in
// the background at most once a second; tests and operators can run it on
// demand. With nothing to drop it returns nil.
func (s *Store) Compact(ctx context.Context) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		var m sql.NullInt64
		var err error
		if s.clock() {
			err = s.row(ctx, tx, `SELECT max(rev) FROM revisions WHERE committed_at < ?`, s.now().Add(-s.cfg.Retention).UnixNano()).Scan(&m)
		} else {
			err = s.row(ctx, tx, `SELECT max(rev) FROM revisions WHERE committed_at < `+s.cfg.NowSQL+` - ?`, s.cfg.Retention.Nanoseconds()).Scan(&m)
		}
		if err != nil {
			return err
		}
		var oldest int64
		if err := s.row(ctx, tx, `SELECT oldest FROM head`).Scan(&oldest); err != nil {
			return err
		}
		// A revision stays readable until the commit that superseded it is
		// older than the window: m, the newest commit before it, is the new
		// oldest readable revision.
		if !m.Valid || m.Int64 <= oldest {
			return errUnchanged
		}
		for _, q := range []string{
			`DELETE FROM relationships WHERE deleted <= ?`,
			`DELETE FROM revisions WHERE rev <= ?`,
			`DELETE FROM schemas WHERE rev < (SELECT coalesce(max(rev), 0) FROM schemas WHERE rev <= ?)`,
			`UPDATE head SET oldest = ?`,
		} {
			if err := s.exec(ctx, tx, q, m.Int64); err != nil {
				return err
			}
		}
		return nil
	})
	if errors.Is(err, errUnchanged) {
		return nil
	}
	if err != nil || s.cfg.Compacted == nil {
		return err
	}
	return s.cfg.Compacted(ctx)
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
			t := time.NewTimer(s.cfg.Poll)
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
// `after` from the version columns.
func (s *Store) changesAfter(ctx context.Context, after datastore.Revision) ([]datastore.Change, error) {
	if err := s.open(ctx); err != nil {
		return nil, err
	}
	tx, err := s.cfg.BeginRead(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var head, oldest int64
	if err := s.row(ctx, tx, `SELECT rev, oldest FROM head`).Scan(&head, &oldest); err != nil {
		return nil, err
	}
	if int64(after) < oldest || int64(after) > head {
		return nil, fmt.Errorf("%w: can't watch after revision %d (history: %d to %d)", datastore.ErrRevisionUnavailable, after, oldest, head)
	}
	lo, hi := int64(after), min(head, int64(after)+watchBatch)
	if lo == hi {
		return nil, nil
	}
	byRev := map[int64]*datastore.Change{}
	var order []int64
	revs, err := s.rows(ctx, tx, `SELECT rev FROM revisions WHERE rev > ? AND rev <= ? ORDER BY rev`, lo, hi)
	if err != nil {
		return nil, err
	}
	for revs.Next() {
		var r int64
		if err := revs.Scan(&r); err != nil {
			_ = revs.Close()
			return nil, err
		}
		order = append(order, r)
		byRev[r] = &datastore.Change{Revision: datastore.Revision(r)}
	}
	if err := revs.Err(); err != nil {
		return nil, err
	}
	_ = revs.Close()
	rows, err := s.rows(ctx, tx, `SELECT `+relColumns+`, created, deleted FROM relationships
		WHERE (created > ? AND created <= ?) OR (deleted > ? AND deleted <= ?) ORDER BY key`, lo, hi, lo, hi)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var created, deleted int64
		r, err := scanRel(rows, &created, &deleted)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		if c := byRev[created]; c != nil {
			c.Created = append(c.Created, r)
		}
		if c := byRev[deleted]; c != nil {
			c.Deleted = append(c.Deleted, r)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()
	schemas, err := s.rows(ctx, tx, `SELECT rev, text FROM schemas WHERE rev > ? AND rev <= ?`, lo, hi)
	if err != nil {
		return nil, err
	}
	for schemas.Next() {
		var r int64
		var text string
		if err := schemas.Scan(&r, &text); err != nil {
			_ = schemas.Close()
			return nil, err
		}
		if c := byRev[r]; c != nil {
			c.Schema = &text
		}
	}
	if err := schemas.Err(); err != nil {
		return nil, err
	}
	_ = schemas.Close()
	out := make([]datastore.Change, 0, len(order))
	for _, r := range order {
		out = append(out, *byRev[r])
	}
	return out, nil
}

// Close stops background work and runs the backend's Closing hook. Reads,
// writes and watches then fail with ErrClosed.
func (s *Store) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	close(s.notify)
	s.mu.Unlock()
	s.background.Wait()
	s.stmts.Range(func(_, st any) bool {
		_ = st.(*sql.Stmt).Close()
		return true
	})
	if s.cfg.Closing != nil {
		return s.cfg.Closing()
	}
	return nil
}
