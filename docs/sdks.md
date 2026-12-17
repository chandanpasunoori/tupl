# SDKs

Every SDK has the same concepts and names, idiomatic to its language, and runs the same conformance cases (`sdk/conformance`) against a real server. Go, TypeScript and JavaScript for Node.js, Bun, Deno and browsers ([sdk/ts](../sdk/ts/README.md), as ES modules or CommonJS; a browser page reaches tupl on its own origin), Python ([sdk/python](../sdk/python/README.md)), Rust ([sdk/rust](../sdk/rust/README.md)), Java ([sdk/java](../sdk/java/README.md)), C ([sdk/c](../sdk/c/README.md)), and C++ ([sdk/cpp](../sdk/cpp/README.md)) and Zig ([sdk/zig](../sdk/zig/README.md)), both wrappers over C, are done.

The Go client is in this module (`go get github.com/chandanpasunoori/tupl`). The others are published as `tupl-client` on npm, PyPI and crates.io (imported as `tupl` in Python and Rust), and as `io.github.chandanpasunoori.tupl:tupl` on Maven Central. The C, C++ and Zig SDKs are built from this repository.

## Go: one interface, embedded or remote

`tupl.API` has two implementations. `*tupl.Engine` runs in your process over a datastore, and `*client.Client` talks to a server. Code written against `tupl.API` can switch between them:

```go
var z tupl.API = client.New("http://localhost:8080", os.Getenv("TUPL_KEY"))
// or: z = tupl.New(sqliteStore)

tok, err := z.Grant(ctx, tupl.User("alice").As("editor").On("document", "readme"))
ok, err := z.Using(tupl.AtLeast(tok)).Check(ctx, tupl.User("alice").Can("edit").On("document", "readme"))

for id, err := range z.Lookup(ctx, tupl.User("alice").Can("view").All("document")) { ... }
for sub, err := range z.LookupSubjects(ctx, tupl.Subjects("user").Can("view").On("document", "readme")) { ... }
```

The conformance cases run against both, so they behave the same. Key scopes and request limits are the server's, and those cases are skipped for the engine.

