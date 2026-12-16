# SDK conformance cases

Three shared files define what an SDK does. `cases/*.json` (below) run against a real server. `http-errors.json` lists replies that aren't successes: the status, headers and body, and the code, reason and number of sends of a write and of a read that each must give. `deny.json` lists check replies that must never be allowed. Each SDK's unit tests serve every row of both tables from a fake transport.

One reply is left out of `deny.json` on purpose: `{"result":2}`. Proto3's JSON mapping allows an enum as its number, and 2 is `RESULT_HAS_PERMISSION`, so Go's client, through protojson, reads it as allowed. TypeScript, Python, Rust, Java, C, C++ and Zig compare the name and deny it. Both are safe: the server only ever sends names, and a hostile server gains nothing from the number it couldn't get by sending the name.

Every SDK runs the JSON files in `cases/` against a real server, and the Go runner also runs them against the embedded engine. A case passes in one SDK only if it passes in all of them, so the files define what an SDK does.

## Running a server

`testserver` (built by `make sdk-bin`, path in `$TUPL_TESTSERVER`) starts `tupl serve --datastore memory` on a random loopback port with a fresh key for each scope. It prints one line:

```json
{"url":"http://127.0.0.1:53121","admin":"http://127.0.0.1:53122","keys":{"check":"tupl_...","read":"tupl_...","write":"tupl_...","admin":"tupl_...","unknown":"tupl_..."}}
```

`admin` is the base URL of the server's admin listener, which serves `/metrics` with no key. `unknown` is well-formed but not on the server. The server stops when the helper's stdin closes. Start one helper per case, so every case starts from an empty store, and pass the case's `server` and `limits` entries as flags after `--`: `{"max-page-size": 2}` becomes `-- --max-page-size=2`. A runner skips only when `TUPL_TESTSERVER` is unset; `make` always sets it.

## A case

```json
{
  "name": "what the case covers",
  "skip": {"embedded": "why this runner can't run it"},
  "server": {"max-page-size": 2},
  "limits": {"max-depth": 3},
  "schema": "definition user {} ...",
  "relationships": ["document:readme#owner@user:alice"],
  "steps": [ ... ]
}
```

`server` holds server-only flags. `limits` holds evaluation limits (`max-depth`, `max-work`) that every runner applies: as server flags, and to the embedded engine with `WithLimits`.

Before the steps, the runner writes `schema` (saving its token as `$schema`) and grants `relationships` in one write (saving `$setup`), both with the admin key. A runner skips a case whose `skip` names it, and decides nothing else in code.

## A step

Every step has an `op` and may have:

- `key`: admin (the default), write, read, check, unknown, or none (no key);
- `consistency`: full (the default, so steps are deterministic), latest, `at_least:<token>` or `exact:<token>`. `$name` is a token an earlier step saved, and anything else is a literal token;
- `expired_deadline`: make the call with a deadline that has already passed;
- `page_size`: the page size of reads and lookups;
- `error` and `reason`: the call must fail with this code (invalid_argument, failed_precondition, ...) and, when given, this reason (precondition, no_schema, orphans, bad_token, ...);
- `save`: keep the call's token (writes and schema calls) under this name;
- `want`: what the call returns, compared as JSON;
- `legacy_allowed`, on a check and on each check of a check_all: true or false, another system's decision, which the runner sends with the SDK's option for it (`ComparedWith` in Go). When it is absent, the SDK sends nothing;
- `context`, on a check, each check of a check_all, a lookup and a lookup_subjects: a JSON object of caveats' parameters, which the runner sends as the request's context (`With` in Go). When it is absent, the SDK sends none;
- `missing`, on a check whose want is `"conditional"`: the parameters the answer must name as lacking, in order.

| op | fields | want |
|---|---|---|
| check | resource, permission, subject, legacy_allowed, context, missing | true when allowed, false when denied, `"conditional"` when a caveat the context doesn't decide stands in the way. The runner uses the SDK's call that tells the three apart (`Decide` in Go), so false is a denial. |
| check_all | checks: [{resource, permission, subject, legacy_allowed, context}] | [bool], each true only when allowed |
| explain | resource, permission, subject, relationships | bool. Every listed relationship must appear in the explanation tree. |
| grant, revoke | relationships | (none) |
| write | touch, create, delete; require, forbid (before) and ensure, ensure_none (after) filters | (none) |
| read | filter | relationship strings in key order, with their expirations |
| lookup | subject, permission, resource_type, context | resource ids in order: only those allowed, not those conditional |
| lookup_subjects | subject_type, permission, resource, context | subject strings in order, ending with `type:*` when every other subject of the type has it |
| expand | resource, relation | the sorted set of subjects anywhere in the tree |
| read_schema | | the schema text; without want, the case's schema |
| write_schema | schema, force, dry_run | {"orphans": total stranded, "warnings": count} |
| compared | | the checks the server compared, by outcome: `{"agree": 2, "tupl_allows": 1}`. The runner GETs `<admin>/metrics` and sums `tupl_compared_checks_total` by its `outcome` label over every other label, leaving out outcomes with a count of zero, so no comparisons is `{}`. Only a runner against a server can run it. |

A filter is `{"resource_type", "resource_id", "relation", "subject": {"type", "id", "relation", "non_wildcard"}}`, with every field optional. Relationships, objects and subjects are strings: `document:readme#owner@user:alice`, `document:readme`, `team:eng#member`.

A relationship that expires ends in `[expiration:<RFC 3339 time>]`: `document:readme#viewer@user:alice[expiration:2100-01-01T00:00:00.123456Z]`. The runner sends that time as the relationship's expiration. A `read` returns each relationship in the same form, its expiration in UTC with no trailing zeros in the fraction, and no fraction for a whole second: `2101-02-03T04:05:06.7Z`, `2100-06-01T12:30:00Z`.

A relationship under a caveat ends in `[name]`, or `[name:<JSON object>]` with the context stored with it, before any expiration: `document:readme#viewer@user:alice[on_net:{"cidr":"10.0.0.0/8"}][expiration:2100-01-01T00:00:00Z]`. The runner sends the caveat's name and its context. A `read` returns the context as compact JSON with its keys sorted at every level. Beyond that, languages write JSON differently: the API carries numbers as doubles, which they print differently, and Go escapes `<`, `>` and `&` where the others don't. So a case's contexts hold only strings without those characters, booleans, lists and objects.

The Go runner refuses a case file that would check nothing on some step, so no runner has to:
- an unknown field, op, code, reason or limit;
- a read op (check, check_all, explain, read, lookup, lookup_subjects, expand) with neither `want` nor `error`;
- `save` on an op that returns no token (only grant, revoke, write, read_schema and write_schema do);
- a `reason` without an `error`, or an `error` step with `want` or `save`;
- a compared step without `want`, or with `error`;
- `legacy_allowed` on a step whose op isn't check (a check_all carries it on its checks).

## Reasons no case can reach

A case can produce every reason in the server's table except four, which depend on timing or on a store's internals. They are tested in Go only:

| Reason | Where |
|---|---|
| future_token | a token past the head needs the store's id: `TestEngineRefusesFutureTokens`, and the server's `TestConsistency` |
| revision_unavailable | needs compaction on a clock: the server's `TestConsistency`, and the datastore conformance suite |
| schema_changed | needs a schema change between two steps of one write: `TestWriteRetriesOnce`, and the datastore suite |
| too_many | needs a delete over its limit: the datastore suite (`Delete`) |
