// The built site in a real browser: the installed Chrome, driven by
// puppeteer-core, headless, with a new profile in a temporary folder that
// is removed afterwards. Run after the site is built: node --test site/test/
//
// TUPL_CHROME names another Chrome. Without a Chrome the test fails: a
// skipped browser test would prove nothing.
import { test, before, after } from "node:test";
import assert from "node:assert/strict";
import { createServer } from "node:http";
import { spawn } from "node:child_process";
import { existsSync } from "node:fs";
import { mkdtemp, readFile, rm, stat, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { extname, join, normalize, sep } from "node:path";
import { fileURLToPath } from "node:url";
import { deflateRawSync } from "node:zlib";
import puppeteer from "puppeteer-core";

const dist = fileURLToPath(new URL("../dist/", import.meta.url));
const chrome = process.env.TUPL_CHROME ?? "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome";
const types = {
  ".html": "text/html; charset=utf-8",
  ".js": "text/javascript; charset=utf-8",
  ".css": "text/css; charset=utf-8",
  ".svg": "image/svg+xml",
  ".wasm": "application/wasm",
};

// serve serves the site on a free local port. wasmType is the type .wasm
// files are sent as: some static hosts get it wrong.
async function serve(wasmType = types[".wasm"]) {
  const server = createServer(async (req, res) => {
    const path = decodeURIComponent(new URL(req.url, "http://x").pathname);
    let file = normalize(join(dist, path));
    if (!file.startsWith(dist.replace(/[\\/]$/, "") + sep) && file !== dist) {
      res.writeHead(403).end();
      return;
    }
    try {
      if ((await stat(file)).isDirectory()) file = join(file, "index.html");
      const body = await readFile(file);
      const type = extname(file) === ".wasm" ? wasmType : types[extname(file)] ?? "application/octet-stream";
      res.writeHead(200, { "content-type": type }).end(body);
    } catch {
      res.writeHead(404, { "content-type": "text/plain" }).end("not found");
    }
  });
  await new Promise((ok) => server.listen(0, "127.0.0.1", ok));
  return { server, origin: `http://127.0.0.1:${server.address().port}` };
}

let browser, profile, site, wrongType;

before(async () => {
  assert.ok(existsSync(join(dist, "playground", "tupl.wasm")), "build the site first: make site");
  assert.ok(existsSync(chrome), `no Chrome at ${chrome}; set TUPL_CHROME`);
  profile = await mkdtemp(join(tmpdir(), "tupl-site-e2e-"));
  browser = await puppeteer.launch({
    executablePath: chrome,
    headless: true,
    userDataDir: profile,
    args: ["--no-first-run", "--no-default-browser-check", "--disable-extensions", "--disable-sync", "--disable-background-networking", "--disable-component-update"],
  });
  site = await serve();
  wrongType = await serve("application/octet-stream");
});

after(async () => {
  await browser?.close();
  site?.server.close();
  wrongType?.server.close();
  if (profile) await rm(profile, { recursive: true, force: true });
});

// open loads url in a new page that records what the page asked for from
// anywhere but its own server, its errors, and any policy it broke.
async function open(url, origin = site.origin) {
  const page = await browser.newPage();
  const seen = { elsewhere: [], errors: [], requests: [] };
  await page.setRequestInterception(true);
  page.on("request", (r) => {
    const u = r.url();
    seen.requests.push(u);
    if (u.startsWith(origin + "/") || u.startsWith("data:") || u.startsWith("blob:")) r.continue();
    else {
      seen.elsewhere.push(u);
      r.abort();
    }
  });
  page.on("pageerror", (e) => seen.errors.push(`page: ${e.message}`));
  page.on("console", (m) => {
    if (m.type() === "error") seen.errors.push(`console: ${m.text()}`);
  });
  await page.evaluateOnNewDocument(() => {
    window.__violations = [];
    document.addEventListener("securitypolicyviolation", (e) => window.__violations.push(`${e.violatedDirective} ${e.blockedURI}`));
  });
  await page.goto(url, { waitUntil: "load" });
  return { page, seen };
}

async function clean(page, seen) {
  assert.deepEqual(seen.elsewhere, [], "requests to anywhere but the site");
  assert.deepEqual(seen.errors, [], "errors");
  assert.deepEqual(await page.evaluate(() => window.__violations), [], "content security policy violations");
}

const text = (page, sel) => page.$eval(sel, (e) => e.textContent);

async function ready(page) {
  await page.waitForFunction(() => /schema loads|schema has|assertions? fail|refused/.test(document.querySelector("[data-status]").textContent), { timeout: 20000 });
}

function shareHash(state) {
  const raw = Buffer.from(JSON.stringify({ v: 1, ...state }));
  return "#s=" + deflateRawSync(raw).toString("base64url");
}

test("the landing page draws the checks, and asks nothing of anywhere else", async () => {
  const { page, seen } = await open(site.origin + "/");
  await page.click('[data-ask="user:mallory"]');
  await page.waitForFunction(() => document.querySelector("[data-answer]").textContent === "Denied", { timeout: 10000 });
  assert.match(await text(page, "[data-why]"), /banned by document:readme#banned@user:mallory/);
  await page.click('[data-ask="user:bob"]');
  await page.waitForFunction(() => document.querySelector("[data-answer]").textContent === "Allowed", { timeout: 10000 });
  assert.match(await text(page, "[data-why]"), /folder:docs#viewer@user:bob/);
  // The code tabs: the arrow keys move between languages.
  await page.focus("#tab-go");
  await page.keyboard.press("ArrowRight");
  assert.equal(await page.$eval("#tab-ts", (e) => e.getAttribute("aria-selected")), "true");
  assert.equal(await page.$eval("#panel-go", (e) => e.hidden), true);
  await clean(page, seen);
  await page.close();
});

test("the docs link to each other", async () => {
  const { page, seen } = await open(site.origin + "/docs/");
  await Promise.all([page.waitForNavigation(), page.click('.docs-nav a[href="sdks/ts/"]')]);
  assert.equal(new URL(page.url()).pathname, "/docs/sdks/ts/");
  assert.match(await text(page, "h1"), /TypeScript/);
  await clean(page, seen);
  await page.close();
});

test("the playground checks, explains, and marks errors", async () => {
  const { page, seen } = await open(site.origin + "/playground/");
  await ready(page);
  assert.match(await text(page, "[data-status]"), /schema loads/);
  assert.match(await text(page, "[data-verdict]"), /Allowed/);
  assert.ok((await page.$$("[data-explain] li")).length > 5);
  assert.equal(await text(page, '[data-meta="assertions"]'), "6 of 6 pass");

  // Ask for someone who's banned.
  await page.$eval('[data-check-form] [name="subject"]', (e) => (e.value = ""));
  await page.type('[data-check-form] [name="subject"]', "user:dave");
  await page.waitForFunction(() => /Denied/.test(document.querySelector("[data-verdict]").textContent));

  // Completions: a type, then that type's ids.
  await page.$eval('[data-editor="relationships"] textarea', (t) => {
    t.focus();
    t.setSelectionRange(t.value.length, t.value.length);
  });
  await page.keyboard.press("Enter");
  await page.keyboard.type("fol");
  await page.waitForSelector(".complete:not([hidden])");
  await page.keyboard.press("Tab");
  const line = await page.$eval('[data-editor="relationships"] textarea', (t) => t.value.split("\n").pop());
  assert.equal(line, "folder:");
  assert.match(await page.$eval(".complete:not([hidden])", (e) => e.textContent), /docs/);
  // Type a mistake at the end of the schema.
  await page.$eval('[data-editor="schema"] textarea', (t) => {
    t.focus();
    t.setSelectionRange(t.value.length, t.value.length);
  });
  await page.keyboard.type("definition broken { relation r: nobody }");
  await page.waitForFunction(() => /schema has an error/.test(document.querySelector("[data-status]").textContent));
  assert.match(await text(page, '[data-problems="schema"]'), /nobody/);
  assert.ok(await page.$('[data-editor="schema"] .gutter .error'), "no mark in the gutter");
  assert.match(await text(page, "[data-verdict]"), /schema has errors/);

  await clean(page, seen);
  await page.close();
});

test("a share link opens the same playground", async () => {
  const { page, seen } = await open(site.origin + "/playground/");
  await ready(page);
  await page.select("[data-sample]", "repositories");
  await ready(page);
  // The moment checks judge expirations at goes with the link, so it
  // answers the same whenever it is opened.
  await page.type("[data-now]", "2026-12-31T00:00:00Z");
  await ready(page);
  await page.click("[data-share]");
  await page.waitForFunction(() => location.hash.startsWith("#s="));
  const url = page.url();
  const schema = await page.$eval('[data-editor="schema"] textarea', (t) => t.value);
  await clean(page, seen);
  await page.close();

  const again = await open(url);
  await ready(again.page);
  assert.equal(await again.page.$eval('[data-editor="schema"] textarea', (t) => t.value), schema);
  assert.equal(await again.page.$eval('[data-check-form] [name="subject"]', (e) => e.value), "user:dee");
  assert.equal(await again.page.$eval("[data-now]", (e) => e.value), "2026-12-31T00:00:00Z");
  await clean(again.page, again.seen);
  await again.page.close();
});

test("checks judge expirations at the playground's now", async () => {
  const { page, seen } = await open(site.origin + "/playground/");
  await ready(page);
  await page.select("[data-sample]", "expiring");
  await ready(page);
  assert.equal(await page.$eval("[data-now]", (e) => e.value), "2026-06-05T00:00:00Z");
  assert.match(await page.$eval("[data-status]", (e) => e.textContent), /every assertion passes/);
  // Past the contractor's end, cy's assertions fail.
  await page.$eval("[data-now]", (e) => { e.value = ""; });
  await page.type("[data-now]", "2026-07-02T00:00:00Z");
  await page.waitForFunction(() => /assertions fail/.test(document.querySelector("[data-status]").textContent), { timeout: 20000 });
  // A time that isn't one is said so.
  await page.$eval("[data-now]", (e) => { e.value = ""; });
  await page.type("[data-now]", "soon");
  await page.waitForFunction(() => /RFC 3339/.test(document.querySelector("[data-status]").textContent), { timeout: 20000 });
  await clean(page, seen);
  await page.close();
});

test("a caveat loads the engine with CEL, and the context decides", async () => {
  const { page, seen } = await open(site.origin + "/playground/");
  await ready(page);
  const cel = () => seen.requests.filter((u) => u.endsWith("/tupl-cel.wasm")).length;
  assert.equal(cel(), 0, "the engine with CEL loaded for a schema without a caveat");
  await page.select("[data-sample]", "network");
  await page.waitForFunction(() => /schema loads/.test(document.querySelector("[data-status]").textContent), { timeout: 30000 });
  assert.equal(cel(), 1, "the engine with CEL didn't load once");
  assert.match(await text(page, '[data-meta="assertions"]'), /^5 of 5 pass$/);
  assert.equal(await page.$eval("[data-context]", (e) => e.value), '{"user_ip": "10.1.2.3"}');
  assert.equal(await text(page, "[data-verdict] .stamp-word"), "Allowed");
  const context = async (value) => {
    await page.$eval("[data-context]", (e, v) => { e.value = v; e.dispatchEvent(new Event("input", { bubbles: true })); }, value);
  };
  await context("");
  await page.waitForFunction(() => document.querySelector("[data-verdict] .stamp-word")?.textContent === "Conditional", { timeout: 5000 });
  assert.match(await text(page, "[data-verdict] .detail"), /the context lacks user_ip/);
  await context('{"user_ip": "172.16.0.1"}');
  await page.waitForFunction(() => document.querySelector("[data-verdict] .stamp-word")?.textContent === "Denied", { timeout: 5000 });
  await context("[1]");
  await page.waitForFunction(() => document.querySelector("[data-context]").getAttribute("aria-invalid") === "true", { timeout: 5000 });
  // A share link keeps the context.
  const shared = shareHash({ schema: "", relationships: "", assertions: "", resource: "", permission: "", subject: "", now: "", context: '{"a": 1}' });
  const again = await open(site.origin + "/playground/" + shared);
  await ready(again.page);
  assert.equal(await again.page.$eval("[data-context]", (e) => e.value), '{"a": 1}');
  await again.page.close();
  await clean(page, seen);
  await page.close();
});

test("a share link's text stays text", async () => {
  const evil = '<img src=x onerror="window.__pwned=1"></script><script>window.__pwned=2</script>';
  const hash = shareHash({
    schema: `// ${evil}\ndefinition user {}\ndefinition doc { relation viewer: user }\n`,
    relationships: `doc:a#viewer@user:${evil}`,
    assertions: `allowed ${evil}`,
    resource: "doc:a",
    permission: "viewer",
    subject: `user:${evil}`,
  });
  const { page, seen } = await open(site.origin + "/playground/" + hash);
  await ready(page);
  await new Promise((ok) => setTimeout(ok, 300));
  assert.equal(await page.evaluate(() => window.__pwned), undefined, "a script ran");
  assert.deepEqual(seen.requests.filter((u) => /\/x$/.test(u)), [], "an image from the link loaded");
  assert.equal(await page.$('[data-playground] img'), null);
  assert.match(await page.$eval('[data-editor="schema"] pre', (e) => e.textContent), /<img src=x onerror=/);
  await clean(page, seen);
  await page.close();
});

test("a link that inflates past the limit is refused", async () => {
  const hash = shareHash({ schema: "a".repeat(40 << 20), relationships: "", assertions: "", resource: "", permission: "", subject: "" });
  assert.ok(hash.length < 100000, `the bomb is ${hash.length} characters`);
  const { page, seen } = await open(site.origin + "/playground/" + hash);
  await page.waitForFunction(() => !document.querySelector("[data-share-note]").hidden, { timeout: 20000 });
  assert.match(await text(page, "[data-share-note]"), /over 1 MB/);
  await ready(page);
  assert.match(await text(page, "[data-status]"), /schema loads/);
  await clean(page, seen);
  await page.close();

  const bad = await open(site.origin + "/playground/#s=not*base64");
  await bad.page.waitForFunction(() => !document.querySelector("[data-share-note]").hidden, { timeout: 20000 });
  assert.match(await text(bad.page, "[data-share-note]"), /damaged/);
  await clean(bad.page, bad.seen);
  await bad.page.close();
});

test("every page fits a phone's width", async () => {
  for (const path of ["/", "/docs/", "/docs/schema/", "/docs/comparison/", "/playground/"]) {
    const page = await browser.newPage();
    await page.setViewport({ width: 390, height: 844, deviceScaleFactor: 2, isMobile: true, hasTouch: true });
    await page.goto(site.origin + path, { waitUntil: "load" });
    if (path === "/playground/") await ready(page);
    const wide = await page.evaluate(() => {
      const w = document.documentElement.clientWidth;
      return document.documentElement.scrollWidth > w ? `${document.documentElement.scrollWidth} > ${w}` : "";
    });
    assert.equal(wide, "", `${path} is wider than the screen`);
    await page.close();
  }
});

test("a link at the schema's limits answers quickly", async () => {
  const state = (schema) => ({ schema, relationships: "doc:d#viewer@user:alice", assertions: "", resource: "doc:d", permission: "view", subject: "user:bob" });
  const chain = "viewer" + " - viewer".repeat(255);
  const longest = shareHash(state(`definition user {}\ndefinition doc {\n\trelation viewer: user\n\tpermission view = ${chain}\n}\n`));
  const t0 = Date.now();
  const { page, seen } = await open(site.origin + "/playground/" + longest);
  await ready(page);
  await page.waitForFunction(() => /Denied/.test(document.querySelector("[data-verdict]").textContent), { timeout: 5000 });
  assert.ok(Date.now() - t0 < 5000, `took ${Date.now() - t0}ms`);
  assert.ok((await page.$$("[data-explain] li")).length < 1000);
  await clean(page, seen);
  await page.close();

  // Nesting past the limit is an error in the editor, not a crash.
  const deep = "(".repeat(100000) + "viewer" + ")".repeat(100000);
  const nested = shareHash(state(`definition user {}\ndefinition doc {\n\trelation viewer: user\n\tpermission view = ${deep}\n}\n`));
  const second = await open(site.origin + "/playground/" + nested);
  await ready(second.page);
  assert.match(await text(second.page, '[data-problems="schema"]'), /more than 32 deep/);
  await clean(second.page, second.seen);
  await second.page.close();
});

test("the engine loads from a host that sends the wrong type", async () => {
  const { page, seen } = await open(wrongType.origin + "/playground/", wrongType.origin);
  await ready(page);
  assert.match(await text(page, "[data-status]"), /schema loads/);
  await clean(page, seen);
  await page.close();
});

// tupl serves the same playground from its binary: TUPL_BIN names one built
// with make tupl. Opened with a validation file, the link it prints carries
// the file's state, which the page reads as it reads a share link.
test("tupl playground serves it, opened with a validation file", async () => {
  const bin = process.env.TUPL_BIN;
  assert.ok(bin && existsSync(bin), "set TUPL_BIN to a tupl built with make tupl");
  const dir = await mkdtemp(join(tmpdir(), "tupl-playground-e2e-"));
  const schema = "definition user {}\n\ndefinition doc {\n\trelation viewer: user\n\tpermission view = viewer\n}";
  const yaml = "schema: |-\n" + schema.split("\n").map((l) => "  " + l).join("\n") +
    "\nrelationships: |-\n  doc:readme#viewer@user:ann\nassertions:\n  assertTrue:\n    - doc:readme#view@user:ann\n  assertFalse:\n    - doc:readme#view@user:bob\n";
  await writeFile(join(dir, "model.yaml"), yaml);
  const child = spawn(bin, ["playground", join(dir, "model.yaml")], { stdio: ["ignore", "pipe", "pipe"] });
  try {
    const url = await new Promise((ok, fail) => {
      let out = "";
      child.stdout.on("data", (d) => {
        out += d;
        if (out.includes("\n")) ok(out.split("\n")[0]);
      });
      child.on("exit", (code) => fail(new Error(`tupl playground exited with ${code}`)));
      setTimeout(() => fail(new Error("tupl playground printed no address in 10s")), 10000).unref();
    });
    assert.match(url, /^http:\/\/127\.0\.0\.1:\d+\/#s=[A-Za-z0-9_-]+$/);
    const origin = new URL(url).origin;
    const res = await fetch(origin + "/");
    assert.equal(res.status, 200);
    assert.match(res.headers.get("content-security-policy") ?? "", /^default-src 'self'; script-src 'self' 'wasm-unsafe-eval'/);
    const { page, seen } = await open(url, origin);
    await ready(page);
    assert.equal(await page.$eval('[data-editor="schema"] textarea', (t) => t.value), schema);
    assert.equal(await page.$eval('[data-editor="relationships"] textarea', (t) => t.value), "doc:readme#viewer@user:ann");
    assert.match(await page.$eval('[data-editor="assertions"] textarea', (t) => t.value), /allowed doc:readme#view@user:ann/);
    assert.match(await text(page, "[data-status]"), /schema loads/);
    assert.ok(!(await page.$('a[href*="docs/"]')), "the standalone playground links to docs it doesn't have");
    await clean(page, seen);
    await page.close();
  } finally {
    child.kill();
    await rm(dir, { recursive: true, force: true });
  }
});
