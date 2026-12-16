# Operations

Running `tupl serve` for real: choosing a datastore, running several instances, watching it, rotating keys, changing the schema and taking backups. [The server docs](server.md) list every setting, metric and limit this page refers to.

## Choosing a datastore

| Datastore | Use it for |
| :-- | :-- |
| memory | tests, demos and the playground. One process, and the data is gone when it stops |
| SQLite | one machine. Several processes can share the file, and a committed write survives a crash |
| PostgreSQL | several instances, and the usual choice for production |
| MongoDB | several instances, if MongoDB is what you run. It needs a replica set; one node is enough |
| Redis or Valkey | several instances, if Redis is what you run. Set `appendonly yes` and `appendfsync always`, or a crash can lose acknowledged writes |

A check that isn't in the cache costs what the store's queries cost: from about 0.2 ms in memory to about 19 ms on MongoDB, at the spec's target size. See [the benchmarks](benchmarks.md) and [the datastores](datastore.md), which cover how each backend stores relationships and how durable it is.

Each store creates what it needs on first start: PostgreSQL its tables, MongoDB its indexes. So the database user needs the right to create them. By default, MongoDB uses the database `tupl`, and Redis puts every key under the prefix `tupl`.

## Running it

```yaml
# /etc/tupl/tupl.yaml
datastore: postgres:host=db.internal dbname=tupl user=tupl sslmode=verify-full
keys_file: /etc/tupl/keys
listen: :8080
admin_listen: 127.0.0.1:9090
decision_log: /var/log/tupl/decisions.jsonl
```

```
tupl serve --config /etc/tupl/tupl.yaml
```

