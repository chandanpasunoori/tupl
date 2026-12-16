// How the client reads replies that aren't successes, checks its inputs, and
// retries against real sockets.
import dns from "node:dns";
import { readFileSync } from "node:fs";
import { createServer, type Socket } from "node:net";
import { type AddressInfo } from "node:net";
import { inspect, format } from "node:util";
import { test } from "node:test";
import assert from "node:assert/strict";

import { Client, TuplError, atLeast, match, op, subjects, user } from "../dist/esm/index.js";

const rel = user("a").as("owner").on("document", "x");
const check = user("alice").can("edit").on("document", "readme");

interface Row {
  name: string;
  status: number;
  headers: Record<string, string>;
  body: string;
  code: string;
  reason: string;
  write_sends: number;
  read_sends: number;
}

// The replies every SDK must read the same way: the code, the reason, and how
// often a write and a read are sent when every attempt gets this reply.
const table = JSON.parse(readFileSync(new URL("../../conformance/http-errors.json", import.meta.url), "utf8")) as { replies: Row[] };

test("HTTP replies that aren't successes (sdk/conformance/http-errors.json)", async (t) => {
  assert.ok(table.replies.length > 0);
  for (const r of table.replies) {
    await t.test(r.name, async () => {
      for (const [what, sends, call] of [
        ["a write", r.write_sends, (c: Client) => c.grant(rel)],
        ["a read", r.read_sends, (c: Client) => c.check(check)],
      ] as const) {
        let n = 0;
        const fetchFn: typeof fetch = async () => {
          n++;
          return new Response(r.body, { status: r.status, headers: r.headers });
        };
        const c = new Client({ url: "http://tupl.test", fetch: fetchFn, retryBackoffMs: 1 });
        await assert.rejects(call(c), (e: TuplError) => {
          assert.ok(e instanceof TuplError, String(e));
          assert.equal(e.code, r.code, `${what}: ${e.message}`);
          assert.equal(e.reason, r.reason, `${what}: reason`);
          return true;
        });
        assert.equal(n, sends, `${what}: sends`);
      }
    });
  }
});

// The replies every SDK must deny: a check returns false or fails, and is
// never allowed.
const denials = JSON.parse(readFileSync(new URL("../../conformance/deny.json", import.meta.url), "utf8")) as { replies: { name: string; body: string }[] };

test("replies every SDK must deny (sdk/conformance/deny.json)", async () => {
  assert.ok(denials.replies.length >= 10);
  for (const r of denials.replies) {
    const fetchFn: typeof fetch = async () => new Response(r.body, { status: 200, headers: { "Content-Type": "application/json" } });
    const c = new Client({ url: "http://tupl.test", fetch: fetchFn, retryBackoffMs: 1 });
    let allowed: boolean;
    try {
      allowed = await c.check(check);
    } catch {
      allowed = false;
    }
    assert.equal(allowed, false, r.name);
    // decide may call it denied or conditional, or fail, but never allowed.
    let decided: string;
    try {
      decided = (await c.decide(check)).result;
    } catch {
      decided = "failed";
    }
    assert.notEqual(decided, "allowed", `decide: ${r.name}`);
  }
});

