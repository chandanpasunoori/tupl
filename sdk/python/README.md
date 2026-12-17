# tupl for Python

A client for a tupl server, sync (`Client`) and async (`AsyncClient`), over the server's HTTP/JSON API. Python 3.12 and later; the one dependency is httpx.

Install it with `pip install tupl-client` or `uv add tupl-client`, and import it as `tupl`: PyPI counts `tupl` as the same name as an existing project.

```python
import os
from tupl import Client, at_least, ensure, delete, match, subjects, user

with Client("http://localhost:8080", key=os.environ["TUPL_KEY"]) as z:
    tok = z.grant(user("alice").as_("editor").on("document", "readme"))
    # Read at least as fresh as the grant, so the check sees it.
    ok = z.using(at_least(tok)).check(user("alice").can("edit").on("document", "readme"))

    for id in z.lookup(user("alice").can("view").all("document")):
        print(id)
    for s in z.lookup_subjects(subjects("user").can("view").on("document", "readme")):
        print(s)

    # Atomic: remove alice only if the document keeps an owner.
    z.write(delete(user("alice").as_("owner").on("document", "readme")), ensure(match("document", "readme", "owner")))
```

`AsyncClient` has the same methods, awaited, with `async for` over `read`, `lookup` and `lookup_subjects`.

`examples/quickstart.py` runs against a server: `TUPL_URL=... TUPL_KEY=... uv run python examples/quickstart.py`.

## The API

| Concept | Python |
|---|---|
| check | `check(user("alice").can("edit").on("document", "readme"))`, a `bool` |
| decide | `decide(req)`, a `Decision`: allowed, denied, or conditional with what it lacks |
| check many | `check_all([...])`, a `list[bool]` |
| explain | `allowed, explanation = explain(req)` |
| grant, revoke | `grant(*rels)`, `revoke(*rels)`, each returning a token |
| write with conditions | `write(create(r), require(f))`; also `touch`, `delete`, `forbid`, `ensure`, `ensure_none` |
| read | `read(match("document", "readme", "editor"))`, an iterator |
| lookup resources | `lookup(user("alice").can("view").all("document"))`, an iterator of ids |
| lookup subjects | `lookup_subjects(subjects("user").can("view").on("document", "readme"))`; a last `user:*` means every other user too |
| expand | `expand("document", "readme", "view")` |
| schema | `text, token = read_schema()`; `write_schema(text, dry_run=True, force=False)` |
| consistency | `z.using(at_least(tok))`; also `latest()` (the default), `exact(tok)`, `full()` |
| errors | `TuplError` with `code`, `reason`, `request_id` |
| options | `Client(url, key, timeout=10.0, page_size=0, retry_backoff=0.1)`; every call takes `deadline=` (a `time.time()` value) |

`as_` and `obj` (for an object subject, `obj("team", "eng").rel("member")`) have the underscore and short name because `as` is a keyword and `object` is a builtin. Values are frozen dataclasses. Wherever one is taken, a dict with exactly its fields works too: `{"resource_type": "document", "relation": "owner"}` for a `Filter`.

## Comparing with another system

