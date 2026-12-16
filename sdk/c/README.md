# tupl for C

A C11 client for a tupl server, over its HTTP/JSON API, on the system libcurl. JSON is [cJSON](third_party/cjson/README.md) 1.7.19, vendored unmodified.

```c
#include "tupl.h"

tupl_error err;
tupl_client *z = tupl_client_new("http://localhost:8080", getenv("TUPL_KEY"), NULL, &err);
if (!z) { fprintf(stderr, "%s\n", err.message); return 1; }

tupl_relationship bob = {{"document", "readme"}, "editor", {"user", "bob", NULL}, TUPL_NO_EXPIRATION, TUPL_NO_CAVEAT};
tupl_token tok;
tupl_grant(z, NULL, &bob, 1, &tok, &err);

/* Read at least as fresh as the grant. */
tupl_call fresh = {TUPL_AT_LEAST, tok.s, 0};
tupl_check_request req = {{"document", "readme"}, "edit", {"user", "bob", NULL}, TUPL_LEGACY_NONE, TUPL_NO_CONTEXT};
bool allowed;
if (tupl_check(z, &fresh, &req, &allowed, &err) != TUPL_OK) { /* err.code, err.reason, err.message */ }

tupl_lookup_request lr = {"document", "view", {"user", "bob", NULL}, TUPL_NO_CONTEXT};
tupl_iter *it = tupl_lookup(z, &fresh, &lr);
const char *id;
while (tupl_next(it, &id, &err) == TUPL_OK && id) printf("%s\n", id);
tupl_iter_free(it);
tupl_client_free(z);
```

[examples/quickstart.c](examples/quickstart.c) is a full program; `make examples` runs it against a real server and checks what it prints.

## Comparing with another system

