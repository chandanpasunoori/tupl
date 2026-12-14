# zbar for C

A C11 client for a zbar server, over its HTTP/JSON API, on the system libcurl. JSON is [cJSON](third_party/cjson/README.md) 1.7.19, vendored unmodified.

```c
#include "zbar.h"

zbar_error err;
zbar_client *z = zbar_client_new("http://localhost:8080", getenv("ZBAR_KEY"), NULL, &err);
if (!z) { fprintf(stderr, "%s\n", err.message); return 1; }

zbar_relationship bob = {{"document", "readme"}, "editor", {"user", "bob", NULL}};
zbar_token tok;
zbar_grant(z, NULL, &bob, 1, &tok, &err);

/* Read at least as fresh as the grant. */
zbar_call fresh = {ZBAR_AT_LEAST, tok.s, 0};
zbar_check_request req = {{"document", "readme"}, "edit", {"user", "bob", NULL}};
bool allowed;
if (zbar_check(z, &fresh, &req, &allowed, &err) != ZBAR_OK) { /* err.code, err.reason, err.message */ }

zbar_lookup_request lr = {"document", "view", {"user", "bob", NULL}};
zbar_iter *it = zbar_lookup(z, &fresh, &lr);
const char *id;
while (zbar_next(it, &id, &err) == ZBAR_OK && id) printf("%s\n", id);
zbar_iter_free(it);
zbar_client_free(z);
```

[examples/quickstart.c](examples/quickstart.c) is a full program; `make examples` runs it against a real server and checks what it prints.

## Build

```sh
make            # build/libzbar.a; link with -lcurl -lpthread
make check      # cJSON's checksums, the tests under ASan and UBSan, under leaks, the shared cases, the quickstart, and 30s of fuzzing
```

`make check` needs `go` (to build the test server, unless `ZBAR_TESTSERVER` is set) and, for fuzzing, Homebrew LLVM at `/opt/homebrew/opt/llvm` (`LLVM=...` to change it). Apple's clang has no libFuzzer.

## What to know

- **libcurl** must be 7.87.0 or later with an asynchronous resolver and thread safety, or `zbar_client_new` refuses to make a client. The resolver alone isn't enough: on a timeout during a lookup, libcurl waits for the resolver thread unless `CURLOPT_QUICK_EXIT` (7.87.0) is set, and that can take the OS's lookup timeout, seconds past the deadline. The client sets it, so a stalled lookup is left to finish and free itself. macOS's libcurl 8.7.1 has all three.
- **Threads.** A client may be used by many threads at once. An iterator belongs to one thread at a time. Don't free a client while a call on it runs.
- **Connections.** libcurl can't share a connection cache between threads, so a client keeps up to 8 idle handles, each with its open connection, and a read takes one. A write always gets a new handle and a new connection: libcurl sends a request again when a reused connection turns out dead, and a write must never go twice.
- **NULs.** C strings stop at a NUL, so a reply holding one, as a byte or as `\u0000`, is refused as `internal` before it's read: `"RESULT_HAS_PERMISSION\u0000x"` would read as allowed, and `"doc\u0000x"` as the resource `doc`.
- **Errors.** Every call returns a `zbar_code` and fills `zbar_error` (`code`, `message`, `reason`, `request_id`); `err` may be NULL. On any error a check's `allowed` is false.
- **Memory.** Strings passed in are copied or used only during the call. Strings handed back through `char **` are yours, freed with `zbar_free`. An iterator's item stays valid until the next `zbar_next` or `zbar_iter_free`.
- **Keys** are refused at construction if they hold a control character (a key read from a file may end in a newline); a CR or LF would otherwise inject a header. A C string can't hold a NUL, so that case, tested in the other SDKs, can't arise.
- **Timeouts.** Each call has one (`zbar_options.timeout_ms`, 10s by default; for an iterator, each page) covering the whole exchange, the name lookup and connect included. `zbar_call.deadline_ms`, on the `zbar_now_ms()` clock, can make it shorter. A zero option takes the default; a negative one is refused.
- **The slow-lookup test** sends one mDNS query, for a fixed made-up `.local` name, and needs macOS's resolver, which takes seconds to give up on it; where `.local` fails fast, the test fails and says so.

Everything else follows the rules every SDK follows: [docs/sdks.md](../../docs/sdks.md).
