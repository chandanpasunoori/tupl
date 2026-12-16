import { createServer, type IncomingHttpHeaders } from "node:http";
import { type AddressInfo } from "node:net";
import { createRequire } from "node:module";
import { inspect, format } from "node:util";
import { test } from "node:test";
import assert from "node:assert/strict";

import { Client, TuplError, full, match, op, relationshipString, user } from "../dist/esm/index.js";

interface Reply {
  status?: number;
  body?: unknown;
  headers?: Record<string, string>;
  delayMs?: number;
}

interface Fake {
  url: string;
  requests: { path: string; body: any; headers: IncomingHttpHeaders }[];
}

// fake serves reply(n) for the nth request (from 1), and records each.
async function fake(t: { after(fn: () => void): void }, reply: (n: number, path: string, body: any) => Reply): Promise<Fake> {
  const f: Fake = { url: "", requests: [] };
  const server = createServer((req, res) => {
    let data = "";
    req.on("data", (d) => (data += d));
    req.on("end", () => {
      const body = data ? JSON.parse(data) : {};
      f.requests.push({ path: req.url ?? "", body, headers: req.headers });
      const r = reply(f.requests.length, req.url ?? "", body);
      const send = () => {
        res.writeHead(r.status ?? 200, { "Content-Type": "application/json", ...r.headers });
        res.end(JSON.stringify(r.body ?? {}));
      };
      if (r.delayMs) setTimeout(send, r.delayMs);
      else send();
    });
  });
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  t.after(() => {
    server.closeAllConnections();
    server.close();
  });
  f.url = `http://127.0.0.1:${(server.address() as AddressInfo).port}`;
  return f;
}

const key = "tupl_THISKEYMUSTNEVERBEPRINTED";
const aliceEdits = user("alice").can("edit").on("document", "readme");
const unavailable: Reply = { status: 503, body: { code: "unavailable", message: "down" } };
const aborted: Reply = { status: 409, body: { code: "aborted", message: "schema changed" }, headers: { "Tupl-Error-Reason": "schema_changed" } };

function client(url: string, extra: Record<string, unknown> = {}): Client {
  return new Client({ url, key, retryBackoffMs: 1, ...extra });
}

test("deny unless explicit: only RESULT_HAS_PERMISSION allows", async (t) => {
  // An unknown name, an unknown number and a missing result, all with
  // allowed: true.
  for (const result of ["RESULT_UNSPECIFIED", "RESULT_CONDITIONAL", "RESULT_NO_PERMISSION", "RESULT_SURPRISE", 7, undefined]) {
    const f = await fake(t, (_n, path) =>
      path.endsWith("/BulkCheck")
        ? { body: { results: [{ result, allowed: true }, { result, allowed: true }] } }
        : { body: { result, allowed: true } },
    );
    const c = client(f.url);
    assert.equal(await c.check(aliceEdits), false, `check with ${result}`);
    assert.equal((await c.explain(aliceEdits)).allowed, false, `explain with ${result}`);
    assert.deepEqual(await c.checkAll([aliceEdits, aliceEdits]), [false, false], `checkAll with ${result}`);
  }
  const f = await fake(t, () => ({ body: { result: "RESULT_HAS_PERMISSION" } }));
  assert.equal(await client(f.url).check(aliceEdits), true);
});

