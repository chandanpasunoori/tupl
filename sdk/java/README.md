# tupl for Java

A client for a tupl server, over its HTTP/JSON API, on `java.net.http`. Java 21 and later; the one dependency is Jackson (databind 3). The client is synchronous: on Java 21, a blocking call per virtual thread is cheap.

Nothing is published yet. The coordinates will be `io.github.chandanpasunoori.tupl:tupl`; the build has no `distributionManagement` until then.

```java
import static io.github.chandanpasunoori.tupl.Tupl.*;
import io.github.chandanpasunoori.tupl.Client;

try (Client z = Client.create("http://localhost:8080", System.getenv("TUPL_KEY"))) {
    String tok = z.grant(user("alice").as("editor").on("document", "readme"));
    // Read at least as fresh as the grant, so the check sees it.
    boolean ok = z.using(atLeast(tok)).check(user("alice").can("edit").on("document", "readme"));

    z.lookup(user("alice").can("view").all("document")).forEach(System.out::println);
    z.lookupSubjects(subjects("user").can("view").on("document", "readme")).forEach(System.out::println);

    // Atomic: remove alice only if the document keeps an owner.
    z.write(delete(user("alice").as("owner").on("document", "readme")), ensure(match("document", "readme", "owner")));
}
```

`src/test/java/io/github/chandanpasunoori/tupl/examples/Quickstart.java` runs against the server in `TUPL_URL` with the key in `TUPL_KEY`; the tests run it.

## The API

| Concept | Java |
|---|---|
| check | `check(user("alice").can("edit").on("document", "readme"))`, a `boolean` |
| decide | `decide(req)`, a `Decision(result, missing)`: `ALLOWED`, `DENIED` or `CONDITIONAL` |
| check many | `checkAll(List.of(...))`, a `List<Boolean>` |
| explain | `explain(req)`, an `Explained(allowed, explanation)` |
| grant, revoke | `grant(rels...)`, `revoke(rels...)`, each returning a token |
| expiring relationships | `user("alice").as("viewer").on("document", "readme").until(instant)`; the component is `expiresAt` |
| caveats | `rel.caveated("on_net", Map.of("cidr", "10.0.0.0/8"))`; a check's or a lookup's `with(context)` |
| write with conditions | `write(create(r), require(f))`; also `touch`, `delete`, `forbid`, `ensure`, `ensureNone` (a sealed `WriteOp`) |
| read | `read(match("document", "readme", "editor"))`, a `Stream` fetched a page at a time |
| lookup resources | `lookup(user("alice").can("view").all("document"))`, a `Stream` of ids |
| lookup subjects | `lookupSubjects(subjects("user").can("view").on("document", "readme"))`; a last `user:*` means every other user too |
| expand | `expand("document", "readme", "view")` |
| schema | `readSchema()`, a `SchemaRead(schema, token)`; `writeSchema(text, new SchemaOptions(force, dryRun))` |
| consistency | `z.using(atLeast(tok))`; also `latest()` (the default), `exact(tok)`, `full()` (a sealed `Consistency`) |
| deadlines | `z.withDeadline(instant)`: the calls end by then, or sooner at the timeout |
| errors | `TuplException` with `code()` (a `Code` enum, shown as `failed_precondition`), `reason()`, `requestId()` |
| options | `Client.builder(url).key(k).timeout(d).pageSize(n).retryBackoff(d).httpClient(c).build()` |

Values are records. Nulls, which a type can't rule out, are `invalid_argument` before anything is sent.

## Comparing with another system

