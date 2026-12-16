# tupl for TypeScript and JavaScript

A client for a tupl server, over its HTTP/JSON API. No runtime dependencies: it uses the global `fetch`, so it runs on Node 20.3 and later, Bun, Deno and in browsers, where a page reaches tupl on its own origin (see [Browsers](#browsers)). It ships ESM and CommonJS builds with types.

The package isn't published yet. It will be `tupl-client` on npm, where `tupl` is taken.

```ts
import { Client, atLeast, user, subjects, op, match } from "tupl-client";

const z = new Client({ url: "http://localhost:8080", key: process.env.TUPL_KEY });

const tok = await z.grant(user("alice").as("editor").on("document", "readme"));
// Read at least as fresh as the grant, so the check sees it.
const ok = await z.using(atLeast(tok)).check(user("alice").can("edit").on("document", "readme"));

for await (const id of z.lookup(user("alice").can("view").all("document"))) console.log(id);
for await (const s of z.lookupSubjects(subjects("user").can("view").on("document", "readme"))) console.log(s);

// Atomic: remove alice only if the document keeps an owner.
await z.write([op.delete(user("alice").as("owner").on("document", "readme")), op.ensure(match("document", "readme", "owner"))]);
```

`examples/quickstart.ts` runs against a server: `TUPL_URL=... TUPL_KEY=... node examples/quickstart.ts`.

## Node.js

The same package serves Node.js 20.3 and later, from TypeScript or JavaScript, as an ES module (`import { Client } from "tupl-client"`) or as CommonJS (`const { Client } = require("tupl-client")`). `examples/quickstart.cjs` is the quickstart in CommonJS JavaScript: `TUPL_URL=... TUPL_KEY=... node examples/quickstart.cjs`. The tests run both quickstarts against a real server, on Node.js, Bun and Deno.

## Browsers

tupl doesn't answer CORS, so a page can call it only on the page's own origin. Route `/tupl.v1.*` to tupl in the reverse proxy that serves the page, and give the client that origin: `new Client({ url: location.origin, key })`. A browser refuses a page on any other origin at the preflight, before the request reaches tupl. The tests check both in headless Chrome: the quickstart's steps through such a proxy, and the refusal.

**Never put an API key in a page served to the public.** Anyone can read it out of the page. Even a check-scope key lets its holder ask any question about anyone's access. Call tupl from your backend, or from internal tools whose users may see the key.

## The API

| Concept | TypeScript |
|---|---|
| check | `check(user("alice").can("edit").on("document", "readme"))`, a `Promise<boolean>` |
| decide | `decide(req)`, a `Promise<Decision>`: allowed, denied or conditional ([Caveats](#caveats)) |
| check many | `checkAll([...])`, a `Promise<boolean[]>` |
| explain | `explain(req)`, a `Promise<{ allowed, explanation }>` |
| grant, revoke | `grant(...rels)`, `revoke(...rels)`, each a `Promise<Token>` |
| write with conditions | `write([op.create(r), op.require(f)])`; also `op.touch`, `op.delete`, `op.forbid`, `op.ensure`, `op.ensureNone` |
| read | `read(match("document", "readme", "editor"))`, an async iterator |
| lookup resources | `lookup(user("alice").can("view").all("document"))`, an async iterator of ids |
| lookup subjects | `lookupSubjects(subjects("user").can("view").on("document", "readme"))`; a last `{ id: "*" }` means every other user too |
| expand | `expand("document", "readme", "view")` |
| schema | `readSchema()`, a `Promise<{ schema, token }>`; `writeSchema(text, { dryRun, force })` |
| consistency | `z.using(atLeast(tok))`; also `latest()` (the default), `exact(tok)`, `full()` |
| errors | `TuplError` with `code`, `reason` and `requestId` |
| options | `new Client({ url, key, timeoutMs, pageSize, fetch, retryBackoffMs })`; per call `{ signal, deadline }` |

The write operations live on `op` because `delete` and `require` can't be function names: `require` would also shadow Node's own in the CommonJS build.

## Comparing with another system

While another system still decides access, send its decision with each check. tupl's answer doesn't change: the server compares the two, counts the outcome and logs a disagreement ([server docs](https://github.com/chandanpasunoori/tupl/blob/main/docs/server.md#comparing-with-another-system)).

```ts
const ok = await z.check(user("alice").can("edit").on("document", "readme").comparedWith(legacyAllowed));
```

`checkAll` takes it on each check, and a plain request object as `legacyAllowed`. A check without it sends none.

## Expiring relationships

A relationship can stop counting at a set time, where the schema lists its subject type `with expiration` ([schema docs](https://github.com/chandanpasunoori/tupl/blob/main/docs/schema.md#expiring-relationships)). `until` takes a `Date` or an RFC 3339 time:

```ts
await z.grant(user("alice").as("viewer").on("document", "readme").until(new Date(Date.now() + 7 * 86_400_000)));
```

`expiresAt` is a string, an RFC 3339 time with a zone, because a `Date` holds only milliseconds and the server keeps microseconds. A plain relationship object takes it as `expiresAt: "2026-12-31T00:00:00Z"`. Reads leave out relationships that have expired, and give the rest their `expiresAt` in UTC with no trailing zeros: `2026-12-31T00:00:00.5Z`. `relationshipString` ends in `[expiration:...]` for one that expires. A time finer than a microsecond, at or before 1970, or past the year 9999 is refused before anything is sent.

## Caveats

A relationship can hold only under a condition: a caveat the schema declares in CEL and allows on the subject type `with` its name ([schema docs](https://github.com/chandanpasunoori/tupl/blob/main/docs/schema.md#caveats)). `caveated` takes the caveat's name and, optionally, a context stored with it, an object of some of its parameters. A check gives the rest with `with`:

```ts
await z.grant(user("alice").as("viewer").on("document", "readme").caveated("on_net", { cidr: "10.0.0.0/8" }));

const ask = user("alice").can("view").on("document", "readme");
const ok = await z.check(ask.with({ user_ip: "10.1.2.3" }));
const d = await z.decide(ask);
if (d.result === "conditional") console.log("needs", d.missing); // ["user_ip"]
```

Where a relationship stores a parameter the request's context also gives, the stored one wins. `check` and `checkAll` allow only what is allowed: a conditional answer, one that rests on a parameter the context doesn't give, is `false`. `decide` tells it apart: a `Decision` whose `result` is `"allowed"`, `"denied"` or `"conditional"`, with `missing`, the parameters a conditional answer lacks, sorted. `lookup` and `lookupSubjects` take a context the same way (`all(...).with(...)`, `on(...).with(...)`), and return only what is allowed. `explain` marks each node of its explanation `conditional` that rests on a caveat the context leaves undecided, or one that failed. Plain objects take it as `context`, and a relationship its caveat as `caveat: { name, context }`. A context is a plain object JSON can encode, without `NaN` or `Infinity`; an empty one is none. Reads give a relationship's caveat back, and `relationshipString` writes it before any expiration, its context as compact JSON with the keys sorted: `[on_net:{"cidr":"10.0.0.0/8"}]`.

## Behaviour

These rules are the same in every tupl SDK.

- **Deny unless explicit.** A check is allowed only when the server answers `RESULT_HAS_PERMISSION`. Every other answer is a denial, including a value the client doesn't know and a missing result.
- **Timeouts.** Every request has a timeout, 10 seconds by default and applied to each page of an iterator, bounding the whole exchange, however slowly the reply comes. The server is told the time left (`Connect-Timeout-Ms`), so it stops work when you give up. A passed deadline is `deadline_exceeded` and isn't retried. An aborted `signal` is `canceled`.
- **Retries.** Reads are retried on `unavailable` and `aborted`. Writes are retried only when nothing was written: the server answered `aborted` because the schema changed, or no connection was made. An `unavailable` after a write was sent is returned to you, because a retry could undo a revoke someone made in between. At most 3 attempts, with jittered backoff (100ms doubling, up to 2s), never past the deadline.
- **Inputs are checked at run time,** so plain JavaScript gets the guarantees types give: an unknown op, consistency mode or field in a request, filter, subject or relationship is a `TuplError` (`invalid_argument`) before anything is sent.
- **Replies that aren't successes** are read as Connect reads them: a proxy's bare 409 is `unknown`, not `aborted`. See docs/sdks.md.
- **Keys** never appear when a client or an error is printed, logged, inspected or serialised.
- **User-Agent** is `tupl-js/<version>`. Browsers don't send it.

## Development

```
make sdk-ts        # npm ci, both builds, type-check tests and examples, run the tests
```

The tests include the SDK conformance cases (`sdk/conformance/cases`) and the table of error replies (`sdk/conformance/http-errors.json`), run against a real `tupl serve` that `$TUPL_TESTSERVER` starts. `make sdk-check` sets it; without it, the tests build the helper with `go`.

The examples also run on Bun and Deno, and the browser tests in the installed Chrome, headless with a throwaway profile. All three must be installed, because a skipped run would prove nothing. `TUPL_BUN`, `TUPL_DENO` and `TUPL_CHROME` name other binaries.
