# Server

`tupl serve` runs the API. One set of handlers speaks gRPC, gRPC-Web and the Connect protocol, so any language can call it with a plain HTTP POST of JSON. Health, readiness and metrics are on a separate listener.

```
tupl key new --scope admin --name ops        # prints the key once, and its keys-file line
tupl serve --datastore sqlite:/var/lib/tupl/tupl.db --keys-file /etc/tupl/keys
```

## Calling it

Every RPC is a POST to `/tupl.v1.<Service>/<Method>`. With `Content-Type: application/json` the body and the reply are JSON. Field names are lowerCamelCase in replies, and snake_case is also accepted in requests.

```
POST /tupl.v1.PermissionsService/Check
Content-Type: application/json
Authorization: Bearer tupl_...

{"resource":{"type":"document","id":"readme"},"permission":"view","subject":{"type":"user","id":"alice"}}
```

```
200 OK
{"result":"RESULT_HAS_PERMISSION","allowed":true,"checkedAt":"AQAAAAAAAAAH..."}
```

A failure has an HTTP error status and a body of `{"code":"invalid_argument","message":"..."}`. Ids travel only in JSON bodies, never in URL paths. gRPC clients use the same paths over HTTP/2; the public listener accepts unencrypted HTTP/2 for plaintext gRPC.

**Browsers:** tupl doesn't answer CORS, so a page can call it only on the page's own origin: route `/tupl.v1.*` to tupl in the reverse proxy that serves the page. A browser refuses a page on any other origin at the preflight, before the request reaches tupl. Keep API keys out of pages served to the public: anyone can read them there.

**The client rule:** treat anything except an explicit `RESULT_HAS_PERMISSION` as a denial. That includes `RESULT_UNSPECIFIED`, a value your client doesn't know, a missing field and any error. `allowed` is true exactly when the result is `RESULT_HAS_PERMISSION`.

Services: PermissionsService (Check, BulkCheck, Expand, LookupResources, LookupSubjects), RelationshipsService (WriteRelationships, DeleteRelationships, ReadRelationships, ImportRelationships, ExportRelationships), SchemaService (ReadSchema, WriteSchema, ValidateSchema, DiffSchema) and WatchService (Watch). The protos are in `proto/tupl/v1`.

## Lookups

LookupResources returns the ids of the objects of a type on which a subject has a permission. LookupSubjects returns the ids of the subjects of a type, among those the store mentions, that have a permission on an object. It also returns `everyoneElse`, which says whether a subject the store never mentions has it, for example through a wildcard. Both page with `limit` and `cursor`, and the cursor pins the revision of the first page. LookupResources finds its candidates by walking back from the subject: the relationships that name it or its type's wildcard, the subject sets those give it, the permissions that use what it reached, and the objects whose arrows lead there. The walk reads a level at a time, in one batched read where the store batches. It then checks each candidate, so exclusions and intersections are applied exactly as in Check. On a store that batches its reads (PostgreSQL, SQLite, MongoDB, Redis), it first reads what a chunk of checks will need, as many candidates as the page's `limit`, one hop at a time, each hop in one batched read, so a chunk costs a round trip or a few per hop rather than dozens per check; the checks then read from that, unchanged ([datastore.md](datastore.md) has how). Its cost grows with what the subject can reach, not with the number of objects of the type. (Before this, it checked every object of the type.) The server keeps each walk's sorted candidates in a cache, by revision, subject, resource type and permission, so a lookup's later pages only check: their cursor pins the revision, and a revision never changes. The cache holds at most `walk_cache_bytes` (64 MiB by default) and drops the least recently used walk first. A page whose walk was dropped, or that reaches another instance of the server, walks again and gets the same answer. LookupSubjects walks the other way, forward from the object: the relationships on the permission's relations, the subject sets and arrows they lead to, leaving out the subtracted side of each exclusion. It checks only the subjects of the type that walk names. Like LookupResources, it walks a level at a time and reads ahead for each chunk of its candidates' checks, so on a store that batches a page costs a few round trips. At the target size, listing the 1,440 or so users who can view a document takes 0.45 s at the median on PostgreSQL, 0.31 s on MongoDB and 0.36 s on Redis, against 2.0 s, 12.8 s and 4.3 s before it batched (20 documents, through the evaluator). A wildcard of the type on the way grants every subject, so then it checks every subject the store mentions, as it did before. At the target size, listing a document's viewers takes 85 ms at the median against 677 ms for checking every user (`BenchmarkLookupSubjectsTarget`, memory).

