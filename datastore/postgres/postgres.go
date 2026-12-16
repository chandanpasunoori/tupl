// Package postgres is a datastore on PostgreSQL, for servers with several
// instances on one database.
//
// Writers lock the head row first, so they run one at a time and revisions
// follow commit order. Reads run in short REPEATABLE READ transactions.
// Watch polls revisions; NOTIFY only wakes it early, and it polls again after
// every reconnect of the listener, so a lost notification delays a change by
// at most the poll interval and never loses it.
package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" driver

	"github.com/chandanpasunoori/tupl/datastore/internal/sqlstore"
)

// Option configures a Store.
type Option func(*options)

type options struct {
	cfg            sqlstore.Config
	reconnectDelay time.Duration
	maxConns       int
}

// WithRetention sets how long a superseded revision stays readable. Default
// one hour.
func WithRetention(d time.Duration) Option { return func(o *options) { o.cfg.Retention = d } }

// WithClock sets the clock used for retention, instead of the database's.
// For tests.
func WithClock(now func() time.Time) Option { return func(o *options) { o.cfg.Now = now } }

// WithPollInterval sets how often Watch polls when no notification arrives.
// Default 1s.
func WithPollInterval(d time.Duration) Option { return func(o *options) { o.cfg.Poll = d } }

// WithLogger sets where background failures are logged. Default slog.Default().
func WithLogger(l *slog.Logger) Option { return func(o *options) { o.cfg.Log = l } }

// WithReconnectDelay sets how long the listener waits before reconnecting.
// Default 250ms.
func WithReconnectDelay(d time.Duration) Option { return func(o *options) { o.reconnectDelay = d } }

// WithMaxConns limits the connection pool. Default 20.
func WithMaxConns(n int) Option { return func(o *options) { o.maxConns = n } }

// Store is a PostgreSQL Datastore.
type Store struct {
	*sqlstore.Store
	db          *sql.DB
	stop        context.CancelFunc
	listening   sync.WaitGroup
	listenerPID atomic.Uint32
}

const tables = `
CREATE TABLE IF NOT EXISTS relationships (
	key       TEXT COLLATE "C" NOT NULL,
	res_type  TEXT   NOT NULL,
	res_id    TEXT   NOT NULL,
	relation  TEXT   NOT NULL,
	subj_type TEXT   NOT NULL,
	subj_id   TEXT   NOT NULL,
	subj_rel  TEXT   NOT NULL,
	expires   BIGINT NOT NULL DEFAULT 0,
	caveat    TEXT   NOT NULL DEFAULT '',
	caveat_ctx TEXT  NOT NULL DEFAULT '',
	created   BIGINT NOT NULL,
	deleted   BIGINT NOT NULL,
	PRIMARY KEY (key, created)
);
-- A store made before expirations or caveats lacks their columns.
ALTER TABLE relationships ADD COLUMN IF NOT EXISTS expires BIGINT NOT NULL DEFAULT 0;
ALTER TABLE relationships ADD COLUMN IF NOT EXISTS caveat TEXT NOT NULL DEFAULT '';
ALTER TABLE relationships ADD COLUMN IF NOT EXISTS caveat_ctx TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS rel_forward ON relationships (res_type, res_id, relation, subj_type, subj_rel, subj_id, deleted);
CREATE INDEX IF NOT EXISTS rel_reverse ON relationships (subj_type, subj_id, res_type, deleted);
CREATE INDEX IF NOT EXISTS rel_created ON relationships (created);
CREATE INDEX IF NOT EXISTS rel_deleted ON relationships (deleted);
CREATE TABLE IF NOT EXISTS schemas (rev BIGINT PRIMARY KEY, text TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS revisions (rev BIGINT PRIMARY KEY, committed_at BIGINT NOT NULL);
CREATE TABLE IF NOT EXISTS head (id INT PRIMARY KEY CHECK (id = 1), rev BIGINT NOT NULL, oldest BIGINT NOT NULL);
INSERT INTO head (id, rev, oldest) VALUES (1, 0, 0) ON CONFLICT DO NOTHING;
CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
`

// rebind turns ? placeholders into $1, $2, ...
func rebind(q string) string {
	var b strings.Builder
	n := 0
	for i := 0; i < len(q); i++ {
		if q[i] == '?' {
			n++
			b.WriteString("$" + strconv.Itoa(n))
			continue
		}
		b.WriteByte(q[i])
	}
	return b.String()
}

// Open connects to the database at dsn (a URL or key=value list) and
// creates the tables in its search_path if they don't exist.
func Open(ctx context.Context, dsn string, opts ...Option) (*Store, error) {
	o := options{reconnectDelay: 250 * time.Millisecond, maxConns: 20}
	o.cfg.Poll = time.Second
	for _, opt := range opts {
		opt(&o)
	}
	if _, err := pgx.ParseConfig(dsn); err != nil {
		return nil, fmt.Errorf("postgres: %w", err)
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(o.maxConns)
	if err := createTables(ctx, db); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	if err := sqlstore.Init(ctx, db, rebind); err != nil {
		return nil, errors.Join(fmt.Errorf("postgres: store id: %w", err), db.Close())
	}
	var id string
	if err := db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'id'`).Scan(&id); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	channel := "tupl_" + strings.ToLower(id)

	s := &Store{db: db}
	listenCtx, stop := context.WithCancel(context.Background())
	s.stop = stop
	cfg := o.cfg
	cfg.Read, cfg.Write, cfg.Rebind = db, db, rebind
	cfg.NowSQL = `(extract(epoch from clock_timestamp()) * 1000000000)::bigint`
	cfg.BeginWrite = func(ctx context.Context) (*sql.Tx, error) {
		tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `SELECT rev FROM head FOR UPDATE`); err != nil {
			_ = tx.Rollback()
			return nil, err
		}
		return tx, nil
	}
	cfg.BeginRead = func(ctx context.Context) (*sql.Tx, error) {
		return db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	}
	cfg.Committing = func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `SELECT pg_notify($1, '')`, channel)
		return err
	}
	cfg.Closing = func() error {
		stop()
		s.listening.Wait()
		return db.Close()
	}
	s.Store = sqlstore.New(cfg)
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	s.listening.Go(func() { s.listen(listenCtx, dsn, channel, o.reconnectDelay, log) })
	return s, nil
}

func createTables(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// Concurrent CREATE TABLE IF NOT EXISTS can still collide; serialise
	// table creation across processes.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(7461001)`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, tables+sqlstore.ExpiresIndex); err != nil {
		return fmt.Errorf("postgres: create tables: %w", err)
	}
	return tx.Commit()
}

// listen wakes watchers on each notification, and after every (re)connect,
// since notifications sent while it was disconnected are lost.
func (s *Store) listen(ctx context.Context, dsn, channel string, delay time.Duration, log *slog.Logger) {
	for ctx.Err() == nil {
		if err := s.listenOnce(ctx, dsn, channel); err != nil && ctx.Err() == nil {
			log.Warn("postgres listener disconnected; reconnecting", "error", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
	}
}

func (s *Store) listenOnce(ctx context.Context, dsn, channel string) error {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.Background()) }()
	if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{channel}.Sanitize()); err != nil {
		return err
	}
	s.listenerPID.Store(conn.PgConn().PID())
	s.Wake()
	for {
		if _, err := conn.WaitForNotification(ctx); err != nil {
			return err
		}
		s.Wake()
	}
}