While another system still decides access, send its decision with each check. tupl's answer doesn't change: the server compares the two, counts the outcome and logs a disagreement ([server docs](../../docs/server.md#comparing-with-another-system)).

```java
boolean ok = z.check(user("alice").can("edit").on("document", "readme").comparedWith(legacyAllowed));
```

`checkAll` takes it on each check. It is the request's `legacyAllowed` component, a `Boolean`; null, the default, sends none.

## Expiring relationships

A relationship can stop counting at a set time, on a relation whose schema lists the subject type `with expiration` ([schema docs](../../docs/schema.md#expiring-relationships)):

```java
Instant until = Instant.now().plus(Duration.ofDays(30)).truncatedTo(ChronoUnit.MICROS);
z.grant(user("alice").as("viewer").on("document", "readme").until(until));
```

It is the relationship's `expiresAt` component, an `Instant`; null never expires, and the three-argument constructor leaves it null. The server keeps it to the microsecond, so a time with nanoseconds is refused with `invalid_argument` rather than rounded, as are times at or before 1970 and past the year 9999. `Instant.now()` can have nanoseconds, hence `truncatedTo`. Reads return each relationship's `expiresAt`, and leave out those that have expired. `toString()` ends an expiring relationship in `[expiration:2026-12-31T00:00:00Z]`.

## Caveats

A relationship can hold under a caveat, a condition the schema declares in CEL, on a relation whose schema lists the subject type `with` it ([schema docs](../../docs/schema.md#caveats)). Write it with the caveat's name, and optionally a context stored with it; give a check the rest:

```java
z.grant(user("alice").as("viewer").on("document", "readme").caveated("on_net", Map.of("cidr", "10.0.0.0/8")));

CheckRequest req = user("alice").can("view").on("document", "readme").with(Map.of("user_ip", ip));
Decision d = z.decide(req);  // ALLOWED, DENIED, or CONDITIONAL with d.missing(), the parameters the context lacks
boolean ok = z.check(req);   // true only when allowed: a conditional answer is false
```

It is the relationship's `caveat` component, a `Caveat(name, context)`; null is none, and the constructors without it leave it null. Where the stored context and the check's both set a parameter, the stored one wins. `checkAll` takes a context on each check, and `lookup` and `lookupSubjects` take one with `with`; lookups return only what is allowed, never what is conditional. A context is a `Map<String, ?>` taken as JSON takes it (strings, booleans, numbers, lists, maps), kept unmodifiable with its keys sorted; empty sends none, and a value JSON can't hold is `invalid_argument`. The API carries numbers as doubles. Reads return each relationship's caveat with its context, and `toString()` ends a caveated relationship in `[on_net]` or `[on_net:{"cidr":"10.0.0.0/8"}]`, compact JSON with its keys sorted, before any `[expiration:...]`.

## Keys and the JDK's own logging

The key never appears in `toString()` of a client, a builder or an exception, nor in an error's message or stack trace; the client holds it only in a lambda.

**But the JDK can log it.** With `-Djdk.httpclient.HttpClient.log=headers` (or `all`), `java.net.http` prints every request header, `Authorization: Bearer <key>` included, and a client can't mask a header from it. That logging is off unless you turn it on; don't turn it on where the logs are kept or shared. A test checks both sides: the key in that log with the flag, and in no output without it.

## Behaviour

These rules are the same in every tupl SDK.

- **Deny unless explicit.** A check is allowed only when the server answers `RESULT_HAS_PERMISSION`. Every other answer is a denial, including a value the client doesn't know, a missing result, and `RESULT_CONDITIONAL`, which `decide` alone tells apart.
- **Timeouts.** Every request has a timeout, 10 seconds by default and applied to each page of a stream. `java.net.http`'s own request timeout ends when the response headers arrive, so the client waits on `sendAsync` only until the deadline and then cancels the exchange: a slow body, a slow lookup and a slow connect all end there, nothing is sent after it, and the connection is closed. The server is told the time left (`Connect-Timeout-Ms`). A passed deadline is `deadline_exceeded`, and isn't retried.
- **Retries.** Reads are retried on `unavailable` and `aborted`. Writes are retried only when nothing was written: the server answered `aborted` because the schema changed, or no connection was made (a `ConnectException`, as from a refused connection or a failed lookup). An `unavailable` after a write was sent is thrown to you, because a retry could undo a revoke someone made in between. At most 3 attempts, with jittered backoff (100ms doubling, up to 2s), never past the deadline. The JDK itself retries a connect that failed before anything was sent, inside one attempt; it never sends a POST twice (a test with a server that hangs up checks that).
- **HTTP/1.1** is pinned, so there's no h2c upgrade on plain `http://`.
- **Replies that aren't successes** are read as Connect reads them: a proxy's bare 409 is `unknown`, not `aborted`. See docs/sdks.md.
- **User-Agent** is `tupl-java/<version>`.

## Development

```
make sdk-java      # mvn verify with JDK 21: javac -Xlint:all -Werror, and the tests; Maven Central only, strict checksums
```

`make TUPL_JAVA_HOME=/path/to/jdk sdk-java` builds with another JDK. The tests include the SDK conformance cases (`sdk/conformance/cases`) and the table of error replies (`sdk/conformance/http-errors.json`), against a real `tupl serve` that `$TUPL_TESTSERVER` starts; without it, the tests build the helper with `go`. A test name resolver (the JDK's `InetAddressResolverProvider`) makes lookups slow or refused on purpose, with DNS caching off in the tests.