## Streams

ExportRelationships and Watch stream their replies. Over HTTP/1.1 with JSON, each message is a 5-byte envelope (1 flag byte, a big-endian uint32 length) followed by the JSON. The last envelope has flag `0x02` and carries the end of the stream, with an error if there was one.

A Watch that ends with an error means the client's view may be stale, for example because its token is older than the store's history. A client that caches anything must flush the cache and start again from a fresh read. The server does the same with its own cache when its change feed breaks.

## Consistency

Every read takes a `consistency`, and every reply names the revision it read at (`checkedAt`, `readAt`) or wrote (`writtenAt`, `deletedAt`). Those revision tokens are opaque.

| Mode | Reads at |
| :-- | :-- |
| unset or `minimizeLatency` | the newest revision this server has seen on its change feed, if the feed was confirmed current within `max_staleness` (default 5s); otherwise the head |
| `atLeastAsFresh: token` | that revision or a newer one. Use the token from your own write to read your writes, on any server instance |
| `atExactSnapshot: token` | exactly that revision |
| `fullyConsistent` | the head |

A token newer than the store's head is refused with `failed_precondition`, because it is forged or from another store. A token from another store is refused with `invalid_argument`. A revision outside the store's history is refused with `failed_precondition`.

Writes on one instance reach the others through the change feed. A minimize_latency read on another instance lags a write by at most `max_staleness` plus the datastore's poll interval, and usually by the poll interval alone (tens of milliseconds for SQLite). Check results are cached by revision. A result at a revision never changes, so nothing is purged on writes: reads move to the new revision once a committed write arrives on the feed. A check that read a relationship under a [caveat](schema.md#caveats) isn't cached, since another context could answer it differently; one that read none is cached whatever its context.

## API keys

The keys file holds one key per line: `sha256:<hex> <scope> <name>`. It holds only the SHA-256 of each key, never the key itself. The server compares hashes in constant time and logs only key names. `tupl key new` makes a key and prints it once, with its line for the keys file.

| Scope | Allows |
| :-- | :-- |
| `check` | Check and BulkCheck, answering allowed or denied only |
| `read` | also Check with `explain`, Expand, the lookups, ReadRelationships, ExportRelationships, ReadSchema, ValidateSchema, DiffSchema and Watch |
| `write` | also WriteRelationships |
| `admin` | also WriteSchema, ImportRelationships and DeleteRelationships (delete by filter) |

An explanation reveals stored relationships such as memberships and bans, so a check-scoped key asking for one is refused. A missing or unknown key gets `unauthenticated`, and too small a scope gets `permission_denied`. `--insecure-no-auth` gives every request admin scope; it is for local development only.

## Errors

Errors about the request keep their message. When the datastore fails, the reply is `unavailable` with a fixed message, and the real error goes to the server log with a request id. Every reply carries that id in the `Tupl-Request-Id` header.

Several errors share a code, so an error reply also says which one it is in the `Tupl-Error-Reason` header:

| Reason | Code | Meaning |
|---|---|---|
| invalid | invalid_argument | the request, a relationship or a schema is malformed or not allowed by the schema |
| bad_token | invalid_argument | the token is malformed or from another store |
| already_exists | already_exists | a Create found the relationship |
| schema_changed | aborted | the schema changed during the write; retry it |
| precondition | failed_precondition | a write's condition failed |
| too_many | failed_precondition | a delete matched more than its limit |
| revision_unavailable | failed_precondition | the token's revision is outside the store's history |
| future_token | failed_precondition | the token is newer than the store's head |
| no_schema | failed_precondition | no schema has been written |
| orphans | failed_precondition | the schema change would strand stored relationships |
| cycle | failed_precondition | the answer is undefined: a cycle through a subtraction |
| max_depth, max_work | resource_exhausted | the check went over the server's limits |