While another system still decides access, send its decision with each check. tupl's answer doesn't change: the server compares the two, counts the outcome and logs a disagreement ([server docs](../../docs/server.md#comparing-with-another-system)).

```c
tupl_check_request req = {{"document", "readme"}, "edit", {"user", "bob", NULL}, TUPL_LEGACY_NONE, TUPL_NO_CONTEXT};
req.legacy = legacy_allowed ? TUPL_LEGACY_ALLOWED : TUPL_LEGACY_DENIED;
tupl_check(z, NULL, &req, &allowed, &err);
```

`tupl_check_all` takes it on each request. `TUPL_LEGACY_NONE`, which is zero, sends none, so a zero-initialised request carries no decision; any other value is `invalid_argument`.

## Expiring relationships

A relationship can stop counting at a set time, where the schema allows it ([expiring relationships](../../docs/schema.md#expiring-relationships)). `expires_us` is that time in microseconds since the Unix epoch, in UTC; `TUPL_NO_EXPIRATION`, which is zero, is none.

```c
tupl_relationship trial = {{"document", "readme"}, "viewer", {"user", "carol", NULL}, TUPL_NO_EXPIRATION, TUPL_NO_CAVEAT};
trial.expires_us = ((int64_t)time(NULL) + 30 * 86400) * 1000000; /* in 30 days */
tupl_grant(z, NULL, &trial, 1, &tok, &err);
```

A write sends it as an RFC 3339 time and refuses a negative one, or one past the year 9999, with `invalid_argument`; the server refuses one that has already passed. Reads fill in `expires_us` on `tupl_item_relationship` and on schema results' samples, and a read's text item ends in `[expiration:2026-12-31T00:00:00Z]`. An `expiresAt` from the server that isn't an RFC 3339 time after 1970, exact to the microsecond, is `internal`, never read as none. A touch with another expiration, or none, replaces the stored one.

## Caveats

A relationship can hold under a caveat, a condition in the schema ([caveats](../../docs/schema.md#caveats)), with a context stored with it. Contexts are JSON objects, passed as their text: the client checks that the text is one JSON object and sends it as one.

```c
tupl_relationship alice = {{"document", "readme"}, "viewer", {"user", "alice", NULL}, TUPL_NO_EXPIRATION, TUPL_NO_CAVEAT};
alice.caveat = (tupl_caveat){"on_net", "{\"cidr\":\"10.0.0.0/8\"}"};
tupl_grant(z, NULL, &alice, 1, &tok, &err);

tupl_check_request req = {{"document", "readme"}, "view", {"user", "alice", NULL}, TUPL_LEGACY_NONE, "{\"user_ip\":\"10.1.2.3\"}"};
tupl_decision *d;
if (tupl_decide(z, NULL, &req, &d, &err) == TUPL_OK) {
    /* d->result is TUPL_ALLOWED, TUPL_DENIED or TUPL_CONDITIONAL; a
     * conditional one names what the context lacks in d->missing[0..d->n_missing). */
    tupl_decision_free(d);
}
```

A check, each check of `tupl_check_all`, and both lookups take a `context` of caveats' parameters; where a relationship stores the same parameter, the stored one wins. `TUPL_NO_CONTEXT` (NULL), or "", sends none, and so does a zero-initialised request. A check answers allowed, denied, or conditional when a caveat the context doesn't decide stands in the way. `tupl_check` and `tupl_check_all` give true only when allowed, so a conditional answer is false; `tupl_decide` tells it apart, with the missing parameters, sorted. Lookups give only what is allowed, never what is conditional.

`TUPL_NO_CAVEAT` is none. A write refuses a context that isn't the text of one JSON object, or a context without a caveat's name, with `invalid_argument`, and sends nothing; the server refuses a caveat the relation doesn't allow. Reads fill in `caveat` on `tupl_item_relationship` and on schema results' samples, `""` for none, the context compact with its keys sorted at every level, and a read's text item has `[on_net]` or `[on_net:{"cidr":"10.0.0.0/8"}]` before any expiration. A caveat from the server that isn't an object with a name, or whose context isn't an object, is `internal`, never read as none. Numbers in a context are doubles on the wire, so a read writes them as cJSON does, which isn't always as other languages do.

## Build

```sh
make            # build/libtupl.a; link with -lcurl -lpthread
make check      # cJSON's checksums, the tests under ASan and UBSan, under leaks, the shared cases, the quickstart, and 30s of fuzzing
```

`make check` needs `go` (to build the test server, unless `TUPL_TESTSERVER` is set) and, for fuzzing, Homebrew LLVM at `/opt/homebrew/opt/llvm` (`LLVM=...` to change it). Apple's clang has no libFuzzer.

## What to know

- **libcurl** must be 7.87.0 or later with an asynchronous resolver and thread safety, or `tupl_client_new` refuses to make a client. The resolver alone isn't enough: on a timeout during a lookup, libcurl waits for the resolver thread unless `CURLOPT_QUICK_EXIT` (7.87.0) is set, and that can take the OS's lookup timeout, seconds past the deadline. The client sets it, so a stalled lookup is left to finish and free itself. macOS's libcurl 8.7.1 has all three.
- **Threads.** A client may be used by many threads at once. An iterator belongs to one thread at a time. Don't free a client while a call on it runs.
- **Connections.** libcurl can't share a connection cache between threads, so a client keeps up to 8 idle handles, each with its open connection, and a read takes one. A write always gets a new handle and a new connection: libcurl sends a request again when a reused connection turns out dead, and a write must never go twice.
- **NULs.** C strings stop at a NUL, so a reply holding one, as a byte or as `\u0000`, is refused as `internal` before it's read: `"RESULT_HAS_PERMISSION\u0000x"` would read as allowed, and `"doc\u0000x"` as the resource `doc`.
- **Errors.** Every call returns a `tupl_code` and fills `tupl_error` (`code`, `message`, `reason`, `request_id`); `err` may be NULL. On any error a check's `allowed` is false.
- **Memory.** Strings passed in are copied or used only during the call. Strings handed back through `char **` are yours, freed with `tupl_free`. An iterator's item stays valid until the next `tupl_next` or `tupl_iter_free`.
- **Keys** are refused at construction if they hold a control character (a key read from a file may end in a newline); a CR or LF would otherwise inject a header. A C string can't hold a NUL, so that case, tested in the other SDKs, can't arise.
- **Timeouts.** Each call has one (`tupl_options.timeout_ms`, 10s by default; for an iterator, each page) covering the whole exchange, the name lookup and connect included. `tupl_call.deadline_ms`, on the `tupl_now_ms()` clock, can make it shorter. A zero option takes the default; a negative one is refused.
- **The slow-lookup test** sends one mDNS query, for a fixed made-up `.local` name, and needs macOS's resolver, which takes seconds to give up on it; where `.local` fails fast, the test fails and says so.

Everything else follows the rules every SDK follows: [docs/sdks.md](../../docs/sdks.md).
