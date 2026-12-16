// The SDK conformance cases (sdk/conformance/cases) against a real server,
// started per case by the helper in $TUPL_TESTSERVER. See
// sdk/conformance/README.md for the format.
import { readdirSync, readFileSync } from "node:fs";
import { test } from "node:test";
import assert from "node:assert/strict";

import {
  Client,
  TuplError,
  atLeast,
  exact,
  full,
  latest,
  op,
  relationshipString,
  subjectString,
  type CheckRequest,
  type Consistency,
  type Explanation,
  type Filter,
  type ObjectRef,
  type Relationship,
  type SubjectRef,
  type Tree,
  type WriteOp,
} from "../dist/esm/index.js";
import { start } from "./helper.ts";

const dir = new URL("../../conformance/cases/", import.meta.url);

interface CaseFilter {
  resource_type?: string;
  resource_id?: string;
  relation?: string;
  subject?: { type: string; id?: string; relation?: string; non_wildcard?: boolean };
}

// Steps are read field by field.
type Step = Record<string, any>;

interface Case {
  name: string;
  skip?: Record<string, string>;
  server?: Record<string, number>;
  limits?: Record<string, number>;
  schema?: string;
  relationships?: string[];
  steps: Step[];
}

function parseObject(s: string): ObjectRef {
  const i = s.indexOf(":");
  if (i < 0) throw new Error(`object ${s}: no ':'`);
  return { type: s.slice(0, i), id: s.slice(i + 1) };
}

// Splits like the Go parser: the first ':', then '#' (never in ids).
function parseSubject(s: string): SubjectRef {
  const o = parseObject(s);
  const h = o.id.indexOf("#");
  return h < 0 ? o : { type: o.type, id: o.id.slice(0, h), relation: o.id.slice(h + 1) };
}

function isJSON(s: string): boolean {
  try {
    JSON.parse(s);
    return true;
  } catch {
    return false;
  }
}

// A relationship may end in a caveat, [name] or [name:<JSON object>], and an
// expiration, [expiration:<RFC 3339 time>], in either order.
function parseRelationship(s: string): Relationship {
  const b = s.indexOf("[");
  const key = b < 0 ? s : s.slice(0, b);
  const h = key.indexOf("#");
  const at = key.indexOf("@", h);
  if (h < 0 || at < 0) throw new Error(`relationship ${s}: needs '#' and '@'`);
  const r: Relationship = { resource: parseObject(key.slice(0, h)), relation: key.slice(h + 1, at), subject: parseSubject(key.slice(at + 1)) };
  for (let rest = b < 0 ? "" : s.slice(b); rest; ) {
    const m = /^\[([^:\]]+)(\]|:)/.exec(rest);
    if (!m) throw new Error(`relationship ${s}: can't read ${rest}`);
    if (m[2] === "]") {
      r.caveat = { name: m[1]! };
      rest = rest.slice(m[0].length);
      continue;
    }
    const start = m[0].length;
    let end = rest.indexOf("]", start);
    // A context may hold ']': it ends at the first ']' after a whole JSON value.
    if (m[1] !== "expiration") while (end >= 0 && !isJSON(rest.slice(start, end))) end = rest.indexOf("]", end + 1);
    if (end < 0) throw new Error(`relationship ${s}: an unclosed [${m[1]}:`);
    const value = rest.slice(start, end);
    if (m[1] === "expiration") r.expiresAt = value;
    else r.caveat = { name: m[1]!, context: JSON.parse(value) };
    rest = rest.slice(end + 1);
  }
  return r;
}

function filterOf(f: CaseFilter): Filter {
  const out: Filter = {};
  if (f.resource_type) out.resourceType = f.resource_type;
  if (f.resource_id) out.resourceId = f.resource_id;
  if (f.relation) out.relation = f.relation;
  if (f.subject) {
    out.subject = { type: f.subject.type };
    if (f.subject.id) out.subject.id = f.subject.id;
    if (f.subject.relation !== undefined) out.subject.relation = f.subject.relation;
    if (f.subject.non_wildcard) out.subject.nonWildcard = true;
  }
  return out;
}