test("the key is never printed", async (t) => {
  const denied = await fake(t, () => ({ status: 401, body: { code: "unauthenticated", message: "no such key" } }));
  const lost = await fake(t, () => unavailable);
  const slow = await fake(t, () => ({ delayMs: 2000, body: {} }));
  const c = client(denied.url);
  const values: unknown[] = [c, c.using(full()), { holder: c }, [c]];
  const printed: string[] = [];
  for (const v of values) {
    printed.push(
      inspect(v, { showHidden: true, depth: Infinity }),
      inspect(v, { showHidden: true, depth: Infinity, customInspect: false }),
      format("%s %o %O %j", v, v, v, v),
      JSON.stringify(v),
      String(v),
    );
  }
  const errors: unknown[] = [];
  for (const call of [
    () => c.check(aliceEdits),
    () => client(lost.url).grant(user("a").as("owner").on("document", "x")),
    () => client(slow.url, { timeoutMs: 20 }).check(aliceEdits),
    () => client(slow.url).check(aliceEdits, { deadline: Date.now() - 1 }),
    // A port nothing listens on.
    () => client("http://127.0.0.1:1").check(aliceEdits),
  ]) {
    try {
      await call();
      assert.fail("a call that should fail succeeded");
    } catch (e) {
      errors.push(e);
    }
  }
  for (const e of errors) {
    assert.ok(e instanceof TuplError, `${e}`);
    printed.push(String(e), e.stack ?? "", inspect(e, { showHidden: true, depth: Infinity }), JSON.stringify(e), format("%o", e));
  }
  for (const p of printed) assert.ok(!p.includes("THISKEY"), `the key is printed: ${p}`);
  // It is sent, though.
  assert.equal(denied.requests[0]?.headers.authorization, `Bearer ${key}`);
});

test("retries: reads on unavailable and aborted; writes only when nothing was written", async (t) => {
  const rel = user("a").as("owner").on("document", "x");
  const owners = match("document", "x", "owner");
  type Call = (c: Client) => Promise<unknown>;
  const reads: Record<string, Call> = {
    check: (c) => c.check(aliceEdits),
    checkAll: (c) => c.checkAll([aliceEdits]),
  };
  const writes: Record<string, Call> = {
    touch: (c) => c.grant(rel),
    delete: (c) => c.revoke(rel),
    create: (c) => c.write([op.create(rel)]),
    require: (c) => c.write([op.touch(rel), op.require(owners)]),
    forbid: (c) => c.write([op.touch(rel), op.forbid(owners)]),
    ensure: (c) => c.write([op.delete(rel), op.ensure(owners)]),
    schema: (c) => c.writeSchema("definition user {}"),
  };
  const ok: Reply = { body: { result: "RESULT_HAS_PERMISSION", results: [{ result: "RESULT_HAS_PERMISSION" }], writtenAt: "tok" } };
  // refuse makes the first n requests fail as a refused connection does,
  // before anything reaches the server.
  const run = async (call: Call, reply: (n: number) => Reply, refuse: number, received: number, succeeds: boolean) => {
    const f = await fake(t, reply);
    let refused = 0;
    const fetchFn: typeof fetch = (input, init) => {
      if (refused++ < refuse) {
        const cause = Object.assign(new Error("connect ECONNREFUSED"), { code: "ECONNREFUSED" });
        return Promise.reject(new TypeError("fetch failed", { cause }));
      }
      return fetch(input, init);
    };
    let err: unknown;
    try {
      await call(client(f.url, { fetch: fetchFn }));
    } catch (e) {
      err = e;
    }
    assert.equal(f.requests.length, received, `requests the server got (error ${err})`);
    assert.equal(err === undefined, succeeds, `outcome: ${err}`);
  };
  for (const [name, call] of Object.entries(reads)) {
    await t.test(`${name} recovers from unavailable`, () => run(call, (n) => (n <= 2 ? unavailable : ok), 0, 3, true));
    await t.test(`${name} gives up after 3`, () => run(call, () => unavailable, 0, 3, false));
    await t.test(`${name} retries aborted`, () => run(call, (n) => (n <= 1 ? aborted : ok), 0, 2, true));
    await t.test(`${name} retries a refused connection`, () => run(call, () => ok, 2, 1, true));
    await t.test(`${name} doesn't retry permission denied`, () =>
      run(call, () => ({ status: 403, body: { code: "permission_denied", message: "no" } }), 0, 1, false),
    );
  }
  for (const [name, call] of Object.entries(writes)) {
    // The server applied the write and the reply was lost: a retry could
    // undo a revoke made in between.
    await t.test(`${name} isn't retried after an unknown outcome`, () => run(call, () => unavailable, 0, 1, false));
    await t.test(`${name} is retried when never sent`, () => run(call, () => ok, 2, 1, true));
    await t.test(`${name} is retried after aborted for a schema change`, () => run(call, (n) => (n <= 1 ? aborted : ok), 0, 2, true));
  }
});

