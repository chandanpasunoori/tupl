# tupl for Zig

A Zig 0.17 wrapper over the C client ([sdk/c](../c/README.md)), built with it by `build.zig`. Every rule of the C client applies as it is: retries, timeouts, connections, and how replies are read. Zig parses nothing a server sends.

```zig
const tupl = @import("tupl");

var z = try tupl.Client.init(gpa, "http://localhost:8080", environ.get("TUPL_KEY"), .{ .timeout_ms = 2000 });
defer z.deinit();

const tok = try z.grant(&.{tupl.user("alice").as("editor").on("document", "readme")}, .{});
const fresh = z.using(.{ .at_least = tok }); // a view: nothing to deinit
const ok = try fresh.check(tupl.user("alice").can("edit").on("document", "readme"), .{});

var it = try fresh.lookup(tupl.user("alice").can("view").all("document"), .{});
defer it.deinit();
while (try it.next()) |id| { ... } // id lives until the next next()

var diag: tupl.Diagnostics = .{};
_ = z.check(req, .{ .diag = &diag }) catch |e| switch (e) {
    error.FailedPrecondition => std.log.warn("{s}: {s}", .{ diag.reason(), diag.message() }),
    else => return e,
};
```

[examples/quickstart.zig](examples/quickstart.zig) is a full program; `make examples` runs it against a real server and checks what it prints.

## Comparing with another system

While another system still decides access, send its decision with each check. tupl's answer doesn't change: the server compares the two, counts the outcome and logs a disagreement ([server docs](../../docs/server.md#comparing-with-another-system)).

```zig
var req = tupl.user("alice").can("edit").on("document", "readme");
req.legacy_allowed = legacy_allowed;
const ok = try z.check(req, .{});
```

`checkAll` takes it on each request. `null`, the default, sends none.

## Expiring relationships

A relationship can stop counting at a set time, where the schema allows it ([expiring relationships](../../docs/schema.md#expiring-relationships)). `until` sets it, in microseconds since the Unix epoch, in UTC:

```zig
const in_30_days = std.Io.Clock.real.now(io).toMicroseconds() + 30 * std.time.us_per_day;
_ = try z.grant(&.{tupl.user("carol").as("viewer").on("document", "readme").until(in_30_days)}, .{});
```

It is the relationship's `expires_us`, a `?i64`; `null`, the default, is none. A write refuses one at or before 1970, or past the year 9999, with `error.InvalidArgument`; the server refuses one that has already passed. Reads and schema results' samples carry it, exact to the microsecond, and `{f}` ends in `[expiration:2026-12-31T00:00:00Z]`.

## Build

```sh
zig build       # zig-out/bin: the tests, the conformance runner, the quickstart
make check      # the tests, under leaks, the shared cases and the quickstart
```

`make check` needs Zig 0.17.x (std's API changes between minor releases) and `go` to build the test server, unless `TUPL_TESTSERVER` is set. C's gate (`make -C ../c check`) covers the C client, with ASan, TSan and fuzzing; Zig 0.17 has no ASan, and builds C in Debug with UBSan that traps.

To use it from another `build.zig`, import the `tupl` module; it compiles sdk/c's sources and links `curl` and libc. Packaging (`build.zig.zon`) waits for a decision on publishing.

## What to know

- **Errors** are one per code (`error.InvalidArgument`, `error.FailedPrecondition`, ...), plus `error.OutOfMemory` for the copies of the strings passed in. A `*Diagnostics` in a call's options (or in `Options` for `init`) gets the message, reason and request id. A check returns true only when the server answers `RESULT_HAS_PERMISSION`; an error is never an "allowed".
- **Names** are the other SDKs', in Zig's case: `checkAll`, `lookupSubjects`, `ensureNone`, `withDeadline`. `type` is a keyword, so objects and subjects have `typ`, as in Rust.
- **Strings** are slices. The C client takes strings that end at a NUL, so a slice holding one is refused (`error.InvalidArgument`) before anything is sent; a key with one gets the key's fixed message. Each string is copied for the call, with the allocator given to `init`.
- **Threads**: a client may be used by many threads at once, but then its allocator must be thread-safe, as the copies come from it. An iterator belongs to one thread at a time.
- **Views**: `using` and `withDeadline` return views that borrow the client: valid while it lives, with nothing to deinit. Tokens are held by value, so a view never borrows one.
- **Iterators**: `next()` gives an item, or null at the end. An item points into the current page and lives until the next `next()` or `deinit()`: copy what you keep. After an error the read is over: `next()` gives null, and nothing more is sent. An iterator keeps the `*Diagnostics` of the call that made it, so that must outlive it.
- **Results** (`explain`, `expand`, `readSchema`, `writeSchema`) are views into what C read, with a `deinit` that frees it.
- **Options**: zero takes the default, a negative value is refused. A deadline is on C's clock: `withDeadline(tupl.nowMs() + 500)`.

Everything else follows the rules every SDK follows: [docs/sdks.md](../../docs/sdks.md).
