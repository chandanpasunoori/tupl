package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/tuple"
)

func TestAddsExpiresColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`CREATE TABLE relationships (
	key       TEXT    NOT NULL,
	res_type  TEXT    NOT NULL,
	res_id    TEXT    NOT NULL,
	relation  TEXT    NOT NULL,
	subj_type TEXT    NOT NULL,
	subj_id   TEXT    NOT NULL,
	subj_rel  TEXT    NOT NULL,
	created   INTEGER NOT NULL,
	deleted   INTEGER NOT NULL,
	PRIMARY KEY (key, created)
) WITHOUT ROWID`); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	count := func(q string) bool {
		var n int
		if err := db.QueryRow(q).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}
	checkAddsExpiresColumn(t, s,
		func() bool {
			return count(`SELECT COUNT(*) FROM pragma_table_info('relationships') WHERE name = 'expires'`)
		},
		func() bool {
			return count(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'rel_expires'`)
		})
}

// A store made before expirations has no expires column; opening it adds the
// column and the sweep's index, and an expiring relationship then round-trips.
func checkAddsExpiresColumn(t *testing.T, ds datastore.Datastore, hasColumn, hasIndex func() bool) {
	t.Helper()
	if !hasColumn() || !hasIndex() {
		t.Fatal("opening the old store didn't add the expires column and its index")
	}
	r := tuple.MustParse("doc:a#viewer@user:u")
	r.Expiration = tuple.ExpiresAt(time.Now().Add(time.Hour))
	rev, err := ds.Write(context.Background(), datastore.WriteRequest{Updates: []datastore.Update{{Op: datastore.Touch, Rel: r}}})
	if err != nil {
		t.Fatal(err)
	}
	for got, err := range ds.At(rev).Query(context.Background(), datastore.Filter{All: true}, datastore.Page{}) {
		if err != nil || got != r {
			t.Fatalf("read back %v, %v; want %v", got.Full(), err, r.Full())
		}
	}
}