test("a retry never waits past the deadline", async (t) => {
  const f = await fake(t, () => unavailable);
  const c = client(f.url, { retryBackoffMs: 2000 });
  // The first wait is uniform up to 2s, so about 1 call in 20 sleeps less than
  // the 100ms and tries again with almost no time left: then deadline_exceeded
  // is as right as unavailable. What matters is the time, over five calls, as
  // a wait slept anyway shows on most but not all of them.
  for (let i = 0; i < 5; i++) {
    const start = Date.now();
    await assert.rejects(c.check(aliceEdits, { deadline: Date.now() + 100 }), (e: TuplError) => e.code === "unavailable" || e.code === "deadline_exceeded");
    assert.ok(Date.now() - start < 300, `call ${i} took ${Date.now() - start}ms`);
  }
});

test("every request has a timeout, and the server is told how long is left", async (t) => {
  const f = await fake(t, () => ({ delayMs: 2000, body: {} }));
  const start = Date.now();
  await assert.rejects(client(f.url, { timeoutMs: 200 }).check(aliceEdits), (e: TuplError) => e.code === "deadline_exceeded");
  assert.ok(Date.now() - start < 1000, `took ${Date.now() - start}ms`);
  assert.equal(f.requests.length, 1, "a deadline isn't retried");
  const ms = Number(f.requests[0]?.headers["connect-timeout-ms"]);
  assert.ok(ms > 0 && ms <= 200, `Connect-Timeout-Ms ${ms}`);

  const g = await fake(t, () => ({ body: {} }));
  await new Client({ url: g.url }).check(aliceEdits);
  const def = Number(g.requests[0]?.headers["connect-timeout-ms"]);
  assert.ok(def > 9000 && def <= 10000, `default Connect-Timeout-Ms ${def}`);

  await assert.rejects(client(g.url).check(aliceEdits, { deadline: Date.now() - 1 }), (e: TuplError) => e.code === "deadline_exceeded");
  assert.equal(g.requests.length, 1, "a call past its deadline isn't sent");
});

// Connect-Timeout-Ms is what is left: of a deadline sooner than the
// timeout, and of the call on a retry.
test("the timeout header is what is left", async (t) => {
  const f = await fake(t, () => ({ body: {} }));
  await client(f.url).check(aliceEdits, { deadline: Date.now() + 2000 });
  const ms = Number(f.requests[0]?.headers["connect-timeout-ms"]);
  assert.ok(ms > 1000 && ms <= 2000, `Connect-Timeout-Ms ${ms} with 2s left`);

  const g = await fake(t, (n) => (n === 1 ? { ...unavailable, delayMs: 300 } : { body: {} }));
  await client(g.url, { timeoutMs: 5000 }).check(aliceEdits);
  const [first, second] = g.requests.map((r) => Number(r.headers["connect-timeout-ms"]));
  assert.ok(first! > 4500 && first! <= 5000 && second! > 0 && second! <= 4700, `a retry 300ms in sent ${first}, then ${second}`);
});

// A timeout or deadline past what a timer holds, or past 10 digits of ms,
// works as a long one: no header (as connect-go does), no timer that fires
// at once.
test("a very long timeout works", async (t) => {
  const f = await fake(t, () => ({ body: {}, delayMs: 50 }));
  const day = 86_400_000;
  for (const c of [client(f.url, { timeoutMs: 200 * day }), client(f.url, { timeoutMs: Infinity })]) await c.check(aliceEdits);
  await client(f.url, { timeoutMs: Infinity }).check(aliceEdits, { deadline: Date.now() + 30 * day });
  assert.equal(f.requests.length, 3);
  assert.equal(f.requests[0]?.headers["connect-timeout-ms"], undefined, "200 days sent Connect-Timeout-Ms");
  assert.equal(f.requests[1]?.headers["connect-timeout-ms"], undefined, "Infinity sent Connect-Timeout-Ms");
  assert.equal(Number(f.requests[2]?.headers["connect-timeout-ms"]) > 29 * day, true, "a deadline 30 days out");
});

