// The examples run against a real server, so they can't rot, on each
// runtime the README names. A missing runtime fails the test: an example
// never run on Bun or Deno proves nothing there. TUPL_BUN and TUPL_DENO name
// other binaries.
import { execFile } from "node:child_process";
import { promisify } from "node:util";
import { test } from "node:test";
import assert from "node:assert/strict";

import { quickstartOutput, start, type Server } from "./helper.ts";

const run = promisify(execFile);

// Each runtime's command for an example. Deno may reach only the server and
// read only the two variables the example uses.
const runtimes: Record<string, (file: string, s: Server) => [string, ...string[]]> = {
  "Node.js": (file) => [process.execPath, file],
  Bun: (file) => [process.env.TUPL_BUN || "bun", "--no-install", file],
  Deno: (file, s) => [process.env.TUPL_DENO || "deno", "run", "--no-prompt", "--no-lock", `--allow-net=${new URL(s.url).host}`, "--allow-env=TUPL_URL,TUPL_KEY", file],
};

// The same quickstart as TypeScript, as ESM, and as CommonJS JavaScript,
// which loads the CommonJS build through require("tupl-client").
for (const [name, command] of Object.entries(runtimes)) {
  for (const file of ["quickstart.ts", "quickstart.cjs"]) {
    test(`examples/${file} on ${name}`, async (t) => {
      const s = await start(t);
      const [cmd, ...args] = command(new URL(`../examples/${file}`, import.meta.url).pathname, s);
      const { stdout } = await run(cmd, args, {
        cwd: new URL("..", import.meta.url).pathname,
        env: { ...process.env, TUPL_URL: s.url, TUPL_KEY: s.keys.admin, DENO_NO_UPDATE_CHECK: "1" },
      }).catch((e: NodeJS.ErrnoException) => {
        throw e.code === "ENOENT" ? new Error(`no ${cmd}: the examples must run on ${name}; install it, or name it in TUPL_${name.toUpperCase()}`) : e;
      });
      assert.equal(stdout, quickstartOutput);
    });
  }
}
