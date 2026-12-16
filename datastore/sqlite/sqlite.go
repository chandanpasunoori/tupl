// Package sqlite is a datastore on a SQLite file, for single-node servers and
// embedding. It uses WAL mode and the pure-Go driver modernc.org/sqlite.
package sqlite

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/chandanpasunoori/tupl/datastore/internal/sqlstore"
)

// Option configures a Store.
type Option func(*sqlstore.Config)

// WithRetention sets how long a superseded revision stays readable. Default
// one hour.
func WithRetention(d time.Duration) Option { return func(c *sqlstore.Config) { c.Retention = d } }

// WithClock sets the clock used for retention.
func WithClock(now func() time.Time) Option { return func(c *sqlstore.Config) { c.Now = now } }

// WithPollInterval sets how often Watch looks for writes from other
// processes. Default 100ms; writes through this Store wake watchers at once.
func WithPollInterval(d time.Duration) Option { return func(c *sqlstore.Config) { c.Poll = d } }

// WithLogger sets where background failures are logged. Default slog.Default().
func WithLogger(l *slog.Logger) Option { return func(c *sqlstore.Config) { c.Log = l } }

// Store is a SQLite Datastore. Several processes may share one file.
type Store struct {
	*sqlstore.Store
	read *sql.DB
}

const tables = `
CREATE TABLE IF NOT EXISTS relationships (
	key       TEXT    NOT NULL,
	res_type  TEXT    NOT NULL,
	res_id    TEXT    NOT NULL,
	relation  TEXT    NOT NULL,
	subj_type TEXT    NOT NULL,
	subj_id   TEXT    NOT NULL,
	subj_rel  TEXT    NOT NULL,
	expires   INTEGER NOT NULL DEFAULT 0,
	caveat    TEXT    NOT NULL DEFAULT '',
	caveat_ctx TEXT   NOT NULL DEFAULT '',
	created   INTEGER NOT NULL,
	deleted   INTEGER NOT NULL,
	PRIMARY KEY (key, created)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS rel_forward ON relationships (res_type, res_id, relation, subj_type, subj_rel, subj_id, deleted);
CREATE INDEX IF NOT EXISTS rel_reverse ON relationships (subj_type, subj_id, res_type, deleted);
CREATE INDEX IF NOT EXISTS rel_created ON relationships (created);
CREATE INDEX IF NOT EXISTS rel_deleted ON relationships (deleted);
CREATE TABLE IF NOT EXISTS schemas (rev INTEGER PRIMARY KEY, text TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS revisions (rev INTEGER PRIMARY KEY, committed_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS head (id INTEGER PRIMARY KEY CHECK (id = 1), rev INTEGER NOT NULL, oldest INTEGER NOT NULL);
INSERT INTO head (id, rev, oldest) VALUES (1, 0, 0) ON CONFLICT DO NOTHING;
CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
`

// Open opens or creates the store in the file at path, which must not
// contain '?'. Several processes may open the same new file at once: a busy
// database at open is retried for a few seconds.
func Open(path string, opts ...Option) (*Store, error) {
	if strings.ContainsRune(path, '?') {
		return nil, fmt.Errorf("sqlite: path %q contains '?'", path)
	}
	deadline := time.Now().Add(10 * time.Second)
	wait := 5 * time.Millisecond
	for {
		s, err := open(path, opts)
		if err == nil || !busy(err) || time.Now().After(deadline) {
			return s, err
		}
		time.Sleep(wait)
		wait = min(2*wait, 200*time.Millisecond)
	}
}

func busy(err error) bool {
	var se *sqlite.Error
	return errors.As(err, &se) && (se.Code()&0xff == sqlite3.SQLITE_BUSY || se.Code()&0xff == sqlite3.SQLITE_LOCKED)
}

func open(path string, opts []Option) (*Store, error) {
	// busy_timeout comes first, so the switch to WAL and the table creation
	// wait for other openers instead of failing.
	dsn := func(lock string) string {
		return "file:" + path + "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_txlock=" + lock
	}
	// Writers take the write lock when their transaction starts, so writes
	// are serialised, also across processes. Readers use plain transactions,
	// which in WAL mode read a snapshot without blocking writers.
	w, err := sql.Open("sqlite", dsn("immediate"))
	if err != nil {
		return nil, err
	}
	w.SetMaxOpenConns(1)
	r, err := sql.Open("sqlite", dsn("deferred"))
	if err != nil {
		return nil, errors.Join(err, w.Close())
	}
	closeAll := func() error {
		_, err := w.Exec(`PRAGMA optimize`)
		return errors.Join(err, w.Close(), r.Close())
	}
	ctx := context.Background()
	if err := createTables(ctx, w); err != nil {
		return nil, errors.Join(err, w.Close(), r.Close())
	}
	cfg := sqlstore.Config{
		Read:       r,
		Write:      w,
		BeginWrite: func(ctx context.Context) (*sql.Tx, error) { return w.BeginTx(ctx, nil) },
		BeginRead:  func(ctx context.Context) (*sql.Tx, error) { return r.BeginTx(ctx, nil) },
		Compacted: func(ctx context.Context) error {
			_, err := w.ExecContext(ctx, `PRAGMA optimize`)
			return err
		},
		Closing: closeAll,
	}
	for _, o := range opts {
		o(&cfg)
	}
	return &Store{Store: sqlstore.New(cfg), read: r}, nil
}

// createTables creates the tables and the store id in one immediate
// transaction, so concurrent openers take turns.
func createTables(ctx context.Context, w *sql.DB) error {
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: create tables: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, tables); err != nil {
		return fmt.Errorf("sqlite: create tables: %w", err)
	}
	// A store made before expirations or caveats lacks their columns: add
	// them.
	for _, c := range []struct{ name, def string }{
		{"expires", "INTEGER NOT NULL DEFAULT 0"},
		{"caveat", "TEXT NOT NULL DEFAULT ''"},
		{"caveat_ctx", "TEXT NOT NULL DEFAULT ''"},
	} {
		var has int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('relationships') WHERE name = ?`, c.name).Scan(&has); err != nil {
			return fmt.Errorf("sqlite: create tables: %w", err)
		}
		if has == 0 {
			if _, err := tx.ExecContext(ctx, `ALTER TABLE relationships ADD COLUMN `+c.name+` `+c.def); err != nil {
				return fmt.Errorf("sqlite: add the %s column: %w", c.name, err)
			}
		}
	}
	if _, err := tx.ExecContext(ctx, sqlstore.ExpiresIndex); err != nil {
		return fmt.Errorf("sqlite: create tables: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES ('id', ?) ON CONFLICT DO NOTHING`, rand.Text()); err != nil {
		return fmt.Errorf("sqlite: store id: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: create tables: %w", err)
	}
	return nil
}