test("options that aren't numbers are refused", async (t) => {
  const f = await fake(t, () => ({ body: {} }));
  for (const o of [{ timeoutMs: NaN }, { timeoutMs: 0 }, { timeoutMs: -1 }, { timeoutMs: "10" }, { retryBackoffMs: NaN }, { pageSize: 1.5 }, { pageSize: -1 }]) {
    assert.throws(() => new Client({ url: f.url, ...(o as object) }), (e: TuplError) => e.code === "invalid_argument" && e.reason === "invalid", JSON.stringify(o));
  }
  await assert.rejects(client(f.url).check(aliceEdits, { deadline: NaN }), (e: TuplError) => e.code === "invalid_argument");
  assert.equal(f.requests.length, 0);
});

// A server that answers with the cursor it was sent would page forever: the
// read ends with internal. An empty page with a new cursor goes on.
test("a repeated cursor ends the read", async (t) => {
  const f = await fake(t, (_n, _p, body) => ({
    body: body.cursor === "" ? { nextCursor: "a" } : body.cursor === "a" ? { resourceIds: ["x"], nextCursor: "b" } : { resourceIds: ["y"], nextCursor: "b" },
  }));
  const got: string[] = [];
  let err: unknown;
  try {
    for await (const id of client(f.url).lookup(user("alice").can("view").all("document"))) {
      got.push(id);
      if (got.length > 10) break;
    }
  } catch (e) {
    err = e;
  }
  assert.deepEqual(got, ["x", "y"]);
  assert.ok(err instanceof TuplError && err.code === "internal", String(err));
  assert.equal(f.requests.length, 3);
});

// A key holding both ends of the range, 0x21 and 0x7E, is sent as it is.
test("a key at the edges of the range is sent as it is", async (t) => {
  const f = await fake(t, () => ({ body: {} }));
  await new Client({ url: f.url, key: "tupl_!x~" }).check(aliceEdits);
  assert.equal(f.requests[0]?.headers.authorization, "Bearer tupl_!x~");
});

// A trailing slash is trimmed, not doubled before the path.
test("a trailing slash is trimmed", async (t) => {
  const f = await fake(t, () => ({ body: {} }));
  await client(f.url + "/").check(aliceEdits);
  assert.equal(f.requests[0]?.path, "/tupl.v1.PermissionsService/Check");
});

test("a canceled call is canceled", async (t) => {
  const f = await fake(t, () => ({ delayMs: 2000, body: {} }));
  const ctl = new AbortController();
  setTimeout(() => ctl.abort(), 50);
  await assert.rejects(client(f.url).check(aliceEdits, { signal: ctl.signal }), (e: TuplError) => e.code === "canceled");
});

test("user agent", async (t) => {
  const f = await fake(t, () => ({ body: {} }));
  await client(f.url).check(aliceEdits);
  assert.equal(f.requests[0]?.headers["user-agent"], "tupl-js/0.0.0");
});

test("errors carry the code, reason and request id", async (t) => {
  const f = await fake(t, () => ({
    status: 400,
    body: { code: "failed_precondition", message: "no schema" },
    headers: { "Tupl-Error-Reason": "no_schema", "Tupl-Request-Id": "R1" },
  }));
  await assert.rejects(client(f.url).check(aliceEdits), (e: TuplError) => {
    assert.equal(e.code, "failed_precondition");
    assert.equal(e.reason, "no_schema");
    assert.equal(e.requestId, "R1");
    assert.match(e.message, /R1/);
    return true;
  });
  const g = await fake(t, () => ({ body: { results: [{ result: "RESULT_NO_PERMISSION", error: { code: "invalid_argument", message: "bad", reason: "invalid" } }] } }));
  await assert.rejects(client(g.url).checkAll([aliceEdits]), (e: TuplError) => e.code === "invalid_argument" && e.reason === "invalid");
});

