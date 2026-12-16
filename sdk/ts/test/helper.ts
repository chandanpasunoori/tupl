// The conformance test server: sdk/conformance/testserver, from
// $TUPL_TESTSERVER as make sets it, or else built here with go, so the
// tests never skip.
import { execFileSync, spawn } from "node:child_process";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { createInterface } from "node:readline";

function build(): string {
  const dir = mkdtempSync(join(tmpdir(), "tupl-ts-test-"));
  process.on("exit", () => rmSync(dir, { recursive: true, force: true }));
  const root = new URL("../../..", import.meta.url).pathname;
  const bins: [string, string][] = [["tupl", "./cmd/tupl"], ["tupl-testserver", "./sdk/conformance/testserver"]];
  for (const [out, pkg] of bins) {
    execFileSync("go", ["build", "-o", join(dir, out), pkg], { cwd: root, stdio: ["ignore", "ignore", "inherit"] });
  }
  return join(dir, "tupl-testserver");
}

export const helper: string = process.env.TUPL_TESTSERVER || build();

// What the quickstart prints, on every runtime and in a browser.
export const quickstartOutput = "alice can edit readme: true\nbob can edit readme: false\ncarol can edit readme: false\nbob can view document:readme\n";

export interface Server {
  url: string;
  // The admin listener, which serves /metrics.
  admin: string;
  keys: Record<string, string>;
}

// start runs the helper with these tupl serve flags, and stops it when the
// test ends.
export async function start(t: { after(fn: () => Promise<void> | void): void }, flags: Record<string, number> = {}): Promise<Server> {
  const args = ["--"];
  for (const name of Object.keys(flags).sort()) args.push(`--${name}=${flags[name]}`);
  const child = spawn(helper, args, { stdio: ["pipe", "pipe", "pipe"] });
  let stderr = "";
  child.stderr.on("data", (d) => (stderr += d));
  const exited = new Promise<number | null>((resolve) => child.on("exit", (code) => resolve(code)));
  t.after(async () => {
    child.stdin.end();
    let timer: NodeJS.Timeout | undefined;
    const code = await Promise.race([exited, new Promise<"timeout">((r) => (timer = setTimeout(() => r("timeout"), 10_000)))]);
    clearTimeout(timer);
    if (code === "timeout") {
      child.kill("SIGKILL");
      throw new Error("the test server didn't stop when its stdin closed");
    }
    if (code !== 0) throw new Error(`the test server exited with ${code}: ${stderr}`);
  });
  const line = await new Promise<string>((resolve, reject) => {
    const rl = createInterface({ input: child.stdout });
    rl.once("line", resolve);
    child.once("exit", () => reject(new Error(`the test server exited before printing its address: ${stderr}`)));
    setTimeout(() => reject(new Error(`the test server didn't start in 30s: ${stderr}`)), 30_000).unref();
  });
  const s = JSON.parse(line) as Server;
  s.keys.none = "";
  return s;
}