- **Two listeners.** `listen` serves the API, and nothing else. `admin_listen` serves `/healthz`, `/readyz` and `/metrics`. Keep it off the public network.
- **TLS.** tupl serves plain HTTP, and HTTP/2 without TLS for gRPC. Put TLS in front of it: a reverse proxy, a load balancer or a service mesh.
- **Browsers.** tupl doesn't answer CORS. A page can call it only through its own origin's proxy, and an API key in a public page is public. See [calling it](server.md#calling-it).
- **Stopping.** On SIGTERM or Ctrl-C, tupl stops taking connections and gives requests in flight up to 10 seconds to finish.
- **Containers.** The Dockerfile and compose files in the repository are written, but haven't been run yet.

## Several instances

Instances share one datastore; the memory store can't be shared. Each instance keeps its own check cache and lookup walk cache, and learns of other instances' writes from the store's change feed. So any instance can serve any request, and a load balancer needs no affinity.

A read with the default consistency may lag a write made on another instance by the store's poll interval, and by at most `max_staleness` (5 seconds by default) plus that interval. When a read must see a write, pass the write's token as `atLeastAsFresh`, which works on any instance. See [consistency](server.md#consistency).

Each instance judges [expirations](schema.md#expiring-relationships) by its own clock. So for a moment around an expiration, two instances can answer differently, by as much as their clocks differ. Keep the clocks in step with NTP.

## The expiry sweep

An expired relationship is absent from every read from its expiration on, but stays stored until the sweep deletes it. Every `expiry_sweep_interval` (one minute by default), each instance deletes, in batches of 1,000, the relationships that expired more than `expiry_sweep_grace` ago (30 seconds by default). Every instance can sweep: they don't need to agree on a leader, because a sweep that finds nothing writes nothing.

The grace is there because each instance judges expiration by its own clock. Without it, an instance whose clock runs fast would delete a relationship that the others still count, and cut it short for everyone by its skew. Keep the clocks' skew well under the grace with NTP.

A sweep reads its candidates first, then deletes each one only if it is still live and still expired. A Touch that extends an expiration in the meantime is never undone.

- `tupl_expired_swept_total` counts the relationships deleted.
- `tupl_expiry_sweep_lag_seconds` is, after the last sweep, how long the oldest relationship it should have deleted has been due. It is 0 while the sweep keeps up.
- `tupl_expiry_sweep_last_success_timestamp_seconds` is when the last sweep finished without an error.

## History and tokens

Every store keeps superseded revisions readable for one hour, and `tupl serve` doesn't change that yet. A token older than that is refused with `failed_precondition`, reason `revision_unavailable`. A Watch that starts from it ends with an error. A client holding a token that old drops it and reads again, as one that caches anything must after a Watch error.

## Watching it

`/readyz` fails while the datastore doesn't answer, so take an instance out of rotation on it. `/healthz` only says the process runs. Alerts worth having, from `/metrics`:

| Alert on | Because |
| :-- | :-- |
| `increase(tupl_checks_total{result="error"}[5m]) > 0` | checks are failing, and failing checks are denials |
| `increase(tupl_datastore_errors_total[5m]) > 0` | the datastore is failing; the server log has each error with its request id |
| `increase(tupl_feed_resets_total[10m]) > 0` | the change feed broke and the caches were flushed. Now and then is fine; often means the store is struggling |
| `histogram_quantile(0.99, sum by (le) (rate(tupl_check_duration_seconds_bucket[5m])))` | check latency, against what you need |
| `tupl_feed_revision` far behind the other instances | an instance isn't hearing writes |
| `increase(tupl_compared_checks_total{outcome="tupl_allows"}[10m]) > 0` | in shadow mode, tupl allows something the old system denies |
| `tupl_expiry_sweep_lag_seconds > 90`, with the defaults: the interval plus the grace | the sweep has fallen behind; expired relationships pile up in storage, though no read counts them |
| `time() - tupl_expiry_sweep_last_success_timestamp_seconds > 180`, with the defaults: three intervals | the sweep keeps failing; the server log says why |

The check cache's hit rate (`tupl_check_cache_requests_total`) shows whether `cache_size` fits your traffic. The walk cache's (`tupl_walk_cache_requests_total`) does the same for `walk_cache_bytes`: a lookup's later pages should hit.

## Logs

The server logs JSON lines (`log_format: text` for people). Every reply carries a `Tupl-Request-Id` header, and the server logs an error with the same id, so a client's report finds its log line. A datastore error reaches the client only as `unavailable` with a fixed message; the details are in the log.

With `decision_log` set, tupl writes sampled decisions with their explanations: 1% of allowed checks, 10% of denied ones, and every error, by default. Decision lines name subjects and resources, so treat the file like any other access log.

## API keys

Give each service its own key with the least scope it needs: `check` for a service that only asks, `write` for one that also writes relationships, `admin` only for schema changes and imports. A check-scoped key can't ask for explanations, which reveal memberships and bans.

The server reads the keys file when it starts. To rotate a key:

1. Make a new key with `tupl key new --scope <scope> --name <name>`, and add its line to the keys file.
2. Restart the instances one at a time.
3. Move the client to the new key.
4. Remove the old key's line, and restart again.

The keys file holds only hashes, but the key itself is shown once. Store it in your secret manager.

## Changing the schema

```
tupl schema validate --strict new.zed     # type-check, and fail on warnings
tupl schema diff new.zed                  # what changes, and what it would strand
tupl schema write new.zed --dry-run       # the same answer the real write would give
tupl schema write new.zed
```

A write that would strand stored relationships is refused, with a count and examples of each kind. `--force` writes it anyway; the stranded relationships stay stored and grant nothing. A write of relationships that runs while the schema changes fails with `aborted`, reason `schema_changed`, and can be retried. To see what a schema change does to access before you write it, compare the server with itself under the new schema: `tupl compare server server --b-schema new.zed`.

To rename or retype a relation, change it in steps that never strand anything:

1. Add the new relation.
2. Write it, and backfill it with `tupl rel import`.
3. Move the permissions and your code to the new relation.
4. Delete the old relationships.
5. Remove the old relation.

## Backups and restores

The datastore's own backups (`pg_dump`, a copy of the SQLite file made with `sqlite3 .backup`, `mongodump`, Redis AOF or RDB files) keep everything, including the history that tokens name.

tupl's export is a datastore-independent copy:

```
tupl schema read > schema.zed
tupl rel export > relationships.txt      # every relationship at one revision, a line each
```

To restore it, write the schema, then import:

```
tupl schema write schema.zed
tupl rel import relationships.txt
```

A store restored this way is a new store. Its history starts again, and it refuses the old store's tokens as "from another store". Clients must drop the tokens they hold, and caches built from a Watch must start again.

## Capacity

Each instance holds its check cache (`cache_size`, 100,000 results by default) and its walk cache (`walk_cache_bytes`, 64 MiB by default) in memory. Lookups cost the most: a lookup's time grows with what the subject can see, and on a store reached over the network, checking the candidates is most of it. See [the benchmarks](benchmarks.md). `tupl compare` runs in memory, and needed 2.2 GB at the target size.