// Another system's decision is sent only when it was given: false is a
// decision too, so an unset one must not go out as false.
test("a check carries another system's decision only when given one", async (t) => {
  const yes = { result: "RESULT_HAS_PERMISSION" };
  const f = await fake(t, (_n, path, body) => ({ body: path.endsWith("/BulkCheck") ? { results: body.items.map(() => yes) } : yes }));
  const c = client(f.url);
  const plain = { resource: { type: "document", id: "readme" }, permission: "edit", subject: { type: "user", id: "alice" } };
  await c.check(aliceEdits.comparedWith(true));
  await c.check(aliceEdits.comparedWith(false));
  await c.check(aliceEdits);
  await c.check({ ...plain, legacyAllowed: false });
  await c.check(plain);
  assert.deepEqual(await c.checkAll([aliceEdits.comparedWith(true), aliceEdits.comparedWith(false), aliceEdits]), [true, true, true]);
  await c.checkAll([{ ...plain, legacyAllowed: true }, plain]);
  const legacy = (b: Record<string, unknown>) => ("legacyAllowed" in b ? b.legacyAllowed : "unset");
  const sent = f.requests.map((r) => (r.path.endsWith("/BulkCheck") ? r.body.items.map(legacy) : legacy(r.body)));
  assert.deepEqual(sent, [true, false, "unset", false, "unset", [true, false, "unset"], [true, "unset"]]);
  assert.equal(aliceEdits.legacyAllowed, undefined, "comparedWith changed the check it was called on");
});

// An expiration goes out only when it is set, in UTC with no trailing zeros,
// however it was given.
test("a write sends an expiration only when it is set", async (t) => {
  const f = await fake(t, () => ({ body: { writtenAt: "tok" } }));
  const c = client(f.url);
  const rel = user("alice").as("viewer").on("document", "readme");
  const plain = { resource: { type: "document", id: "readme" }, relation: "viewer", subject: { type: "user", id: "bob" } };
  await c.grant(rel);
  await c.write([
    op.touch(rel.until("2100-06-01T12:30:00Z"), { ...plain, expiresAt: "2101-02-03T04:05:06.700Z" }),
    op.create(rel.until("2100-01-01T00:00:00.123456Z"), plain),
  ]);
  await c.write([
    op.touch(rel.until(new Date(Date.UTC(2100, 0, 1, 0, 0, 0, 500)))),
    op.create({ ...plain, expiresAt: "2100-01-01T01:00:00+01:00" }, { ...plain, expiresAt: "2100-01-01T00:00:00.123456000Z" }),
  ]);
  const sent = f.requests.map((r) => r.body.updates.map((u: any) => [u.op, "expiresAt" in u.relationship ? u.relationship.expiresAt : "unset"]));
  assert.deepEqual(sent, [
    [["OP_TOUCH", "unset"]],
    [["OP_TOUCH", "2100-06-01T12:30:00Z"], ["OP_TOUCH", "2101-02-03T04:05:06.7Z"], ["OP_CREATE", "2100-01-01T00:00:00.123456Z"], ["OP_CREATE", "unset"]],
    [["OP_TOUCH", "2100-01-01T00:00:00.5Z"], ["OP_CREATE", "2100-01-01T00:00:00Z"], ["OP_CREATE", "2100-01-01T00:00:00.123456Z"]],
  ]);
  assert.equal(rel.expiresAt, undefined, "until changed the relationship it was called on");
  assert.equal("expiresAt" in rel, false, "a relationship that never expires has an expiresAt field");
});

