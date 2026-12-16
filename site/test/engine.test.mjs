// The playground's engines, tupl.wasm and tupl-cel.wasm, through the
// JavaScript API the page calls, under Node: wasm_exec.js runs there as it
// does in a browser. Run after the site is built: node --test site/test/
import { test, before } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { fileURLToPath, pathToFileURL } from "node:url";

const dist = fileURLToPath(new URL("../dist/", import.meta.url));
let z;

before(async () => {
  await import(pathToFileURL(dist + "playground/wasm_exec.js").href);
  const go = new globalThis.Go();
  const { instance } = await WebAssembly.instantiate(readFileSync(dist + "playground/tupl.wasm"), go.importObject);
  go.run(instance);
  z = globalThis.tupl;
  assert.ok(z, "tupl.wasm didn't register globalThis.tupl");
});

const call = (name, ...args) => JSON.parse(z[name](...args));

test("the samples load cleanly, and their assertions pass", () => {
  const samples = call("samples");
  assert.equal(samples.length, 6);
  for (const s of samples) {
    assert.deepEqual(call("setNow", s.now ?? ""), {}, s.name);
    const l = call("load", s.schema, s.relationships);
    // tupl.wasm leaves CEL out: a caveat's sample says it needs it.
    if (l.schema.some((p) => p.code === "needs-cel")) {
      assert.equal(s.name, "network");
      continue;
    }
    assert.deepEqual([l.schema, l.relationships], [[], []], s.name);
    assert.ok(l.count > 0 && l.types.length > 0, s.name);
    const as = call("assertions", s.assertions);
    assert.ok(as.length >= 5 && as.every((a) => a.pass), `${s.name}: ${JSON.stringify(as.filter((a) => !a.pass))}`);
  }
  call("setNow", "");
});

test("a schema error comes back with its line and column", () => {
  const l = call("load", "definition user {}\n\ndefinition doc {\n\trelation viewer: nobody\n}\n", "");
  assert.equal(l.schema.length, 1);
  assert.equal(l.schema[0].line, 4);
  assert.ok(l.schema[0].col > 1 && l.schema[0].msg.length > 0);
  const c = call("check", "doc:a", "viewer", "user:b");
  assert.match(c.error, /schema has errors/);
});

test("a check answers, and explains", () => {
  const s = call("samples")[0];
  call("load", s.schema, s.relationships);
  const yes = call("check", "document:readme", "view", "user:alice");
  assert.equal(yes.allowed, true);
  assert.equal(yes.explanation.kind, "permission");
  assert.equal(yes.explanation.allowed, true);
  assert.ok(yes.explanation.children.length > 0);
  assert.match(yes.text, /✓ document:readme#view/);
  const no = call("check", "document:readme", "view", "user:dave");
  assert.equal(no.allowed, false);
  assert.match(no.text, /banned/);
  const bad = call("check", "document:readme", "view", "not a subject");
  assert.ok(bad.error);
});

test("lookups and expand", () => {
  const s = call("samples")[0];
  call("load", s.schema, s.relationships);
  assert.deepEqual(call("lookup", "document", "view", "user:alice").items, ["faq", "readme"]);
  assert.ok(call("lookupSubjects", "document:faq", "view", "user").items.includes("user:*"));
  const e = call("expand", "folder:docs", "view");
  assert.ok(e.tree && e.tree.children.length > 0);
});

test("assertions report each line", () => {
  const s = call("samples")[0];
  call("load", s.schema, s.relationships);
  const as = call("assertions", "allowed document:readme#view@user:dave\nmaybe x\n// skipped\ndenied document:readme#view@user:dave");
  assert.equal(as.length, 3);
  assert.deepEqual([as[0].line, as[0].pass, as[0].want, as[0].got], [1, false, "allowed", "denied"]);
  assert.ok(as[1].error);
  assert.deepEqual([as[2].line, as[2].pass], [4, true]);
});

test("format, and a validation file out and back", () => {
  assert.match(call("format", "definition user {}\ndefinition doc { relation v: user }").text, /\trelation v: user\n/);
  assert.ok(call("format", "definition {").problems.length > 0);
  const s = call("samples")[1];
  const yaml = JSON.parse(z.exportYAML(s.schema, s.relationships, s.assertions));
  assert.match(yaml, /^schema: \|/);
  const back = call("importYAML", yaml);
  assert.equal(back.schema, s.schema);
  assert.equal(back.error, undefined);
  call("load", back.schema, back.relationships);
  assert.ok(call("assertions", back.assertions).every((a) => a.pass));
  assert.ok(call("importYAML", "schemaFile: x.zed\n").error);
});

test("arguments that aren't strings are read as empty", () => {
  const l = JSON.parse(z.load(42, undefined));
  assert.ok(l.schema.length > 0 || l.types.length === 0);
  assert.ok(call("check", null, {}, []).error);
});

test("expirations judge at the session's now, which a validation file carries", () => {
  const schema = "use expiration\ndefinition user {}\ndefinition doc {\n  relation viewer: user | user with expiration\n}\n";
  const l = call("load", schema, "doc:d#viewer@user:ann[expiration:2020-01-01T00:00:00Z]\n");
  assert.equal(l.count, 1, JSON.stringify(l));
  assert.deepEqual(call("setNow", "2019-12-31T23:59:59Z"), {});
  assert.equal(call("check", "doc:d", "viewer", "user:ann").allowed, true);
  assert.deepEqual(call("setNow", "2020-01-01T00:00:00Z"), {});
  assert.equal(call("check", "doc:d", "viewer", "user:ann").allowed, false);
  assert.match(call("setNow", "tomorrow").error, /RFC 3339/);
  const yaml = JSON.parse(z.exportYAML(schema, "", "", "2019-12-31T23:59:59Z"));
  assert.match(yaml, /^now: 2019-12-31T23:59:59Z$/m);
  assert.equal(call("importYAML", yaml).now, "2019-12-31T23:59:59Z");
  call("setNow", "");
});

// The page loads tupl-cel.wasm beside tupl.wasm when a schema has a
// caveat; it registers over the first, and has everything the first has,
// and CEL.
test("the engine with CEL runs caveats, with the check's context and an assertion's own", async () => {
  const first = globalThis.tupl;
  delete globalThis.tupl;
  const go = new globalThis.Go();
  const { instance } = await WebAssembly.instantiate(readFileSync(dist + "playground/tupl-cel.wasm"), go.importObject);
  go.run(instance);
  const zc = globalThis.tupl;
  assert.ok(zc && zc !== first, "tupl-cel.wasm didn't register globalThis.tupl");
  const callc = (name, ...args) => JSON.parse(zc[name](...args));
  const s = callc("samples").find((x) => x.name === "network");
  const l = callc("load", s.schema, s.relationships);
  assert.deepEqual([l.schema, l.relationships], [[], []]);
  const as = callc("assertions", s.assertions);
  assert.ok(as.length >= 5 && as.every((a) => a.pass), JSON.stringify(as.filter((a) => !a.pass)));
  assert.deepEqual(callc("setContext", s.context), {});
  assert.equal(callc("check", s.resource, s.permission, s.subject).result, "allowed");
  assert.deepEqual(callc("setContext", ""), {});
  const open = callc("check", s.resource, s.permission, s.subject);
  assert.deepEqual([open.result, open.allowed, open.missing], ["conditional", false, ["user_ip"]]);
  assert.ok(callc("setContext", "[1]").error);
  // The first engine still answers for itself.
  assert.ok(JSON.parse(first.samples()).length === 6);
  globalThis.tupl = first;
});