Errors with no reason, such as permission_denied or a request over a size limit, are told apart by code alone.

## Limits

| Setting | Default | Error |
| :-- | --: | :-- |
| `max_body_bytes` | 4 MiB | `resource_exhausted`: message size is larger than configured max |
| `max_reply_bytes` | 64 MiB | `resource_exhausted`: message size N exceeds sendMaxBytes M (after compression, when the reply is compressed) |
| `max_schema_bytes` | 1 MiB | `schema has N bytes; the limit is M`, for WriteSchema, ValidateSchema and DiffSchema |
| `max_bulk_check_items` | 1000 | `bulk check has N items; the limit is M` |
| `max_page_size` | 1000 | `limit N is over the maximum page size M` (0 asks for the maximum) |
| `max_write_updates` | 1000 | `write has N updates and conditions; the limit is M` |
| `max_import_batch` | 10000 | `import batch has N relationships; the limit is M` |
| `max_depth`, `max_work` | 50, 100000 | `resource_exhausted`, per check |

An explanation lists at most 10 children under a node and 10,000 nodes in all, the levels nearest the root first; `more` counts what it leaves out. Each node's expression text is cut at 120 bytes, ending in "…". Expand's tree has the same cut, and an expansion of more than 100,000 nodes fails with `resource_exhausted`. A schema's expressions are limited too: see [the schema docs](schema.md#permissions).

## Admin listener

`/healthz` answers while the process runs. `/readyz` fails while the datastore doesn't answer. `/metrics` serves Prometheus metrics:

- `tupl_checks_total{result}`, with results allowed, denied and error;
- `tupl_check_duration_seconds`;
- `tupl_check_cache_requests_total{outcome}`, with outcomes hit and miss;
- `tupl_datastore_errors_total`;
- `tupl_feed_resets_total`;
- `tupl_feed_revision`;
- `tupl_walk_cache_requests_total{outcome}` (hit or miss), `tupl_walk_cache_evictions_total` and `tupl_walk_cache_bytes`, for the lookups' walk cache;
- `tupl_compared_checks_total{outcome, resource_type, permission}` and `tupl_mismatches_unlogged_total`, for checks compared with another system's decision ([below](#comparing-with-another-system));
- `tupl_expired_swept_total`, `tupl_expiry_sweep_lag_seconds` and `tupl_expiry_sweep_last_success_timestamp_seconds`, for the [expiry sweep](operations.md#the-expiry-sweep);
- the Go and process metrics.

The public listener doesn't serve these paths.

## Decision logs

With `decision_log` set (a file, or `-` for stderr), the server writes sampled checks as JSON lines. Each line has the time, the request id, the key name, the request, the result, the revision, the duration and the explanation. Allowed and denied checks have separate sampling rates (`allowed_sample_rate` 0.01 and `denied_sample_rate` 0.1 by default), so refusals stay visible, and errors are always logged.

## Comparing with another system

Before you switch an application over to tupl, and for as long as the old system still runs after the switch, send its decision with each check: `legacy_allowed` in a `Check` request or a `BulkCheck` item (`.ComparedWith(allowed)` in Go). tupl's answer doesn't change, and tupl enforces nothing: your application decides which answer to act on. The server compares the two and counts the outcome in `tupl_compared_checks_total`:

| `outcome` | Meaning |
| :-- | :-- |
| `agree` | both allow, or both deny |
| `tupl_allows` | tupl allows what the old system denies: tupl is wider |
| `tupl_denies` | tupl denies what the old system allows: tupl is narrower |
| `error` | tupl failed to answer; `resource_type` and `permission` are empty, so a request can't add series |

Every disagreement is written to the decision log, whatever the sampling rates, up to `mismatch_log_per_second` (100 by default) so that a broken schema can't flood it. A disagreement left out counts in `tupl_mismatches_unlogged_total`, as does every disagreement when no decision log is set. Its explanation is computed only once its line is admitted, so a flood costs no explanations. A line has the usual fields, plus `legacy_allowed`, `outcome`, and `cause`, a one-line reason in a form that groups alike disagreements:

- when tupl allows, `via` and the shape of the path that grants access: the relationships on it, with ids left out and a repeated step written once, such as `via document#parent@folder > folder#viewer@group#member > group#member@user`. A wildcard shows as `user:*`;
- when tupl denies, the first that fits: `unknown_subject` (no relationship names the subject, so it was likely never imported), `unknown_resource` (no relationship is about the resource), `excluded document#banned` (an exclusion took away what its base gave), `intersection document#approved` (an intersection had the terms before this one, but not this one), or `no_grant`.

Alert on any `tupl_allows`, for example `increase(tupl_compared_checks_total{outcome="tupl_allows"}[10m]) > 0`, and watch the share of `tupl_denies` fall as the import completes.

## The playground

With `playground` set, the public listener also serves the browser playground at `/playground/`. It is static files only: the playground runs tupl's engine, compiled to WebAssembly, in the browser, and calls nothing on the server. Its replies carry the same content security policy as the website, as a header. The engine is sent gzipped when the browser accepts that. It is off by default, so a public listener serves only the API unless asked.

Only a tupl built with `make tupl`, or downloaded from a [release](https://github.com/chandanpasunoori/tupl/releases), has it, because the playground's files are embedded with a build tag after the website build makes them: about 2 MB more (41,128,786 bytes against 39,129,010 on darwin/arm64, or 27.8 against 25.8 MB stripped). A plain `go build` or `go install` leaves it out. Such a tupl refuses `playground: true` at startup, and `tupl playground`, with exit status 2 and "this tupl was built without the playground; build it with make tupl".

The playground's **At** field sets the moment its checks judge [expirations](schema.md#expiring-relationships) at; empty, each check judges at the browser's time. A share link and an exported validation file keep it, as `now`, so a link answers the same whenever it is opened. The "Access that expires" sample shows it.

`tupl playground [file.yaml]` serves the same playground on its own, on 127.0.0.1 and a free port (`--addr` to choose), and prints its address. Given a validation file, the address carries the file's schema, relationships and assertions after the `#`, as a share link does, so they never reach the server.

## Configuration

Settings come from a YAML file (`--config`), then `TUPL_*` environment variables, then flags. Each source overrides the one before. The names are the same in all three: `listen` in YAML is `TUPL_LISTEN` in the environment and `--listen` as a flag.

| Setting | Default |
| :-- | :-- |
| `datastore` | `memory`; or `sqlite:<path>`, `postgres:<dsn>`, `mongo:<uri>` (a replica set) or `redis:<url>` |
| `listen`, `admin_listen` | `:8080`, `:9090` |
| `keys_file`, `insecure_no_auth` | none, false |
| `max_staleness`, `cache_size` | `5s`, `100000` (`-1` turns the cache off) |
| `decision_log`, `allowed_sample_rate`, `denied_sample_rate` | none, 0.01, 0.1 |
| `mismatch_log_per_second` | 100 (`-1` logs none; they are still counted) |
| `walk_cache_bytes` | 64 MiB of lookups' walks kept between their pages (`-1` turns it off) |
| `expiry_sweep_interval`, `expiry_sweep_grace` | `1m`, `30s`: how often expired relationships are deleted from the store, and how long after its expiration one stays stored first (a negative duration such as `-1s` turns either off); see [operations](operations.md#the-expiry-sweep) |
| `playground` | false; true serves the browser playground at `/playground/` |
| `log_format` | `json`, or `text` |
| the limits above | as listed |

One more flag, `--stop-when-closed <fd>`, isn't a setting but a tie to the process that started the server: it names an inherited file descriptor whose other end that process holds, and the server stops when it closes, however that process exits. The SDK test helper uses it, so a test runner that dies never leaves a server running.
