# tupl for C++

A C++20 wrapper over the C client ([sdk/c](../c/README.md)). Every rule of the C client applies as it is: retries, timeouts, connections, and how replies are read. C++ parses nothing a server sends; it maps C's structs.

```cpp
#include "tupl.hpp"
using namespace std::chrono_literals;

tupl::Client z("http://localhost:8080", std::getenv("TUPL_KEY"), {.timeout = 2s});

tupl::Token tok = z.grant(tupl::user("alice").as("editor").on("document", "readme"));
tupl::Client fresh = z.using_(tupl::at_least(tok)); // a view: consistency (and with_deadline) for its calls
bool ok = fresh.check(tupl::user("alice").can("edit").on("document", "readme"));

for (const std::string& id : fresh.lookup(tupl::user("alice").can("view").all("document"))) { ... }

try {
    z.write({tupl::create({rel}), tupl::require(tupl::match("document", "readme", "owner"))});
} catch (const tupl::Error& e) {
    e.code();       // tupl::Code::failed_precondition
    e.reason();     // "precondition"
    e.request_id();
    e.what();
}
```

[examples/quickstart.cpp](examples/quickstart.cpp) is a full program; `make examples` runs it against a real server and checks what it prints.

## Comparing with another system

While another system still decides access, send its decision with each check. tupl's answer doesn't change: the server compares the two, counts the outcome and logs a disagreement ([server docs](../../docs/server.md#comparing-with-another-system)).

```cpp
bool ok = z.check(tupl::user("alice").can("edit").on("document", "readme").compared_with(legacy_allowed));
```

`check_all` takes it on each check. It is the request's `legacy_allowed`, a `std::optional<bool>`; empty, the default, sends none.

## Expiring relationships

A relationship can stop counting at a set time, where the schema allows it ([expiring relationships](../../docs/schema.md#expiring-relationships)). `until` sets it:

```cpp
using namespace std::chrono;
z.grant(tupl::user("carol").as("viewer").on("document", "readme").until(floor<microseconds>(system_clock::now()) + days(30)));
```

It is the relationship's `expires_at`, a `std::optional<tupl::Expiration>`: a `sys_time` in microseconds, which is `system_clock::time_point` on libc++. Empty, the default, is none. A write refuses one at or before 1970, or past the year 9999, with `invalid_argument`; the server refuses one that has already passed. Reads and schema results' samples carry it, exact to the microsecond, and `to_string()` ends in `[expiration:2026-12-31T00:00:00Z]`.

## Caveats

A relationship can hold under a caveat, a condition in the schema ([caveats](../../docs/schema.md#caveats)), with a context stored with it. Contexts are JSON objects, passed as their text, as C takes them: C checks the text is one JSON object and sends it as one. `caveated` sets a relationship's caveat, and `with` a request's context:

```cpp
z.grant(tupl::user("alice").as("viewer").on("document", "readme").caveated("on_net", R"({"cidr":"10.0.0.0/8"})"));

tupl::Decision d = z.decide(tupl::user("alice").can("view").on("document", "readme").with(R"({"user_ip":"10.1.2.3"})"));
// d.result is allowed, denied or conditional; a conditional one lists what the context lacks in d.missing.
```

A check, each check of `check_all`, and both lookups take a context of caveats' parameters; where a relationship stores the same parameter, the stored one wins. Empty, the default, sends none. A check answers allowed, denied, or conditional when a caveat the context doesn't decide stands in the way: `check` and `check_all` return true only when allowed, so a conditional answer is false, and `decide` tells it apart, with the missing parameters, sorted. Lookups give only what is allowed, never what is conditional.

It is the relationship's `caveat`, a `std::optional<tupl::Caveat>` with a `name` and a `context` (empty for none). A write refuses a caveat without a name, or a context that isn't the text of one JSON object, with `invalid_argument`, and sends nothing; the server refuses a caveat the relation doesn't allow. Reads and schema results' samples carry it, the context compact with its keys sorted, and `to_string()` has `[on_net]` or `[on_net:{"cidr":"10.0.0.0/8"}]` before any expiration, with the context as the caveat holds it.

## Build

```sh
make            # build/libtuplpp.a, which holds the C client too; link with -lcurl -lpthread
make check      # the tests under ASan and UBSan, under leaks, the exported names, the shared cases and the quickstart
```

`make check` needs `go` to build the test server, unless `TUPL_TESTSERVER` is set. C's gate (`make -C ../c check`) covers the C client, its fuzzing and TSan included.

## What to know

- **Errors** are exceptions: every failure throws `tupl::Error`, a `std::runtime_error` with `code()`, `reason()` and `request_id()`. It is copyable, and `what()` never holds a key or a URL. A check returns true only when the server answers `RESULT_HAS_PERMISSION`. `std::expected` would need C++23, and a range-for has nowhere to return one.
- **Names** are the other SDKs', except where C++ keeps a word: `using_` and `delete_`, as Rust has `as_`.
- **Clients** are copyable and movable. Copies, views (`using_`, `with_deadline`) and ranges share one C client, which lives as long as any of them, so a range may outlive the client it came from. A moved-from client throws `invalid_argument` and sends nothing.
- **Ranges** (`read`, `lookup`, `lookup_subjects`) are single-pass input ranges. Pages are fetched as they go. An error throws from `begin()` or `++`, and then the range is over: nothing more is sent. A second `begin()` goes on from where the range is; it never starts again.
- **Strings** are passed as `std::string_view`. The C client takes strings that end at a NUL, so a NUL inside one would cut it short (an id `"doc\0x"` would become `"doc"`): it is refused with `invalid_argument` before anything is sent. A key with one gets the key's fixed message.
- **Keys**: the const char* form takes `nullptr` for no key, so `std::getenv`'s result can be passed as it is.
- **Options** are `std::chrono` durations. Zero takes the default, a negative value is refused, and a huge one saturates. `with_deadline` takes a `steady_clock` time point and turns it into time left on the C client's clock; one already past gives `deadline_exceeded` with nothing sent.
- **Threads**: a client may be used by many threads at once; a range belongs to one thread at a time.

Everything else follows the rules every SDK follows: [docs/sdks.md](../../docs/sdks.md).