test("inputs are checked before anything is sent", async (t) => {
  let sends = 0;
  const fetchFn: typeof fetch = async () => {
    sends++;
    return new Response("{}", { headers: { "Content-Type": "application/json" } });
  };
  const c = new Client({ url: "http://tupl.test", fetch: fetchFn });
  // Each of these, in a call without types, used to be ignored.
  const bad: Record<string, () => unknown> = {
    "an unknown op kind drops a revoke": () => c.write([op.touch(rel), { kind: "remove", relationships: [rel] } as never]),
    "a snake_case filter field widens a condition": () =>
      c.write([op.touch(rel), op.require({ resourceType: "document", resource_id: "x", relation: "owner" } as never)]),
    "an unknown field in a filter's subject": () => c.read({ resourceType: "document", subject: { type: "user", ID: "alice" } } as never),
    "an unknown field in a relationship": () => c.grant({ ...rel, condition: "on_net" } as never),
    "an unknown field in a relationship's subject": () => c.grant({ ...rel, subject: { type: "user", id: "a", relaton: "member" } } as never),
    "a missing resource id": () => c.grant({ resource: { type: "document" }, relation: "owner", subject: { type: "user", id: "a" } } as never),
    // An expiration the server can't keep exactly, or can't keep at all.
    "an expiration finer than a microsecond": () => c.grant({ ...rel, expiresAt: "2100-01-01T00:00:00.123456789Z" }),
    "an expiration at the epoch": () => c.grant({ ...rel, expiresAt: "1970-01-01T00:00:00Z" }),
    "an expiration before the epoch": () => c.grant(rel.until("1969-12-31T23:59:59.999999Z")),
    "an expiration past the year 9999": () => c.grant({ ...rel, expiresAt: "9999-12-31T23:59:59-01:00" }),
    "an expiration with no zone": () => c.grant({ ...rel, expiresAt: "2100-01-01T00:00:00" }),
    "an expiration that isn't a day": () => c.grant({ ...rel, expiresAt: "2100-02-30T00:00:00Z" }),
    "an expiration that is a Date": () => c.grant({ ...rel, expiresAt: new Date() } as never),
    "an invalid Date": () => c.grant(rel.until(new Date(NaN))),
    // A caveat the server would read as none, or as something else.
    "a caveat that is only a name": () => c.grant({ ...rel, caveat: "on_net" } as never),
    "a caveat without a name": () => c.grant({ ...rel, caveat: { context: { cidr: "10.0.0.0/8" } } } as never),
    "a caveat with an empty name": () => c.grant({ ...rel, caveat: { name: "" } }),
    "caveated with an empty name": () => c.grant(rel.caveated("")),
    "an unknown field in a caveat": () => c.grant({ ...rel, caveat: { name: "on_net", ctx: { cidr: "10.0.0.0/8" } } } as never),
    "a caveat's context as JSON text": () => c.grant({ ...rel, caveat: { name: "on_net", context: '{"cidr":"10.0.0.0/8"}' } } as never),
    "a caveat's context that is an array": () => c.grant(rel.caveated("on_net", ["10.0.0.0/8"] as never)),
    // A request's context that would go out as something else, or not at all.
    "a check's context that is an array": () => c.check({ ...check, context: ["user_ip"] } as never),
    "a check's context that is a Map": () => c.check(check.with(new Map([["user_ip", "10.1.2.3"]]) as never)),
    "a check's context that is a Date": () => c.decide(check.with(new Date() as never)),
    "a check's context that is null": () => c.checkAll([{ ...check, context: null } as never]),
    "a context JSON can't hold": () => c.check(check.with({ n: 1n })),
    "a context holding NaN, which JSON would send as null": () => c.grant(rel.caveated("quota", { limits: [1, NaN] })),
    "a context holding Infinity": () => c.check(check.with({ n: Infinity })),
    "a context that holds itself": () => {
      const ctx: Record<string, unknown> = {};
      ctx.self = ctx;
      return c.explain(check.with(ctx));
    },
    "a lookup's context that isn't an object": () => c.lookup({ ...user("a").can("view").all("document"), context: "user_ip=10.1.2.3" } as never),
    "a subject lookup's context that isn't an object": () => c.lookupSubjects(subjects("user").can("view").on("document", "x").with([] as never)),
    "an unknown field in a subject lookup": () => c.lookupSubjects({ ...subjects("user").can("view").on("document", "x"), ctx: {} } as never),
    "an unknown field in a decide": () => c.decide({ ...check, ctx: {} } as never),
    "an unknown field in a check": () => c.check({ ...check, explain: true } as never),
    "an unknown field in a check's subject": () => c.check({ ...check, subject: { type: "user", id: "a", rel: "x" } } as never),
    "another system's decision that isn't a boolean": () => c.checkAll([{ ...check, legacyAllowed: "false" } as never]),
    "an unknown consistency mode reads at latest": () => c.using({ mode: "Exact", token: "t" } as never),
    "a consistency without its token": () => c.using({ mode: "atLeast" } as never),
    "a token on latest": () => c.using({ mode: "latest", token: "t" } as never),
    "an unknown call option": () => c.check(check, { timeout: 5 } as never),
    "an unknown client option": () => new Client({ url: "http://tupl.test", timeout: 5 } as never),
    "an unknown field in a lookup": () => c.lookup({ ...user("a").can("view").all("document"), limit: 2 } as never),
    "a filter that isn't an object": () => c.read("document" as never),
  };
  for (const [name, call] of Object.entries(bad)) {
    await t.test(name, async () => {
      await assert.rejects(
        async () => {
          const r = call();
          if (r && typeof (r as AsyncIterable<unknown>)[Symbol.asyncIterator] === "function") for await (const _ of r as AsyncIterable<unknown>);
          await r;
        },
        (e: TuplError) => e instanceof TuplError && e.code === "invalid_argument" && e.reason === "invalid",
      );
    });
  }
  assert.equal(sends, 0, "nothing was sent");
  // And the good forms still pass.
  await c.write([op.touch(rel), op.ensure(match("document", "x", "owner"))]);
  await c.using(atLeast("t")).check(check);
  await c.grant(rel.caveated("on_net", { cidr: "10.0.0.0/8" }), rel.caveated("on_net"), { ...rel, caveat: { name: "on_net", context: {} } });
  await c.decide(check.with({ user_ip: "10.1.2.3", at: new Date(0), cidrs: ["10.0.0.0/8"] }));
  assert.equal(sends, 4);
});