| Concept | Go |
|---|---|
| check | `Check(ctx, User("alice").Can("edit").On("document", "readme")) (bool, error)` |
| check many | `CheckAll(ctx, reqs...) ([]bool, error)` |
| explain | `Explain(ctx, req) (bool, *Explanation, error)` |
| compare with another system | `Check(ctx, req.ComparedWith(legacyAllowed))`; the server counts and logs disagreements ([server docs](server.md#comparing-with-another-system)), and an Engine reports them to `WithComparisons(fn)` |
| grant, revoke | `Grant(ctx, rels...) (Token, error)`, `Revoke(ctx, rels...) (Token, error)` |
| write with conditions | `Write(ctx, Create(r), Require(f)) (Token, error)`; also `Touch`, `Delete`, `Forbid`, `Ensure`, `EnsureNone` |
| read | `Read(ctx, Match("document", "readme", "editor"))`, an iterator |
| lookup resources | `Lookup(ctx, User("alice").Can("view").All("document"))`, an iterator of ids |
| lookup subjects | `LookupSubjects(ctx, Subjects("user").Can("view").On("document", "readme"))`, an iterator of subjects; a last `user:*` means every other user too |
| expand | `Expand(ctx, "document", "readme", "view") (*Tree, error)` |
| schema | `ReadSchema(ctx) (string, Token, error)`, `WriteSchema(ctx, text, DryRun(), Force())` |
| consistency | `z.Using(AtLeast(tok))`; also `Latest()` (the default), `Exact(tok)`, `Full()` |
| errors | `tupl.CodeOf(err)`, `tupl.ReasonOf(err)`; a server's errors are `*tupl.Error{Code, Message, Reason, RequestID}` |
| pagination | iterators fetch pages as they go; `client.WithPageSize(n)`, `tupl.WithPageSize(n)` |

`errors.Is` works the same on both: a server's `failed_precondition` with reason `precondition` matches `datastore.ErrPrecondition`, as the engine's error does.

## Rules every SDK follows

**Deny unless explicit.** A check is allowed only when the server answers `RESULT_HAS_PERMISSION`. `RESULT_UNSPECIFIED`, `RESULT_CONDITIONAL`, a value the SDK doesn't know, a missing result and any error are all denials. Each SDK's decide call tells a conditional answer apart, with the [caveat](schema.md#caveats) parameters it lacks, but never as an allow. The `allowed` field of the reply is never read. Every SDK's tests serve the same table of such replies, `sdk/conformance/deny.json`, from a fake server, and none may be allowed. In C, C++ and Zig a string stops at a NUL, so `"RESULT_HAS_PERMISSION\u0000x"` would read as allowed and `"doc\u0000x"` as the resource `doc`: there a reply holding a NUL, as a byte or as `\u0000`, is refused as `internal`. The other SDKs keep the NUL, and their exact compare denies.

**Retries.**
- Reads (checks, explain, reads, lookups, expand, schema reads) are retried on unavailable and aborted.
- Writes of every kind (relationships, deletes, schemas) are retried only when nothing was written: the server answered aborted with reason `schema_changed`, its statement that it committed nothing, or the connection was never made (a refused or failed dial). An aborted from anywhere else, such as a bare 409 from a proxy, says nothing about what was written.
- An unavailable after a write was sent is an unknown outcome, and the SDK returns it. "The same state on repeat" isn't enough: if a Touch committed but its reply was lost, a retry after someone else's Revoke would grant the access again.

Up to 3 attempts, with full-jitter backoff from 100ms doubling to a cap of 2s, and never waiting past the caller's deadline. The base is capped at 2s before it's doubled, so a huge backoff can't overflow. A timeout or backoff of zero or less is refused (`invalid_argument`), except in C, C++ and Zig, whose options are plain numbers: there 0 means the default, and only a negative value is refused.

**Replies that aren't successes** are read as Connect reads them. A Connect error is a JSON object in a reply labelled JSON, and an unknown code in it is `unknown`. Anything else, such as a proxy's page, gets Connect's code for the status: 400 internal, 401 unauthenticated, 403 permission_denied, 404 unimplemented, 429, 502, 503 and 504 unavailable, anything else unknown. Its `Tupl-Error-Reason` header counts for nothing. A reply cut off partway is unavailable. Every SDK's tests run the same table of such replies, `sdk/conformance/http-errors.json`, with the code, reason and number of sends each must give.

**A bad URL or key** is `invalid_argument` with reason `invalid` when the client is built, or in Go, whose `New` returns no error, on every call; it is never a retried `unavailable`.
- A URL must be `http` or `https` (in any case) with a host, and no user, password, query or fragment. A query or fragment would end up before the path, and a user or password would stand in for the key (httpx sends them as Basic auth; fetch refuses the request). The test is an `@` between `://` and the path, so `http://@host` is refused and `http://host/a@b` isn't. The message is fixed and never shows the URL, which may hold a password. A path prefix is fine, and a trailing slash is trimmed.
- A key must be visible ASCII, 0x21 to 0x7E: all the server puts in one (`tupl_` and base32). A key read from a file usually ends in a newline; the SDK doesn't trim it, it refuses it. So it refuses a space, a control character and anything outside ASCII, which a header can't carry (in TS, fetch threw a raw TypeError) and which, for CR and LF, would inject headers in C. The message is fixed and shows no part of the key, and nothing is sent.

**Paged reads end after an error,** so a loop that logs errors and goes on doesn't send the same page forever. A page whose `nextCursor` is the cursor its request sent ends the read with `internal`, after that page's items: such a server would make it page forever. A correct server never does it, because a cursor encodes the last key, so it always moves. An empty page with a new cursor is fine, and there is no cap on the number of pages.

**Inputs are checked at run time,** before anything is sent: an unknown write op, an unknown consistency mode, or an unknown field in a request, filter, subject, relationship or options object is `invalid_argument`, never ignored. A caller without types could otherwise turn a guard off: `resource_id` for `resourceId` in a condition would widen it to every resource, and a misspelled op would drop a revoke.

**Timeouts.** Every request has a timeout, 10s by default and configurable, applied to each page of an iterator. Nothing is sent once it has passed: a call that ended with `deadline_exceeded` never reaches the server later, however slow the lookup or the connect was, and every SDK tests that with a resolver or dialer slower than the timeout. It bounds the whole exchange, not each read: a reply that keeps coming a byte at a time still ends at the deadline, and every SDK tests that against a server that drips its headers or its body. Deadlines are kept on the monotonic clock, so a step of the wall clock can't stretch or cut a call. The SDK sends the time left to the server (`Connect-Timeout-Ms`), so the server stops work when the caller gives up: what is left of the call, not the whole timeout, on a retry and under a deadline sooner than the timeout, and every SDK tests both. A deadline that passes is `deadline_exceeded` and is not retried. A timeout or deadline longer than a timer can hold works as the longest one it can (Node's timers hold about 24.8 days, Python's socket and lock timeouts about 292 years, a Rust `Instant` panics on overflow), and past 10 digits of milliseconds, about 115 days, `Connect-Timeout-Ms` is left off, as connect-go does: a Connect server refuses a longer one. NaN is refused.

**Keys.** An API key never appears in logs, errors or any printed form of a client. Each SDK tests every way its language prints a value, and every error the client raises. In Go the key lives only in a closure: fmt prints any struct field, even an unexported one holding a pointer, but it can't see into a function.

**User-Agent.** `tupl-<language>/<version>`, and nothing about the machine or the user.