function checkOf(x: Step): CheckRequest {
  const c: CheckRequest = { resource: parseObject(x.resource), permission: x.permission, subject: parseSubject(x.subject) };
  if (x.legacy_allowed !== undefined) c.legacyAllowed = x.legacy_allowed;
  if (x.context !== undefined) c.context = x.context;
  return c;
}

// withContext adds a step's context to a lookup, only when it has one.
function withContext<T extends object>(req: T, s: Step): T & { context?: Record<string, unknown> } {
  return s.context === undefined ? req : { ...req, context: s.context };
}

// compared sums the server's tupl_compared_checks_total by outcome, over its
// other labels, leaving out outcomes with no checks.
async function compared(admin: string): Promise<Record<string, number>> {
  const res = await fetch(`${admin}/metrics`);
  if (!res.ok) throw new Error(`GET /metrics: ${res.status}`);
  const out: Record<string, number> = {};
  for (const line of (await res.text()).split("\n")) {
    if (!line.startsWith("tupl_compared_checks_total{")) continue;
    const m = /outcome="([^"]*)".*\s(\S+)$/.exec(line);
    if (!m) throw new Error(`a metrics line without an outcome and a count: ${line}`);
    out[m[1]!] = (out[m[1]!] ?? 0) + Number(m[2]);
  }
  for (const k of Object.keys(out)) if (out[k] === 0) delete out[k];
  return out;
}

async function collect<T>(it: AsyncIterable<T>, str: (v: T) => string): Promise<string[]> {
  const out: string[] = [];
  for await (const v of it) out.push(str(v));
  return out;
}

async function runCase(t: { after(fn: () => Promise<void> | void): void }, file: string, c: Case): Promise<void> {
  const server = await start(t, { ...c.server, ...c.limits });
  const api = (key: string, pageSize: number): Client => {
    const k = server.keys[key];
    if (k === undefined) throw new Error(`${file}: no key ${key}`);
    return new Client({ url: server.url, key: k, pageSize });
  };
  const tokens = new Map<string, string>();
  const admin = api("admin", 0);
  if (c.schema) tokens.set("schema", (await admin.writeSchema(c.schema)).token);
  if (c.relationships?.length) tokens.set("setup", await admin.grant(...c.relationships.map(parseRelationship)));

  const consistency = (s = ""): Consistency => {
    const i = s.indexOf(":");
    const mode = i < 0 ? s : s.slice(0, i);
    let tok = i < 0 ? "" : s.slice(i + 1);
    if (tok.startsWith("$")) {
      const saved = tokens.get(tok.slice(1));
      if (saved === undefined) throw new Error(`no token saved as ${tok}`);
      tok = saved;
    }
    switch (mode) {
      case "":
      case "full":
        return full();
      case "latest":
        return latest();
      case "at_least":
        return atLeast(tok);
      case "exact":
        return exact(tok);
    }
    throw new Error(`unknown consistency ${s}`);
  };

  for (const [i, s] of c.steps.entries()) {
    const where = `${file} step ${i} (${s.op})`;
    const z = api(s.key ?? "admin", s.page_size ?? 0).using(consistency(s.consistency));
    const opts = s.expired_deadline ? { deadline: Date.now() - 1000 } : {};
    let got: unknown;
    let token = "";
    let err: unknown;
    try {
      if (s.op === "compared") got = await compared(server.admin);
      else [got, token] = await call(z, s, opts, c);
    } catch (e) {
      err = e;
    }
    if (s.error) {
      if (!(err instanceof TuplError)) assert.fail(`${where}: got ${JSON.stringify(got)} (${err}); want error ${s.error}`);
      assert.equal(err.code, s.error, `${where}: ${err.message}`);
      if (s.reason) assert.equal(err.reason, s.reason, `${where}: reason of ${err.message}`);
      continue;
    }
    if (err) throw new Error(`${where}: ${err}`);
    if (s.save) tokens.set(s.save, token);
    let want = s.want;
    if (want === undefined && s.op === "read_schema") want = c.schema;
    if (want !== undefined) assert.deepEqual(JSON.parse(JSON.stringify(got)), want, where);
  }
}

