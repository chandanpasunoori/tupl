# Datastores

tupl stores relationships and schema versions through the `datastore.Datastore` interface. Every backend passes the suite in `datastore/conformance` unchanged:

```go
func TestConformance(t *testing.T) {
	conformance.Run(t, conformance.Backend{
		Open:   func(t *testing.T) datastore.Datastore { return openTestStore(t) },
		Expire: func(t *testing.T, ds datastore.Datastore) { dropHistoryBeforeHead(ds) },
		Reopen: func(t *testing.T, ds datastore.Datastore) datastore.Datastore { return secondHandleOnSameStorage(ds) },
	})
}
```

`Reopen` is for backends that several processes or server instances share. The suite then runs the owner race and the revision-order check with writers split across two handles, checks that a watch on one handle sees writes made through the other, and checks that data survives closing the store.

## The contract

- **Atomic.** A write applies completely or not at all: its updates, its preconditions (checked against the state before it) and its postconditions (checked against the state it produces).
- **Serializable.** Concurrent writes behave as if they ran one at a time. Two requests that each remove a different owner of a two-owner account, each requiring an owner to remain, can't both succeed. On a database, bump one revision row at the start of every write transaction.
- **Revisions in commit order.** Every write that changes something gets the next revision. A reader that sees revision N sees every write below N. A write that changes nothing (touching what exists, deleting what's gone) returns the head and creates no revision.
- **Pinned reads.** `At(rev)` reads exactly the state at `rev`. A revision newer than the head or older than the history window fails with `ErrRevisionUnavailable`.
- **Watch.** `Watch(after)` yields every revision after `after`, in order, then waits for more. When `after` is outside the history it fails with `ErrRevisionUnavailable`. It never skips silently.
- **Filters.** An empty filter is an error. Reading everything needs `Filter{All: true}`, and Delete refuses `All`. In a subject filter, `ID: ""` matches any id including `*`, `ID: "*"` matches only the wildcard, `NonWildcard` excludes it, `Relation: nil` matches any subject relation, and `Relation: new("")` matches subjects without one.
- **Order.** Queries return relationships in key order (the canonical string) and page with `Page{After, Limit}`.
- **Deletes.** A delete by filter with `Limit` fails with `ErrTooMany` and deletes nothing when more match, unless `AllowPartial` is set. `DryRun` gives the same result and errors and writes nothing.
- **Schemas.** `WriteSchema` stores a version at the next revision if `IfSchema` names the current schema's revision (0 for none). A relationship write with a non-zero `IfSchema` fails with `ErrSchemaChanged` if the schema moved.
- **Errors.** Malformed requests wrap `ErrInvalid`. Failed conditions are `*ConditionError`, which wraps `ErrPrecondition`. `Create` of an existing relationship wraps `ErrAlreadyExists`.

## Backends

| Backend | Notes |
| :-- | :-- |
| memory | MVCC versions per relationship, forward and reverse indexes, a retention window (default one hour). One process only. |
| SQLite | One file in WAL mode, pure-Go driver. Writers use `BEGIN IMMEDIATE` on a single-connection pool, so writes serialise across processes too; readers use their own pool. Watch polls every 100ms for other processes' writes; writes through the same Store wake it at once. |
| PostgreSQL | Writers lock the head row (`SELECT ... FOR UPDATE`) first, so they run one at a time. Reads are short REPEATABLE READ transactions. Keys use `COLLATE "C"`, so order is byte order whatever the database's collation. NOTIFY wakes watchers early; correctness comes from polling (default 1s), and the listener polls again after every reconnect, since notifications sent while it was down are lost. |
| MongoDB | Needs a replica set (one node is enough). One document per version, with `_id` = the relationship's key, a space and the creating revision in 16 hex digits: a space sorts below every key character, so the versions of a relationship are one contiguous `_id` range and an exact lookup is an `_id` index scan. Writes are transactions that first increment the head document, so writers conflict and the driver retries all but one. Each read is one aggregation at snapshot read concern that also returns the head document (`$unionWith`), so a page and its range check come from one snapshot. Commit times come from the server's clock. A change stream on the revisions collection wakes watchers; polling (default 1s) is what makes Watch correct. Compaction advances the oldest readable revision before it deletes anything. |
| Redis | Tested on Valkey 9.2; uses only commands Redis 7.2 also has; not tested on Redis itself. Every operation is one Lua script, so writes are atomic and serialised, and a read checks its revision in the same script that returns its rows. `v:<key>` holds a relationship's versions, so an exact lookup reads one key. The indexes are sorted sets of keys read by lexical range: one per resource relation, per subject, per resource type and per subject type, each scanned by prefix and never filtered in full. One stream entry per revision feeds Watch; compaction trims it, so a watch from before the history fails rather than skipping. Commit times come from the server's `TIME`. A script blocks the whole server while it runs, so one Delete removes at most 10,000 relationships: more fails with ErrTooMany unless AllowPartial is set, which deletes 10,000 and reports More. Reads look at no more than 2,000 keys per script call. |

SQLite and PostgreSQL share `datastore/internal/sqlstore`: each row carries the revisions that created and deleted it, reads at a revision filter on them, a filter that names one relationship is a primary-key lookup, long reads run as batches of 1000, one statement each, Watch rebuilds changes from the version columns, and compaction runs in the background.

Every backend's exact-relationship lookup must hit its primary key: the Postgres primary key, the MongoDB `_id` index, the Redis key. A single-batch read is one statement and one round trip: the head row LEFT JOINed with the batch, so the history check and the rows come from one snapshot, and an empty batch still reports whether its revision was in range. Read statements are prepared once per query shape.

A check asks one relation several things at once: is the subject there, is its type's wildcard, and which subject sets are. A store that answers over the network implements `datastore.BatchReader`, whose `QueryEach` reads for several filters in one round trip: SQL ORs them in one statement, MongoDB in one aggregation's `$or`, and Redis reads up to 100 filters with one script call, all the calls in one pipeline. Each filter gets every relationship that matches it, as reading it alone would. A store without it, such as the in-memory one, is read one filter at a time.

A lookup asks the same of thousands of resources at once. Before it checks a chunk of candidates, as many as its limit, it reads what those checks will need, one hop at a time: the candidates' relations, then the folders, teams and other objects they lead to, each hop in one `QueryEach`. The answers go into a read cache under the expiry filter, which the checks then read from, unchanged. BulkCheck reads ahead the same way for its items, and each item's check then reads from that, with an evaluator of its own so that what it notes for the cache is its own. A hop's filters differ only in their resource ids, and a lookup's walk back from its subject reads a level at a time whose filters differ only in their subject ids, so `datastore.Coalesce` groups filters by shape, a check's probe joining the larger of its two groups, by object or by subject: SQL reads a shape with one `res_id IN (...)` or `subj_id IN (...)` condition and MongoDB with one `$in`, 4,000 filters to a statement or aggregation. SQL reads a statement 5,000 rows at a time, paged by key; MongoDB reads its aggregation unsorted to the end of its cursor, because an `$or` sorted by `_id` leads the planner to walk the `_id` index rather than search each clause's own, and it sends a batch of more than 16 clauses as one aggregation per index, each told to use it: left to itself, the planner plans every branch of a big `$or` against every index, which took 2 s for a bulk check's 4,000 branches on 100,000 relationships, against 35 ms; Redis gives each script call a budget of 5,000 keys in all, so that no call holds the server up for long, and reads the filters a call didn't finish on from where each stopped, in the next pipeline. Conformance holds every store to the same answers, including waves of 4,000 and 4,801 filters that match about 6,800 and 8,200 relationships and a walk's level of 2,200 filters, and the SQLite, PostgreSQL and MongoDB tests check that the batched read, a wave's and a walk's coalesced reads use the indexes.

`conformance.Bench` measures reads on a store where one document has 20,000 viewers and one viewer holds 20,000 grants:

| Backend | exact hit | exact miss | subject sets |
| :-- | --: | --: | --: |
| memory | 0.4µs | 0.25µs | 0.4µs |
| SQLite (file, WAL) | 8.7µs | 6.8µs | 11µs |
| PostgreSQL 18 (unix socket) | 38µs | 36µs | 49µs |
| MongoDB 9.0 (single-node replica set, loopback) | 150µs | 141µs | 161µs |
| Valkey 9.2 (loopback) | 60µs | 56µs | 61µs |

## Testing against real databases

`make dbs-start` starts throwaway servers, and `make dbs-stop` stops them:

- PostgreSQL in `$TMPDIR/tupl-pg-icu`: port 54329, socket in the data dir, no TCP listener, and an ICU `en-US` collation, so a missing `COLLATE "C"` fails the tests.
- MongoDB in `$TMPDIR/tupl-mongo`: a single-node replica set on 127.0.0.1:27317.
- Redis (or Valkey) in `$TMPDIR/tupl-redis`: 127.0.0.1:6389, with AOF and fsync on every write.

None of them runs as a system service. `make check` and `make test-all` start them and set `TUPL_TEST_POSTGRES`, `TUPL_TEST_MONGO` and `TUPL_TEST_REDIS`. A backend's tests skip only when its variable is unset, and fail when it is set but the server doesn't answer. `scripts/mutants.sh` starts them too, so no mutant survives by skipping.

## Expirations

Every backend keeps each version's expiration, in microseconds, and the conformance suite checks the same behaviour on all of them: an expired relationship is absent to Create, Touch, the conditions and delete-by-filter, Touch with a different expiration writes a new version, and a time with microseconds comes back exact.

| Backend | Where the expiration lives | Index of the live ones that expire |
| :-- | :-- | :-- |
| memory | on each version | none; the sweep scans |
| SQLite, PostgreSQL | an `expires` column, 0 for none; a store made before expirations gets it when opened | `rel_expires`, partial: `expires > 0` on live rows |
| MongoDB | an `x` field, absent for none | `x_live`, partial: `x > 0` on live versions |
| Redis | a third field of each version in `v:<key>` | the `x` sorted set, by expiration |

Redis scripts keep expirations as strings, since Lua and cjson print numbers with 14 significant digits, fewer than a microsecond time has.

`DeleteExpired` deletes expired relationships for the server's sweep, in one revision, the earliest expirations first. SQL and MongoDB read the candidates through the index first, outside the write lock, then delete each one only if it is still live and still expired, so a Touch that lands in between is never undone; a test hook puts a Touch exactly there. Redis does both in one script, and lets each version, not the index, decide: an index entry that doesn't match is put right. The memory store holds its lock throughout.

## Durability

- **memory**: none; the data lives in the process.
- **SQLite**: `synchronous=FULL` in WAL mode, so a committed write survives a crash.
- **PostgreSQL and MongoDB**: as the server is configured. MongoDB writes use majority write concern.
- **Redis**: as the server is configured, and tupl logs the setting when it opens the store. With `appendonly yes` and `appendfsync always`, no acknowledged write is lost, and a test kills the server and checks that. With `appendfsync everysec`, a crash may lose up to a second of acknowledged writes. With AOF off, a crash loses everything since the last snapshot.