While another system still decides access, send its decision with each check. tupl's answer doesn't change: the server compares the two, counts the outcome and logs a disagreement ([server docs](https://github.com/chandanpasunoori/tupl/blob/main/docs/server.md#comparing-with-another-system)).

```python
ok = z.check(user("alice").can("edit").on("document", "readme").compared_with(legacy_allowed))
```

`check_all` takes it on each check, and a dict as `legacy_allowed`. A check without it (`legacy_allowed=None`) sends none.

## Expiring relationships

A relationship can stop counting at a set time, where the schema lists its subject type `with expiration` ([schema docs](https://github.com/chandanpasunoori/tupl/blob/main/docs/schema.md#expiring-relationships)). `until` takes a timezone-aware `datetime`:

```python
from datetime import UTC, datetime, timedelta

z.grant(user("alice").as_("viewer").on("document", "readme").until(datetime.now(UTC) + timedelta(days=7)))
```

A `Relationship` holds it as `expires_at`, a dict as `"expires_at"`. A naive `datetime` is refused, since its zone would be a guess, and so is one at or before 1970. Reads leave out relationships that have expired, and give the rest their `expires_at` as a `datetime` in UTC, exact to the microsecond. `str(r)` ends in `[expiration:2026-12-31T00:00:00Z]` for one that expires.

## Caveats

A relationship can hold only under a condition: a caveat the schema declares in CEL and allows on the subject type `with` its name ([schema docs](https://github.com/chandanpasunoori/tupl/blob/main/docs/schema.md#caveats)). `caveated` takes the caveat's name and, optionally, a context stored with it, a dict of some of its parameters. A check gives the rest with `with_` (the underscore as in `as_`):

```python
z.grant(user("alice").as_("viewer").on("document", "readme").caveated("on_net", {"cidr": "10.0.0.0/8"}))

ask = user("alice").can("view").on("document", "readme")
ok = z.check(ask.with_({"user_ip": "10.1.2.3"}))
d = z.decide(ask)
if d.result == "conditional":
    print("needs", d.missing)  # ('user_ip',)
```

Where a relationship stores a parameter the request's context also gives, the stored one wins. `check` and `check_all` allow only what is allowed: a conditional answer, one that rests on a parameter the context doesn't give, is `False`. `decide` tells it apart: a `Decision` whose `result` is `"allowed"`, `"denied"` or `"conditional"`, with `missing`, the parameters a conditional answer lacks, sorted. `explain` marks each node of its explanation that is neither allowed nor denied, because it rests on a caveat the context leaves undecided or one that failed, as `conditional`. `lookup` and `lookup_subjects` take a context the same way, and return only what is allowed. A `Relationship` holds its caveat as `caveat`, a `Caveat(name, context)`, and a dict as `"caveat": {"name": ..., "context": {...}}`. A context is a dict JSON can encode, without NaN; an empty one is none. `str(r)` writes the caveat before any expiration, its context as compact JSON with the keys sorted: `[on_net:{"cidr":"10.0.0.0/8"}]`.

## Behaviour

These rules are the same in every tupl SDK.

- **Deny unless explicit.** A check is allowed only when the server answers `RESULT_HAS_PERMISSION`. Every other answer is a denial, including a conditional one, a value the client doesn't know and a missing result.
- **Inputs are checked at run time:** an unknown write op, an unknown consistency mode, or an unknown field or a wrong type in a value or a dict is a `TuplError` (`invalid_argument`) before anything is sent.
- **Timeouts.** Every request has a timeout, 10 seconds by default and applied to each page of an iterator. It bounds the whole exchange, however slowly the reply comes. httpx's timeouts bound each read, so the sync client runs each exchange on a worker thread that it waits for only until the deadline, and stops the worker through httpcore's trace hook, so nothing is sent after the deadline, even when the lookup was slow; the async client uses `asyncio.timeout`. The server is told the time left (`Connect-Timeout-Ms`), so it stops work when you give up. A passed deadline is `deadline_exceeded`, and isn't retried. `deadline=` is a `time.time()` value, kept on the monotonic clock once the call starts.
- **Retries.** Reads are retried on `unavailable` and `aborted`. Writes are retried only when nothing was written: the server answered `aborted` because the schema changed, or no connection was made. An `unavailable` after a write was sent is raised to you, because a retry could undo a revoke someone made in between. At most 3 attempts, with jittered backoff (100ms doubling, up to 2s), never past the deadline.
- **Replies that aren't successes** are read as Connect reads them: a proxy's bare 409 is `unknown`, not `aborted`. See docs/sdks.md.
- **Keys** never appear in a client's repr or in an error, its traceback included, even with `capture_locals`. The key lives only in a closure.
- **User-Agent** is `tupl-python/<version>`.

## Development

```
make sdk-python    # uv lock --check; a locked environment each for Python 3.12 and 3.15; ruff; pytest on both
```

uv never downloads an interpreter here (`UV_PYTHON_DOWNLOADS=never`). The tests include the SDK conformance cases (`sdk/conformance/cases`), for both clients, and the table of error replies (`sdk/conformance/http-errors.json`). They run against a real `tupl serve` that `$TUPL_TESTSERVER` starts. `make sdk-check` sets it; without it, the tests build the helper with `go`.
