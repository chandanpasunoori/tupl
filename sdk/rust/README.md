# tupl for Rust

A client for a tupl server, over its HTTP/JSON API: async ([`Client`]) and, with the `blocking` feature, blocking (`tupl::blocking::Client`). Built on reqwest; edition 2024.

The crate isn't published yet (`publish = false`). It will be `tupl-client` on crates.io, where `tupl` is taken, and you import it as `tupl`.

```rust
use tupl::{Client, Consistency, ensure, delete, match_, subjects, user};

let z = Client::new("http://localhost:8080", std::env::var("TUPL_KEY").ok().as_deref())?;
let tok = z.grant(&[user("alice").as_("editor").on("document", "readme")]).await?;
// Read at least as fresh as the grant, so the check sees it.
let ok = z.using(Consistency::at_least(&tok)).check(&user("alice").can("edit").on("document", "readme")).await?;

// Streams: lookup, lookup_subjects and read.
let ids = z.lookup(&user("alice").can("view").all("document"));
let people = z.lookup_subjects(&subjects("user").can("view").on("document", "readme"));

// Atomic: remove alice only if the document keeps an owner.
z.write(&[delete(&[user("alice").as_("owner").on("document", "readme")]), ensure(match_("document", "readme", "owner"))]).await?;
```

`examples/quickstart.rs` runs against a server: `TUPL_URL=... TUPL_KEY=... cargo run --example quickstart`.

## The API

| Concept | Rust |
|---|---|
| check | `check(&user("alice").can("edit").on("document", "readme")).await`, a `Result<bool>` |
| decide | `decide(&req).await`, a `Result<Decision>`: `Allowed`, `Denied` or `Conditional { missing }` |
| check many | `check_all(&[...])`, a `Result<Vec<bool>>` |
| explain | `let (allowed, explanation) = explain(&req).await?` |
| grant, revoke | `grant(&[rels])`, `revoke(&[rels])`, each returning a token |
| expiring relationships | `user("alice").as_("viewer").on("document", "readme").until(t)`; the field is `expires_at` |
| caveats | `user("alice").as_("viewer").on("document", "readme").caveated("on_net", ctx)`, the field `caveat`; a context on a check or a lookup with `.with(ctx)` |
| write with conditions | `write(&[create(&[r]), require(f)])`; also `touch`, `delete`, `forbid`, `ensure`, `ensure_none` |
| read | `read(&match_("document", "readme", "editor"))`, a `Stream` |
| lookup resources | `lookup(&user("alice").can("view").all("document"))`, a `Stream` of ids |
| lookup subjects | `lookup_subjects(&subjects("user").can("view").on("document", "readme"))`; a last `user:*` means every other user too |
| expand | `expand("document", "readme", "view")` |
| schema | `let (text, token) = read_schema().await?`; `write_schema(text, SchemaOptions { dry_run, force })` |
| consistency | `z.using(Consistency::at_least(&tok))`; also `Latest` (the default), `Exact`, `Full` |
| deadlines | `z.with_deadline(instant)`: the calls end by then, or sooner at the timeout |
| errors | `tupl::Error` with `code()` (a `tupl::Code`, such as `Code::FailedPrecondition`, shown as `failed_precondition`), `reason()`, `request_id()` |
| options | `Client::builder(url).key(k).timeout(d).page_size(n).retry_backoff(d).http_client(c).build()` |

`as_` and `match_` have their underscores because `as` and `match` are keywords, and fields named for a type are `typ`. In blocking code, `tupl::blocking::Client` has the same methods without `.await`, with `Iterator`s in place of `Stream`s.

## Comparing with another system

