// The client in a real browser: the installed Chrome, headless, with a new
// profile in a temporary folder that is removed afterwards. TUPL_CHROME names
// another Chrome. Without a Chrome the test fails: a skipped browser test
// would prove nothing.
//
// tupl doesn't answer CORS preflights, so a page can call it only on the
// page's own origin. The first page comes from a server that also forwards
// /tupl.v1.* to tupl, as a reverse proxy would, and runs the quickstart's
// steps. The second is the same page calling tupl on tupl's own origin: the
// browser must refuse it before anything is written.
import { spawn } from "node:child_process";
import { existsSync } from "node:fs";
import { mkdtemp, readFile, rm } from "node:fs/promises";
import { createServer, request, type IncomingMessage, type ServerResponse } from "node:http";
import { type AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test, type TestContext } from "node:test";
import assert from "node:assert/strict";

import { Client, TuplError } from "../dist/esm/index.js";
import { quickstartOutput, start } from "./helper.ts";

const chrome = process.env.TUPL_CHROME || "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome";

// What the page reports: what the quickstart printed, or the error that
// stopped it.
interface Result {
  out: string;
  error: { code: string; message: string } | null;
}

interface Page {
  url: string;
  result: Promise<Result>;
  // Every request the page's server answered, for a failure's message.
  log: string[];
}

const files: Record<string, [string, URL]> = {
  "/": ["text/html; charset=utf-8", new URL("browser/index.html", import.meta.url)],
  "/page.js": ["text/javascript; charset=utf-8", new URL("browser/page.js", import.meta.url)],
  "/tupl.js": ["text/javascript; charset=utf-8", new URL("../dist/esm/index.js", import.meta.url)],
};

// serve serves the page on a free local port. With proxy, it also forwards
// /tupl.v1.* to tupl, and tells the page to call its own origin; without,
// it tells the page to call tupl directly.
async function serve(t: TestContext, tupl: string, key: string, proxy: boolean): Promise<Page> {
  const log: string[] = [];
  let report!: (r: Result) => void;
  const result = new Promise<Result>((resolve) => (report = resolve));
  let origin = "";
  const server = createServer(async (req, res) => {
    const path = new URL(req.url ?? "/", "http://x").pathname;
    res.on("finish", () => log.push(`${req.method} ${path} ${res.statusCode}`));
    if (proxy && path.startsWith("/tupl.v1.")) {
      forward(req, res, new URL(tupl));
      return;
    }
    if (req.method === "POST" && path === "/result") {
      let body = "";
      for await (const chunk of req) body += chunk;
      res.writeHead(204).end();
      report(JSON.parse(body) as Result);
      return;
    }
    if (req.method === "GET" && path === "/config.json") {
      res.writeHead(200, { "content-type": "application/json" }).end(JSON.stringify({ url: proxy ? origin : tupl, key }));
      return;
    }
    const file = req.method === "GET" ? files[path] : undefined;
    if (!file) {
      res.writeHead(404, { "content-type": "text/plain" }).end("not found");
      return;
    }
    res.writeHead(200, { "content-type": file[0] }).end(await readFile(file[1]));
  });
  await new Promise<void>((ok) => server.listen(0, "127.0.0.1", ok));
  t.after(() => {
    server.closeAllConnections();
    server.close();
  });
  origin = `http://127.0.0.1:${(server.address() as AddressInfo).port}`;
  return { url: `${origin}/`, result, log };
}

// forward sends a request on to tupl and its reply back, as a reverse proxy
// would, dropping the hop-by-hop connection header.
function forward(req: IncomingMessage, res: ServerResponse, to: URL): void {
  const headers = { ...req.headers, host: to.host, connection: "close" };
  const up = request({ host: to.hostname, port: to.port, method: req.method, path: req.url, headers, agent: false }, (r) => {
    res.writeHead(r.statusCode ?? 502, r.headers);
    r.pipe(res);
  });
  up.on("error", (e) => {
    if (res.headersSent) res.destroy(e);
    else res.writeHead(502, { "content-type": "text/plain" }).end(String(e));
  });
  req.pipe(up);
}

// open loads the page in a headless Chrome with a new profile, and returns
// what the page reports.
async function open(t: TestContext, page: Page): Promise<Result> {
  assert.ok(existsSync(chrome), `no Chrome at ${chrome}; set TUPL_CHROME`);
  const profile = await mkdtemp(join(tmpdir(), "tupl-ts-browser-"));
  const args = ["--headless", `--user-data-dir=${profile}`, "--no-first-run", "--no-default-browser-check", "--disable-extensions", "--disable-sync", "--disable-background-networking", "--disable-component-update", page.url];
  const child = spawn(chrome, args, { stdio: ["ignore", "ignore", "pipe"] });
  let stderr = "";
  child.stderr.on("data", (d) => (stderr += d));
  const exited = new Promise<string>((resolve) => {
    child.once("exit", (code, signal) => resolve(String(code ?? signal)));
    child.once("error", (e) => resolve(String(e)));
  });
  t.after(async () => {
    child.kill();
    let timer: NodeJS.Timeout | undefined;
    const gone = await Promise.race([exited.then(() => true), new Promise<false>((r) => (timer = setTimeout(() => r(false), 10_000)))]);
    clearTimeout(timer);
    if (!gone) {
      child.kill("SIGKILL");
      await exited;
    }
    await rm(profile, { recursive: true, force: true, maxRetries: 5 });
  });
  const why = (what: string) => new Error(`${what}. The page's server answered: ${page.log.join(", ") || "nothing"}. Chrome said: ${stderr.slice(-2000)}`);
  let timer: NodeJS.Timeout | undefined;
  try {
    return await Promise.race([
      page.result,
      exited.then((how): never => {
        throw why(`Chrome exited (${how}) before the page reported`);
      }),
      new Promise<never>((_, reject) => (timer = setTimeout(() => reject(why("the page didn't report in 30s")), 30_000))),
    ]);
  } finally {
    clearTimeout(timer);
  }
}

test("the quickstart in Chrome, with tupl on the page's origin", async (t) => {
  const s = await start(t);
  const page = await serve(t, s.url, s.keys.admin ?? "", true);
  assert.deepEqual(await open(t, page), { out: quickstartOutput, error: null });
});

test("Chrome refuses a page calling tupl on another origin, and nothing is written", async (t) => {
  const s = await start(t);
  const page = await serve(t, s.url, s.keys.admin ?? "", false);
  const r = await open(t, page);
  assert.equal(r.out, "");
  assert.equal(r.error?.code, "unavailable", `the browser should refuse the request, but the page got ${JSON.stringify(r.error)}`);
  // The browser stopped at the preflight, so the schema never reached tupl.
  await assert.rejects(new Client({ url: s.url, key: s.keys.admin }).readSchema(), (e) => e instanceof TuplError && e.reason === "no_schema");
});