test("a call whose signal is already aborted is canceled, and not sent", async () => {
  let sends = 0;
  const c = new Client({ url: "http://tupl.test", fetch: async () => (sends++, new Response("{}")) });
  await assert.rejects(c.check(check, { signal: AbortSignal.abort() }), (e: TuplError) => e.code === "canceled");
  assert.equal(sends, 0);
});

// raw serves TCP: for each connection it reads one HTTP request, counts it,
// then does what answer says with the socket.
async function raw(t: { after(fn: () => void): void }, answer: (s: Socket) => void): Promise<{ url: string; requests: () => number }> {
  let requests = 0;
  const server = createServer((s) => {
    let data = "";
    s.on("data", (d) => {
      data += d;
      const end = data.indexOf("\r\n\r\n");
      if (end < 0) return;
      const len = Number(/content-length: *(\d+)/i.exec(data.slice(0, end))?.[1] ?? 0);
      if (data.length < end + 4 + len) return;
      data = "";
      requests++;
      answer(s);
    });
    s.on("error", () => {});
  });
  await new Promise<void>((r) => server.listen(0, "127.0.0.1", r));
  t.after(() => server.close());
  return { url: `http://127.0.0.1:${(server.address() as AddressInfo).port}`, requests: () => requests };
}

// The retry rule against real sockets, so a change in how fetch reports
// connection errors can't flip writes to always or never retried.
test("retries on real sockets", async (t) => {
  await t.test("a closed port: a write is sent 3 times", async () => {
    // Find a port nothing listens on: listen, note it, close.
    const probe = createServer();
    await new Promise<void>((r) => probe.listen(0, "127.0.0.1", r));
    const port = (probe.address() as AddressInfo).port;
    await new Promise<void>((r) => probe.close(() => r()));
    let attempts = 0;
    const counting: typeof fetch = (input, init) => {
      attempts++;
      return fetch(input, init);
    };
    await assert.rejects(new Client({ url: `http://127.0.0.1:${port}`, fetch: counting, retryBackoffMs: 1 }).grant(rel), (e: TuplError) => e.code === "unavailable");
    assert.equal(attempts, 3);
  });

  await t.test("a server that reads the request and hangs up", async () => {
    const w = await raw(t, (s) => s.destroy());
    await assert.rejects(new Client({ url: w.url, retryBackoffMs: 1 }).grant(rel), (e: TuplError) => e.code === "unavailable");
    assert.equal(w.requests(), 1, "a write is sent once: it may have been applied");
    const r = await raw(t, (s) => s.destroy());
    await assert.rejects(new Client({ url: r.url, retryBackoffMs: 1 }).check(check), (e: TuplError) => e.code === "unavailable");
    assert.equal(r.requests(), 3, "a read is retried");
  });

  await t.test("a reply cut off after its headers", async () => {
    const cut = (s: Socket) => {
      s.write('HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{"writ');
      setTimeout(() => s.destroy(), 10);
    };
    const w = await raw(t, cut);
    await assert.rejects(new Client({ url: w.url, retryBackoffMs: 1 }).grant(rel), (e: TuplError) => e.code === "unavailable");
    assert.equal(w.requests(), 1, "a write isn't retried after a cut-off reply");
    const r = await raw(t, cut);
    await assert.rejects(new Client({ url: r.url, retryBackoffMs: 1 }).check(check), (e: TuplError) => e.code === "unavailable");
    assert.equal(r.requests(), 3, "a read is");
  });
});

// The timeout bounds the whole call, not each read: a reply that keeps
// coming, a byte at a time, still ends at the deadline.
test("the deadline holds against a slow reply", async (t) => {
  const drip = (head: string, tail: string) => (s: Socket) => {
    s.write(head);
    let i = 0;
    const timer = setInterval(() => {
      if (i >= tail.length || s.destroyed) return clearInterval(timer);
      s.write(tail[i++] as string);
    }, 200);
    s.on("close", () => clearInterval(timer));
  };
  const drips = {
    "the body": drip("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 60\r\n\r\n", `{"result": "RESULT_HAS_PERMISSION"${" ".repeat(25)}}`),
    "the headers": drip("HTTP/1.1 200 OK\r\n", "Content-Type: application/json\r\nContent-Length: 2\r\n\r\n{}"),
  };
  for (const [name, answer] of Object.entries(drips)) {
    await t.test(`a reply that drips ${name}`, async () => {
      const s = await raw(t, answer);
      const start = performance.now();
      await assert.rejects(new Client({ url: s.url, timeoutMs: 500 }).check(check), (e: TuplError) => e.code === "deadline_exceeded");
      const took = performance.now() - start;
      assert.ok(took < 800, `took ${took}ms for a 500ms timeout`);
    });
  }
});

