// The examples run against a real server, so they can't rot.
import { execFile } from "node:child_process";
import { promisify } from "node:util";
import { test } from "node:test";
import assert from "node:assert/strict";

import { start } from "./helper.ts";

const run = promisify(execFile);

const want = "alice can edit readme: true\nbob can edit readme: false\ncarol can edit readme: false\nbob can view document:readme\n";

// The same quickstart as TypeScript, as ESM, and as CommonJS JavaScript for
// Node.js, which loads the CommonJS build through require("zbar").
for (const file of ["quickstart.ts", "quickstart.cjs"]) {
  test(`examples/${file}`, async (t) => {
    const s = await start(t);
    const { stdout } = await run(process.execPath, [new URL(`../examples/${file}`, import.meta.url).pathname], {
      env: { ...process.env, ZBAR_URL: s.url, ZBAR_KEY: s.keys.admin },
    });
    assert.equal(stdout, want);
  });
}