// Every form the server may send is read to the microsecond, in UTC.
test("a reply's expiration is read to the microsecond", async (t) => {
  const rel = (id: string, expiresAt?: unknown) => ({
    resource: { type: "document", id: "readme" },
    relation: "viewer",
    subject: { type: "user", id },
    ...(expiresAt === undefined ? {} : { expiresAt }),
  });
  const rels = [
    rel("a", "2100-01-01T00:00:00.123456Z"),
    rel("b", "2100-01-01T01:00:00.100+01:00"),
    rel("c", "2100-01-01T00:00:00.120000000Z"),
    rel("d", "2100-06-01T12:30:00Z"),
    rel("e", "2100-01-01T00:00:00.000001-00:30"),
    rel("f", null),
    rel("g"),
  ];
  const f = await fake(t, (_n, path) =>
    path.endsWith("/ReadRelationships")
      ? { body: { relationships: rels } }
      : { body: { writtenAt: "tok", orphans: [{ reason: "r", filter: {}, count: 1, sample: [rel("h", "2100-01-01T00:00:00.5Z")] }] } },
  );
  const c = client(f.url);
  const got = [];
  for await (const r of c.read(match("document"))) got.push(relationshipString(r));
  assert.deepEqual(got, [
    "document:readme#viewer@user:a[expiration:2100-01-01T00:00:00.123456Z]",
    "document:readme#viewer@user:b[expiration:2100-01-01T00:00:00.1Z]",
    "document:readme#viewer@user:c[expiration:2100-01-01T00:00:00.12Z]",
    "document:readme#viewer@user:d[expiration:2100-06-01T12:30:00Z]",
    "document:readme#viewer@user:e[expiration:2100-01-01T00:30:00.000001Z]",
    "document:readme#viewer@user:f",
    "document:readme#viewer@user:g",
  ]);
  const sample = (await c.writeSchema("definition user {}")).orphans[0]?.sample[0];
  assert.equal(sample?.expiresAt, "2100-01-01T00:00:00.5Z");
});

// A malformed expiration fails the read: read as none, it would show access
// that ends as access that never does.
test("a malformed expiration in a reply is an error", async (t) => {
  for (const expiresAt of [
    "2100-01-01",
    "tomorrow",
    "",
    4102444800,
    {},
    true,
    "2100-01-01T00:00:00.123456789Z",
    "2100-01-01T00:00:60Z",
    "2100-02-30T00:00:00Z",
    "2100-01-01T24:00:00Z",
    "2100-01-01t00:00:00z",
    "2100-01-01T00:00:00",
    "2100-01-01T00:00:00+24:00",
    "1970-01-01T00:00:00Z",
    "1969-12-31T23:59:59Z",
    "9999-12-31T23:59:59-01:00",
  ]) {
    const f = await fake(t, () => ({
      body: { relationships: [{ resource: { type: "document", id: "readme" }, relation: "viewer", subject: { type: "user", id: "a" }, expiresAt }] },
    }));
    await assert.rejects(
      async () => {
        for await (const _ of client(f.url).read(match("document")));
      },
      (e: TuplError) => e instanceof TuplError && e.code === "internal",
      JSON.stringify(expiresAt),
    );
  }
});

test("a reply with fewer results than checks is an error", async (t) => {
  const f = await fake(t, () => ({ body: { results: [{ result: "RESULT_HAS_PERMISSION" }] } }));
  await assert.rejects(client(f.url).checkAll([aliceEdits, aliceEdits]), (e: TuplError) => e.code === "internal");
});

test("the CommonJS build loads and works", async (t) => {
  const require = createRequire(import.meta.url);
  const cjs = require("../dist/cjs/index.js");
  const f = await fake(t, () => ({ body: { result: "RESULT_HAS_PERMISSION" } }));
  assert.equal(await new cjs.Client({ url: f.url }).check(cjs.user("a").can("view").on("doc", "1")), true);
});