// A paged read ends after an error, so a loop that logs errors and goes on
// doesn't send the same page forever.
test("a paged read ends after an error", async () => {
  let sends = 0;
  const fetchFn: typeof fetch = async () => {
    sends++;
    return new Response('{"code":"permission_denied","message":"no"}', { status: 403, headers: { "Content-Type": "application/json" } });
  };
  const it = new Client({ url: "http://tupl.test", fetch: fetchFn }).read(match("document"));
  await assert.rejects(it.next(), (e: TuplError) => e.code === "permission_denied");
  assert.deepEqual(await it.next(), { done: true, value: undefined });
  assert.equal(sends, 1);
});

// A lookup slower than the timeout: the call ends at the deadline, and the
// request isn't sent later, when the caller has been told it failed.
test("nothing is sent after the deadline", async (t) => {
  const real = dns.lookup;
  // Patched for one host only.
  (dns as { lookup: unknown }).lookup = (host: string, ...rest: unknown[]) => {
    const cb = rest[rest.length - 1] as (...a: unknown[]) => void;
    if (host !== "slow.tupl.test") return (real as (...a: unknown[]) => void)(host, ...rest);
    setTimeout(() => (real as (...a: unknown[]) => void)("127.0.0.1", ...rest.slice(0, -1), cb), 800);
  };
  t.after(() => {
    (dns as { lookup: unknown }).lookup = real;
  });
  const s = await raw(t, (sock) => sock.end("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}"));
  const port = new URL(s.url).port;
  const start = performance.now();
  await assert.rejects(new Client({ url: `http://slow.tupl.test:${port}`, timeoutMs: 500 }).revoke(rel), (e: TuplError) => e.code === "deadline_exceeded");
  assert.ok(performance.now() - start < 800);
  await new Promise((r) => setTimeout(r, 1000));
  assert.equal(s.requests(), 0, "the revoke was sent after its deadline");
});

// A bad URL is the caller's mistake: invalid_argument when the client is
// built, never a retried unavailable.
test("bad URLs are refused", () => {
  const urls = ["localhost:8080", "not a url", "ftp://x", "", "http://", "http://127.0.0.1:1?x=1", "http://127.0.0.1:1#a", "http://127.0.0.1:1/p?"];
  const withCredentials = ["http://zuser:zpass-123@127.0.0.1:1", "http://zuser@127.0.0.1:1", "http://@127.0.0.1:1", "HTTPS://zuser:zpass-123@127.0.0.1:1/p?x"];
  for (const url of [...urls, ...withCredentials]) {
    let err: unknown;
    try {
      new Client({ url });
    } catch (e) {
      err = e;
    }
    assert.ok(err instanceof TuplError && err.code === "invalid_argument" && err.reason === "invalid", `${url}: ${err}`);
    // A user or password in the URL is shown nowhere.
    for (const p of [err.message, String(err), inspect(err), format("%o", err), JSON.stringify(err)]) {
      assert.ok(!p.includes("zuser") && !p.includes("zpass"), `${url}: the credentials are printed: ${p}`);
    }
  }
});

// Schemes are case-insensitive, and a path prefix is fine.
test("URL forms", () => {
  // An @ in the path isn't a user.
  for (const url of ["HTTP://127.0.0.1:1", "http://127.0.0.1:1/prefix/", "http://127.0.0.1:1/at@path"]) new Client({ url });
});

// A key with a control character, as a key read from a file may end in a
// newline, is refused, and nothing shows any part of it.
test("bad keys are refused", async () => {
  let sends = 0;
  const fetchFn: typeof fetch = async () => (sends++, new Response("{}"));
  for (const key of ["sekrit\nkey-456", "sekrit\rkey-456", "sekrit\u0000key-456", "sekritkey-456\n", "sekrit\tkey-456", "sekrit key-456", "sekrit€key-456", "sekritékey-456", "sekrit\u007fkey-456"]) {
    let err: unknown;
    try {
      new Client({ url: "http://tupl.test", key, fetch: fetchFn });
    } catch (e) {
      err = e;
    }
    assert.ok(err instanceof TuplError, `${JSON.stringify(key)}: ${err}`);
    assert.equal(err.code, "invalid_argument");
    assert.equal(err.reason, "invalid");
    for (const p of [String(err), err.stack ?? "", JSON.stringify(err), (await import("node:util")).inspect(err, { showHidden: true, depth: Infinity })]) {
      assert.ok(!p.includes("sekrit") && !p.includes("key-456"), `part of the key is printed: ${p}`);
    }
  }
  assert.equal(sends, 0);
});