While another system still decides access, send its decision with each check. tupl's answer doesn't change: the server compares the two, counts the outcome and logs a disagreement ([server docs](https://github.com/chandanpasunoori/tupl/blob/main/docs/server.md#comparing-with-another-system)).

```rust
let ok = z.check(&user("alice").can("edit").on("document", "readme").compared_with(legacy_allowed)).await?;
```

`check_all` takes it on each check. It is the request's `legacy_allowed` field; `None`, the default, sends none.

## Expiring relationships

A relationship can stop counting at a set time, on a relation whose schema lists the subject type `with expiration` ([schema docs](https://github.com/chandanpasunoori/tupl/blob/main/docs/schema.md#expiring-relationships)):

```rust
use std::time::{Duration, UNIX_EPOCH};

// 30 days from now, in whole microseconds.
let now = std::time::SystemTime::now().duration_since(UNIX_EPOCH)?;
let until = UNIX_EPOCH + Duration::from_micros(now.as_micros() as u64) + Duration::from_secs(30 * 86_400);
z.grant(&[user("alice").as_("viewer").on("document", "readme").until(until)]).await?;
```

It is the relationship's `expires_at`, an `Option<SystemTime>`; `None` never expires. The server keeps it to the microsecond, so a time with nanoseconds is refused with `invalid_argument` rather than rounded, as are times at or before 1970 and past the year 9999. On Linux `SystemTime::now()` has nanoseconds, hence the rounding above. Reads return each relationship's `expires_at`, and leave out those that have expired. `Display` ends an expiring relationship in `[expiration:2026-12-31T00:00:00Z]`.

## Caveats

A relationship can hold only under a condition: a caveat the schema declares in CEL and allows on the subject type `with` its name ([schema docs](https://github.com/chandanpasunoori/tupl/blob/main/docs/schema.md#caveats)). `caveated` takes the caveat's name and a context stored with it, some of its parameters, or an empty one for none. A check gives the rest with `with`. A context is a `tupl::Context`, serde_json's `Map<String, Value>`:

```rust
use serde_json::json;
use tupl::{Context, Decision};

let ctx = |v: serde_json::Value| -> Context { v.as_object().cloned().unwrap_or_default() };
z.grant(&[user("alice").as_("viewer").on("document", "readme").caveated("on_net", ctx(json!({"cidr": "10.0.0.0/8"})))]).await?;

let ask = user("alice").can("view").on("document", "readme");
let ok = z.check(&ask.clone().with(ctx(json!({"user_ip": "10.1.2.3"})))).await?;
if let Decision::Conditional { missing } = z.decide(&ask).await? {
    println!("needs {missing:?}"); // ["user_ip"]
}
```

Where a relationship stores a parameter the request's context also gives, the stored one wins. `check`, `explain` and `check_all` allow only what is allowed: a conditional answer, one that rests on a parameter the context doesn't give, is `false`. `decide` tells it apart: `Decision::Conditional { missing }`, the parameters it lacks, sorted. `lookup` and `lookup_subjects` take a context the same way, and return only what is allowed. A relationship holds its caveat as `caveat`, an `Option<Caveat>` with `name` and `context`. An empty context is none, on a caveat and on a request alike: nothing is sent. Reads return each relationship's caveat, and one that doesn't read is an `internal` error, never a relationship without its condition. `Display` writes the caveat before any expiration, its context as compact JSON with its keys sorted at every level: `[on_net:{"cidr":"10.0.0.0/8"}]`.

## The blocking client and async runtimes

Use `tupl::blocking::Client` from a plain thread, or from async code through `tokio::task::spawn_blocking`, where a test builds, calls and drops one. On an async runtime's worker thread, in an async fn or inside `block_on`, reqwest's blocking client panics; use `tupl::Client` there.

## Behaviour

These rules are the same in every tupl SDK.

- **Deny unless explicit.** A check is allowed only when the server answers `RESULT_HAS_PERMISSION`. Every other answer is a denial, including a value the client doesn't know and a missing result.
- **Timeouts.** Every request has a timeout, 10 seconds by default and applied to each page of a stream. It bounds the whole exchange, however slowly the reply comes: reqwest's per-request timeout covers the body too, and a test drips a reply a byte at a time to prove it. The server is told the time left (`Connect-Timeout-Ms`). A passed deadline is `deadline_exceeded`, and isn't retried; a connect that times out is one too.
- **Retries.** Reads are retried on `unavailable` and `aborted`. Writes are retried only when nothing was written: the server answered `aborted` because the schema changed, or no connection was made (reqwest's `is_connect()`: a refused connection or a failed lookup). An `unavailable` after a write was sent is returned to you, because a retry could undo a revoke someone made in between. At most 3 attempts, with jittered backoff (100ms doubling, up to 2s), never past the deadline.
- **Replies that aren't successes** are read as Connect reads them: a proxy's bare 409 is `unknown`, not `aborted`. See docs/sdks.md.
- **Keys** never appear in `{:?}`, `{:#?}` or `Display` of a client, a builder or an error. `Debug` is written by hand, and the `Authorization` header is marked sensitive, so the HTTP stack never logs it; a test captures reqwest's and hyper's TRACE logs to check.
- **User-Agent** is `tupl-rust/<version>`.

## Features

- `rustls` (default): https, with rustls and its default crypto provider, aws-lc-rs.
- `blocking`: `tupl::blocking`.

## Development

```
make sdk-rust      # fmt --check, clippy -D warnings, a build without default features, cargo test --all-features --locked
```

The tests include the SDK conformance cases (`sdk/conformance/cases`), for both clients, and the table of error replies (`sdk/conformance/http-errors.json`). They run against a real `tupl serve` that `$TUPL_TESTSERVER` starts. `make sdk-check` sets it; without it, the tests build the helper with `go`.