async function call(z: Client, s: Step, opts: { deadline?: number }, c: Case): Promise<[unknown, string]> {
  switch (s.op) {
    case "check": {
      // decide, so that false is a denial and a conditional answer is
      // "conditional", with what it lacks.
      const d = await z.decide(checkOf(s), opts);
      if (d.result !== "conditional") return [d.result === "allowed", ""];
      if (s.missing !== undefined) assert.deepEqual(d.missing, s.missing, "the parameters a conditional answer lacks");
      return ["conditional", ""];
    }
    case "check_all":
      return [await z.checkAll(s.checks.map(checkOf), opts), ""];
    case "explain": {
      const r = await z.explain(checkOf(s), opts);
      const found = new Set<string>();
      const walk = (e?: Explanation) => {
        if (!e) return;
        if (e.relationship) found.add(e.relationship);
        e.children.forEach(walk);
      };
      walk(r.explanation);
      for (const rel of s.relationships ?? []) {
        if (!found.has(rel)) throw new Error(`the explanation doesn't show ${rel}; it shows ${[...found].sort()}`);
      }
      return [r.allowed, ""];
    }
    case "grant":
      return [undefined, await z.write([op.touch(...s.relationships.map(parseRelationship))], opts)];
    case "revoke":
      return [undefined, await z.write([op.delete(...s.relationships.map(parseRelationship))], opts)];
    case "write": {
      const ops: WriteOp[] = [];
      if (s.touch) ops.push(op.touch(...s.touch.map(parseRelationship)));
      if (s.create) ops.push(op.create(...s.create.map(parseRelationship)));
      if (s.delete) ops.push(op.delete(...s.delete.map(parseRelationship)));
      for (const f of s.require ?? []) ops.push(op.require(filterOf(f)));
      for (const f of s.forbid ?? []) ops.push(op.forbid(filterOf(f)));
      for (const f of s.ensure ?? []) ops.push(op.ensure(filterOf(f)));
      for (const f of s.ensure_none ?? []) ops.push(op.ensureNone(filterOf(f)));
      return [undefined, await z.write(ops, opts)];
    }
    case "read":
      return [await collect(z.read(filterOf(s.filter), opts), relationshipString), ""];
    case "lookup": {
      const req = withContext({ resourceType: s.resource_type, permission: s.permission, subject: parseSubject(s.subject) }, s);
      return [await collect(z.lookup(req, opts), (id) => id), ""];
    }
    case "lookup_subjects": {
      const req = withContext({ resource: parseObject(s.resource), permission: s.permission, subjectType: s.subject_type }, s);
      return [await collect(z.lookupSubjects(req, opts), subjectString), ""];
    }
    case "expand": {
      const res = parseObject(s.resource);
      const tree = await z.expand(res.type, res.id, s.relation, opts);
      const found = new Set<string>();
      const walk = (n: Tree) => {
        n.subjects.forEach((x) => found.add(subjectString(x)));
        n.children.forEach(walk);
      };
      walk(tree);
      return [[...found].sort(), ""];
    }
    case "read_schema": {
      const r = await z.readSchema(opts);
      return [r.schema, r.token];
    }
    case "write_schema": {
      const r = await z.writeSchema(s.schema, { force: s.force, dryRun: s.dry_run, ...opts });
      return [{ orphans: r.orphans.reduce((n, o) => n + o.count, 0), warnings: r.warnings.length }, r.token];
    }
  }
  throw new Error(`unknown op ${s.op} in ${c.name}`);
}

const files = readdirSync(dir).filter((f) => f.endsWith(".json")).sort();
for (const file of files) {
  const c = JSON.parse(readFileSync(new URL(file, dir), "utf8")) as Case;
  const skip = c.skip?.remote;
  test(`conformance ${file}`, { skip }, async (t) => runCase(t, file, c));
}
