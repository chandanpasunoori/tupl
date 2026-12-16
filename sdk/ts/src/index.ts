// tupl client for TypeScript and JavaScript: Node, Bun, Deno and browsers,
// over the server's HTTP/JSON API, with no dependencies.
//
//   const z = new Client({ url: "http://localhost:8080", key: process.env.TUPL_KEY })
//   const tok = await z.grant(user("alice").as("editor").on("document", "readme"))
//   const ok = await z.using(atLeast(tok)).check(user("alice").can("edit").on("document", "readme"))
//
// A check is allowed only when the server answers RESULT_HAS_PERMISSION; any
// other answer, an unknown one included, is a denial.

export const version = "0.0.0";

/** An opaque revision token: what a write returns. */
export type Token = string;

export interface ObjectRef {
  type: string;
  id: string;
}

/** A subject: an object, every object of a type (id "*"), or a subject set (with relation). */
export interface SubjectRef {
  type: string;
  id: string;
  relation?: string;
}

export interface Relationship {
  resource: ObjectRef;
  relation: string;
  subject: SubjectRef;
  /**
   * When the relationship stops counting: an RFC 3339 time with a zone, to
   * the microsecond, such as "2026-12-31T00:00:00Z" or date.toISOString().
   * Unset, it never expires. Reads give it in UTC with no trailing zeros. A
   * string, not a Date, because a Date holds only milliseconds.
   */
  expiresAt?: string;
}

export interface CheckRequest {
  resource: ObjectRef;
  permission: string;
  subject: SubjectRef;
  /** Another system's decision for the same question; see Check.comparedWith. Unset sends none. */
  legacyAllowed?: boolean;
}

/** A check, as can(...).on(...) builds it. */
export class Check implements CheckRequest {
  readonly resource: ObjectRef;
  readonly permission: string;
  readonly subject: SubjectRef;
  // Declared only, so an unset decision isn't a field at all.
  declare readonly legacyAllowed?: boolean;

  constructor(resource: ObjectRef, permission: string, subject: SubjectRef, legacyAllowed?: boolean) {
    this.resource = resource;
    this.permission = permission;
    this.subject = subject;
    if (legacyAllowed !== undefined) this.legacyAllowed = legacyAllowed;
  }

  /**
   * The check, carrying another system's decision for the same question, such
   * as the system tupl replaces. The answer doesn't change: the server
   * compares the two, counts the outcome and logs a disagreement.
   */
  comparedWith(allowed: boolean): Check {
    return new Check(this.resource, this.permission, this.subject, allowed);
  }
}

export interface LookupRequest {
  resourceType: string;
  permission: string;
  subject: SubjectRef;
}

export interface SubjectsRequest {
  resource: ObjectRef;
  permission: string;
  subjectType: string;
}

export interface SubjectFilter {
  type: string;
  id?: string;
  /** "" matches only plain subjects; unset matches any. */
  relation?: string;
  nonWildcard?: boolean;
}

/** Selects relationships; unset fields match anything. */
export interface Filter {
  resourceType?: string;
  resourceId?: string;
  relation?: string;
  subject?: SubjectFilter;
}

/** Builds checks, relationships and lookups about a subject. */
export class Subject implements SubjectRef {
  readonly type: string;
  readonly id: string;
  readonly relation?: string;

  constructor(type: string, id: string, relation?: string) {
    this.type = type;
    this.id = id;
    if (relation !== undefined && relation !== "") this.relation = relation;
  }

  /** The subject set of the holders of relation on this object, such as team:eng#member. */
  rel(relation: string): Subject {
    return new Subject(this.type, this.id, relation);
  }

  /** Starts a check or a lookup: user("alice").can("edit").on("document", "readme"). */
  can(permission: string): Asking {
    return new Asking(this, permission);
  }

  /** Starts a relationship: user("alice").as("editor").on("document", "readme"). */
  as(relation: string): Granting {
    return new Granting(this, relation);
  }

  toString(): string {
    return subjectString(this);
  }
}

export class Asking {
  readonly #subject: Subject;
  readonly #permission: string;

  constructor(subject: Subject, permission: string) {
    this.#subject = subject;
    this.#permission = permission;
  }

  on(type: string, id: string): Check {
    return new Check({ type, id }, this.#permission, plain(this.#subject));
  }

  /** Every resource of a type the subject has the permission on. */
  all(resourceType: string): LookupRequest {
    return { resourceType, permission: this.#permission, subject: plain(this.#subject) };
  }
}

export class Granting {
  readonly #subject: Subject;
  readonly #relation: string;

  constructor(subject: Subject, relation: string) {
    this.#subject = subject;
    this.#relation = relation;
  }

  on(type: string, id: string): Grant {
    return new Grant({ type, id }, this.#relation, plain(this.#subject));
  }
}

/** A relationship, as as(...).on(...) builds it. */
export class Grant implements Relationship {
  readonly resource: ObjectRef;
  readonly relation: string;
  readonly subject: SubjectRef;
  // Declared only, so a relationship that never expires has no such field.
  declare readonly expiresAt?: string;

  constructor(resource: ObjectRef, relation: string, subject: SubjectRef, expiresAt?: string) {
    this.resource = resource;
    this.relation = relation;
    this.subject = subject;
    if (expiresAt !== undefined) this.expiresAt = expiresAt;
  }

  /**
   * The relationship, expiring at t: a Date, or an RFC 3339 time with a zone.
   * The schema must allow its subject type "with expiration".
   */
  until(t: Date | string): Grant {
    const s = t instanceof Date ? (Number.isNaN(t.getTime()) ? "" : t.toISOString()) : t;
    const e = typeof s === "string" ? expiration(s) : undefined;
    if (e === undefined) throw invalid(`until takes a Date or ${expirationRule}`);
    return new Grant(this.resource, this.relation, this.subject, e);
  }
}

export class SubjectsOf {
  readonly #type: string;

  constructor(type: string) {
    this.#type = type;
  }

  can(permission: string): { on(type: string, id: string): SubjectsRequest } {
    const subjectType = this.#type;
    return { on: (type, id) => ({ resource: { type, id }, permission, subjectType }) };
  }
}

function plain(s: SubjectRef): SubjectRef {
  return s.relation ? { type: s.type, id: s.id, relation: s.relation } : { type: s.type, id: s.id };
}

/** The subject user:id. */
export function user(id: string): Subject {
  return new Subject("user", id);
}

/** The subject type:id. */
export function object(type: string, id: string): Subject {
  return new Subject(type, id);
}

/** type:*, every subject of a type. It can be granted where the schema allows it, and can't be checked. */
export function everyone(type: string): Subject {
  return new Subject(type, "*");
}

/** Starts a subject lookup: subjects("user").can("view").on("document", "readme"). */
export function subjects(type: string): SubjectsOf {
  return new SubjectsOf(type);
}

/** A filter on a resource type, id and relation; omitted parts match anything. */
export function match(resourceType: string, resourceId?: string, relation?: string): Filter {
  const f: Filter = { resourceType };
  if (resourceId) f.resourceId = resourceId;
  if (relation) f.relation = relation;
  return f;
}

/** One part of an atomic write: an update or a condition. */
export type WriteOp =
  | { kind: "touch" | "create" | "delete"; relationships: Relationship[] }
  | { kind: "require" | "forbid" | "ensure" | "ensureNone"; filter: Filter };

/**
 * Write operations. They live on one object because delete and require
 * can't be function names here: z.write([op.create(r), op.require(f)]).
 */
export const op = {
  /** Writes relationships, leaving existing ones in place. */
  touch: (...relationships: Relationship[]): WriteOp => ({ kind: "touch", relationships }),
  /** Writes relationships and fails if any exists. */
  create: (...relationships: Relationship[]): WriteOp => ({ kind: "create", relationships }),
  /** Removes relationships; missing ones are ignored. */
  delete: (...relationships: Relationship[]): WriteOp => ({ kind: "delete", relationships }),
  /** The write fails unless f matches before it. */
  require: (filter: Filter): WriteOp => ({ kind: "require", filter }),
  /** The write fails if f matches before it. */
  forbid: (filter: Filter): WriteOp => ({ kind: "forbid", filter }),
  /** The write fails unless f matches after it, as in "the account still has an owner". */
  ensure: (filter: Filter): WriteOp => ({ kind: "ensure", filter }),
  /** The write fails if f matches after it. */
  ensureNone: (filter: Filter): WriteOp => ({ kind: "ensureNone", filter }),
};

/** How fresh a read must be. */
export type Consistency =
  | { mode: "latest" }
  | { mode: "atLeast"; token: Token }
  | { mode: "exact"; token: Token }
  | { mode: "full" };

/** A recent revision, at most the server's max staleness old. The default. */
export const latest = (): Consistency => ({ mode: "latest" });
/** At least as fresh as tok, so a read after a write sees it. */
export const atLeast = (token: Token): Consistency => ({ mode: "atLeast", token });
/** Exactly tok's revision. */
export const exact = (token: Token): Consistency => ({ mode: "exact", token });
/** The head. */
export const full = (): Consistency => ({ mode: "full" });

/** Why a check was decided. */
export interface Explanation {
  kind: string;
  allowed: boolean;
  object?: ObjectRef;
  relation?: string;
  expr?: string;
  relationship?: string;
  note?: string;
  children: Explanation[];
  more: number;
}

/** The expansion of a relation or permission. */
export interface Tree {
  kind: string;
  object?: ObjectRef;
  relation?: string;
  expr?: string;
  subjects: SubjectRef[];
  children: Tree[];
}

export interface Orphans {
  reason: string;
  filter: Filter;
  count: number;
  sample: Relationship[];
}

export interface SchemaResult {
  /** The new schema's token, or "" for a dry run. */
  token: Token;
  warnings: string[];
  orphans: Orphans[];
}

/** An error from the server, or from the call. */
export class TuplError extends Error {
  /** The server's code: invalid_argument, failed_precondition, unavailable, ... */
  readonly code: string;
  /** Which error it is when a code covers several: precondition, no_schema, orphans, ... */
  readonly reason: string;
  readonly requestId: string;

  constructor(code: string, message: string, reason = "", requestId = "") {
    super(`tupl: ${code}: ${message}${requestId ? ` (request ${requestId})` : ""}`);
    this.name = "TuplError";
    this.code = code;
    this.reason = reason;
    this.requestId = requestId;
  }
}

export interface ClientOptions {
  /** The server, such as http://localhost:8080. */
  url: string;
  /** An API key. Never ship one in a public web page: see the README. */
  key?: string;
  /** The timeout of each request, and of each page of an iterator. Default 10000. */
  timeoutMs?: number;
  /** How many results each page of read and the lookups asks for. Default: the server's maximum. */
  pageSize?: number;
  /** The fetch to use. Default: the global one. */
  fetch?: typeof fetch;
  /** The first retry's maximum wait; later ones double it, up to 2s. Default 100. */
  retryBackoffMs?: number;
}

/** Per call: a signal to cancel it, and a deadline (ms since the epoch) shorter than the timeout. */
export interface CallOptions {
  signal?: AbortSignal;
  deadline?: number;
}

type Kind = "read" | "write";

const attempts = 3;

// Errors fetch raises when no connection was made, so nothing was sent.
const neverSentCodes = new Set(["ECONNREFUSED", "ENOTFOUND", "EAI_AGAIN", "EHOSTUNREACH", "ENETUNREACH", "UND_ERR_CONNECT_TIMEOUT"]);

// The errors of requests that never left, so nothing was written.
const unsent = new WeakSet<TuplError>();

function neverSent(err: unknown): boolean {
  for (let e: unknown = err, depth = 0; e && depth < 5; depth++) {
    const code = (e as { code?: unknown }).code;
    if (typeof code === "string" && neverSentCodes.has(code)) return true;
    e = (e as { cause?: unknown }).cause;
  }
  return false;
}

interface Settings {
  url: string;
  timeoutMs: number;
  pageSize: number;
  fetch: typeof fetch;
  // Holds the key: a closure shows nothing when the client is printed.
  auth: (h: Headers) => void;
  backoffMs: number;
}

/** A connection to a tupl server. */
export class Client {
  #s: Settings;
  readonly #c: Consistency;

  constructor(opts: ClientOptions, consistency: Consistency = latest()) {
    const o = fields(opts, "the client options", ["url", "key", "timeoutMs", "pageSize", "fetch", "retryBackoffMs"], ["url"]);
    optionalString(o, "key", "the client options");
    // NaN fails every comparison, so it must fail here; Infinity is fine.
    for (const k of ["timeoutMs", "retryBackoffMs"]) {
      if (o[k] !== undefined && !(typeof o[k] === "number" && o[k] > 0)) throw invalid(`the client options: ${k} must be a positive number`);
    }
    if (o.pageSize !== undefined && !(Number.isInteger(o.pageSize) && (o.pageSize as number) >= 0)) {
      throw invalid("the client options: pageSize must be a non-negative integer");
    }
    // A bad URL is the caller's mistake, not a server that's down: it fails
    // here, and is never retried.
    let u: URL | undefined;
    try {
      u = new URL(opts.url);
    } catch {
      u = undefined;
    }
    // A path prefix is fine; a query or a fragment would end up before the
    // path, and a user or password would stand in for the key. The message
    // never shows the URL, which may hold a password.
    if (!u || (u.protocol !== "http:" && u.protocol !== "https:") || !u.host || /[?#]/.test(opts.url) || hasCredentials(opts.url)) {
      throw invalid("the URL must be http:// or https:// with a host, and no user, password, query or fragment");
    }
    // A key is visible ASCII (0x21-0x7E), all the server puts in one; the
    // message never shows the key, nor where in it the bad character was.
    if (opts.key !== undefined && /[^\x21-\x7e]/.test(opts.key)) {
      throw invalid("the key must be visible ASCII, with no space or control character; a key read from a file may end in a newline");
    }
    checkConsistency(consistency);
    const key = opts.key ?? "";
    this.#s = {
      url: opts.url.replace(/\/+$/, ""),
      timeoutMs: opts.timeoutMs ?? 10_000,
      pageSize: opts.pageSize ?? 0,
      fetch: opts.fetch ?? globalThis.fetch.bind(globalThis),
      auth: (h) => {
        if (key) h.set("Authorization", `Bearer ${key}`);
      },
      backoffMs: opts.retryBackoffMs ?? 100,
    };
    this.#c = consistency;
  }

  /** A view of the client whose reads have consistency c. */
  using(c: Consistency): Client {
    checkConsistency(c);
    const view = new Client({ url: this.#s.url }, c);
    view.#s = this.#s;
    return view;
  }

  toString(): string {
    return `tupl.Client(${this.#s.url})`;
  }

  toJSON(): object {
    return { url: this.#s.url };
  }

  [Symbol.for("nodejs.util.inspect.custom")](): string {
    return this.toString();
  }

  /** Whether the request is allowed. */
  async check(req: CheckRequest, opts?: CallOptions): Promise<boolean> {
    checkCheck(req);
    checkCallOptions(opts);
    const m = await this.#call("read", "PermissionsService/Check", this.#check(req, false), opts);
    return allowed(m.result);
  }

  /** Answers a request and says why. */
  async explain(req: CheckRequest, opts?: CallOptions): Promise<{ allowed: boolean; explanation: Explanation | undefined }> {
    checkCheck(req);
    checkCallOptions(opts);
    const m = await this.#call("read", "PermissionsService/Check", this.#check(req, true), opts);
    return { allowed: allowed(m.result), explanation: m.explanation ? explanationIn(m.explanation) : undefined };
  }

  /** Answers several requests at one revision. Fails if any fails. */
  async checkAll(reqs: CheckRequest[], opts?: CallOptions): Promise<boolean[]> {
    if (!Array.isArray(reqs)) throw invalid("checkAll takes an array of checks");
    reqs.forEach(checkCheck);
    checkCallOptions(opts);
    const items = reqs.map((r) => ({ resource: r.resource, permission: r.permission, subject: subjectOut(r.subject), ...legacyOut(r) }));
    const m = await this.#call("read", "PermissionsService/BulkCheck", { consistency: this.#consistency(), items }, opts);
    const results: Wire[] = m.results ?? [];
    if (results.length !== reqs.length) {
      throw new TuplError("internal", `the server answered ${results.length} of ${reqs.length} checks`);
    }
    return results.map((r, i) => {
      if (r.error) throw new TuplError(r.error.code ?? "unknown", `check ${i}: ${r.error.message ?? ""}`, r.error.reason ?? "");
      return allowed(r.result);
    });
  }

  /** Writes relationships, leaving existing ones in place. */
  grant(...rels: Relationship[]): Promise<Token> {
    return this.write([op.touch(...rels)]);
  }

  /** Deletes relationships; missing ones are ignored. */
  revoke(...rels: Relationship[]): Promise<Token> {
    return this.write([op.delete(...rels)]);
  }

  /** Applies updates and conditions atomically, and returns the write's token. */
  async write(ops: WriteOp[], opts?: CallOptions): Promise<Token> {
    if (!Array.isArray(ops)) throw invalid("write takes an array of ops");
    ops.forEach(checkOp);
    checkCallOptions(opts);
    const body: Wire = { updates: [], preconditions: [], postconditions: [] };
    for (const o of ops) {
      switch (o.kind) {
        case "touch":
        case "create":
        case "delete":
          for (const r of o.relationships) body.updates.push({ op: `OP_${o.kind.toUpperCase()}`, relationship: relationshipOut(r) });
          break;
        case "require":
        case "forbid":
          body.preconditions.push({ filter: filterOut(o.filter), must: o.kind === "require" ? "MUST_MATCH" : "MUST_NOT_MATCH" });
          break;
        case "ensure":
        case "ensureNone":
          body.postconditions.push({ filter: filterOut(o.filter), must: o.kind === "ensure" ? "MUST_MATCH" : "MUST_NOT_MATCH" });
          break;
      }
    }
    const m = await this.#call("write", "RelationshipsService/WriteRelationships", body, opts);
    return m.writtenAt ?? "";
  }

  /** The relationships that match f, in key order. */
  read(f: Filter, opts?: CallOptions): AsyncGenerator<Relationship> {
    checkFilter(f);
    checkCallOptions(opts);
    return this.#pages("RelationshipsService/ReadRelationships", { filter: filterOut(f) }, opts, (m) =>
      (m.relationships ?? []).map(relationshipIn),
    );
  }

  /** The ids of the resources the request's subject has the permission on, in id order. */
  lookup(req: LookupRequest, opts?: CallOptions): AsyncGenerator<string> {
    checkSubject(fields(req, "a lookup", ["resourceType", "permission", "subject"], ["resourceType", "permission"]).subject, "a lookup's subject");
    checkCallOptions(opts);
    const body = { resourceType: req.resourceType, permission: req.permission, subject: subjectOut(req.subject) };
    return this.#pages("PermissionsService/LookupResources", body, opts, (m) => m.resourceIds ?? []);
  }

  /**
   * The subjects of the request's type that have the permission on its
   * resource, in id order. A last subject with id "*" means every other
   * subject of the type has it too.
   */
  lookupSubjects(req: SubjectsRequest, opts?: CallOptions): AsyncGenerator<SubjectRef> {
    checkObject(fields(req, "a subject lookup", ["resource", "permission", "subjectType"], ["permission", "subjectType"]).resource, "a subject lookup's resource");
    checkCallOptions(opts);
    const body = { resource: req.resource, permission: req.permission, subjectType: req.subjectType };
    return this.#pages("PermissionsService/LookupSubjects", body, opts, (m) => {
      const out: SubjectRef[] = (m.subjectIds ?? []).map((id: string) => ({ type: req.subjectType, id }));
      if (!m.nextCursor && m.everyoneElse) out.push({ type: req.subjectType, id: "*" });
      return out;
    });
  }

  /** The tree of a relation or permission on an object. */
  async expand(type: string, id: string, relation: string, opts?: CallOptions): Promise<Tree> {
    if (typeof type !== "string" || typeof id !== "string" || typeof relation !== "string") throw invalid("expand takes a type, an id and a relation");
    checkCallOptions(opts);
    const m = await this.#call("read", "PermissionsService/Expand", { consistency: this.#consistency(), resource: { type, id }, relation }, opts);
    return treeIn(m.tree ?? {});
  }

  /** The schema's text, and the token it was read at. */
  async readSchema(opts?: CallOptions): Promise<{ schema: string; token: Token }> {
    checkCallOptions(opts);
    const m = await this.#call("read", "SchemaService/ReadSchema", { consistency: this.#consistency() }, opts);
    return { schema: m.schema ?? "", token: m.readAt ?? "" };
  }

  /** Stores a new schema. It fails if the change orphans stored relationships, unless force. */
  async writeSchema(schema: string, o: { force?: boolean; dryRun?: boolean } & CallOptions = {}): Promise<SchemaResult> {
    if (typeof schema !== "string") throw invalid("writeSchema takes the schema's text");
    checkCallOptions(o, ["force", "dryRun"]);
    const m = await this.#call("write", "SchemaService/WriteSchema", { schema, force: !!o.force, dryRun: !!o.dryRun }, o);
    return {
      token: m.writtenAt ?? "",
      warnings: m.warnings ?? [],
      orphans: (m.orphans ?? []).map((g: Wire) => ({
        reason: g.reason ?? "",
        filter: filterIn(g.filter ?? {}),
        count: g.count ?? 0,
        sample: (g.sample ?? []).map(relationshipIn),
      })),
    };
  }

  #consistency(): Wire {
    switch (this.#c.mode) {
      case "atLeast":
        return { atLeastAsFresh: this.#c.token };
      case "exact":
        return { atExactSnapshot: this.#c.token };
      case "full":
        return { fullyConsistent: true };
    }
    return { minimizeLatency: true };
  }

  #check(req: CheckRequest, explain: boolean): Wire {
    return { consistency: this.#consistency(), resource: req.resource, permission: req.permission, subject: subjectOut(req.subject), explain, ...legacyOut(req) };
  }

  async *#pages<T>(path: string, body: Wire, opts: CallOptions | undefined, items: (m: Wire) => T[]): AsyncGenerator<T> {
    let cursor = "";
    for (;;) {
      const page: Wire = { ...body, consistency: this.#consistency(), limit: this.#s.pageSize, cursor };
      const m = await this.#call("read", path, page, opts);
      yield* items(m);
      const next = m.nextCursor ?? "";
      if (!next) return;
      // A server that answers with the cursor it was sent would make this
      // page forever. Ours always moves it: it encodes the last key.
      if (next === cursor) throw new TuplError("internal", "the server answered with the cursor it was sent, so the read would never end");
      cursor = next;
    }
  }

  // #call sends one request under the timeout. Reads are retried on
  // unavailable and aborted. Writes are retried only when nothing was
  // written: an aborted answer, or a connection never made. An unavailable
  // after a write was sent is an unknown outcome, and a retry could undo a
  // revoke made in between.
  async #call(kind: Kind, path: string, body: unknown, opts: CallOptions = {}): Promise<Wire> {
    // The deadline on the monotonic clock, converted once, so a step of the
    // wall clock can't stretch or cut the call.
    const now = performance.now();
    const deadline = Math.min(now + this.#s.timeoutMs, opts.deadline === undefined ? Infinity : now + (opts.deadline - Date.now()));
    for (let attempt = 1; ; attempt++) {
      let err: TuplError;
      try {
        return await this.#send(path, body, deadline, opts.signal);
      } catch (e) {
        // Anything but a TuplError is a bug, and surfaces as itself.
        if (!(e instanceof TuplError)) throw e;
        err = e;
      }
      const sent = !unsent.has(err);
      // A read can always be sent again. A write only when nothing was
      // written: the server aborted it because the schema changed, or no
      // connection was made. Any other aborted says nothing about that.
      const retry =
        err.code === "aborted"
          ? kind === "read" || err.reason === "schema_changed"
          : err.code === "unavailable" && (kind === "read" || !sent);
      if (attempt === attempts || !retry) throw err;
      // Full jitter: a random wait up to base * 2^(attempt-1), capped at 2s.
      // The deadline ends the wait.
      const wait = Math.random() * Math.min(this.#s.backoffMs * 2 ** (attempt - 1), 2000);
      if (performance.now() + wait >= deadline) throw err;
      await sleep(wait, opts.signal);
    }
  }

  async #send(path: string, body: unknown, deadline: number, signal?: AbortSignal): Promise<Wire> {
    const left = deadline - performance.now();
    if (left <= 0) throw new TuplError("deadline_exceeded", "the call's deadline passed");
    if (signal?.aborted) throw new TuplError("canceled", "the call was canceled");
    const ms = Math.ceil(left);
    // A timer holds at most 2^31-1 ms (about 24.8 days); a longer one fires at once.
    const timeout = AbortSignal.timeout(Math.min(ms, 2 ** 31 - 1));
    const headers = new Headers({
      "Content-Type": "application/json",
      "Connect-Protocol-Version": "1",
      "User-Agent": `tupl-js/${version}`,
    });
    // Connect allows 10 digits; past that, as connect-go does, the header is left off.
    if (ms <= 9_999_999_999) headers.set("Connect-Timeout-Ms", String(ms));
    this.#s.auth(headers);
    let resp: Response;
    try {
      resp = await this.#s.fetch(`${this.#s.url}/tupl.v1.${path}`, {
        method: "POST",
        headers,
        body: JSON.stringify(body),
        signal: signal ? AbortSignal.any([signal, timeout]) : timeout,
      });
    } catch (e) {
      if (timeout.aborted) throw new TuplError("deadline_exceeded", "the call's deadline passed");
      if (signal?.aborted) throw new TuplError("canceled", "the call was canceled");
      // fetch failed: the network. Remember whether a connection was ever
      // made, for the retry rule.
      const err = new TuplError("unavailable", e instanceof Error ? e.message : String(e));
      if (neverSent(e)) unsent.add(err);
      throw err;
    }
    const requestId = resp.headers.get("Tupl-Request-Id") ?? "";
    let text: string;
    try {
      text = await resp.text();
    } catch {
      if (timeout.aborted) throw new TuplError("deadline_exceeded", "the call's deadline passed");
      throw new TuplError("unavailable", "the reply was cut off", "", requestId);
    }
    const json = (resp.headers.get("Content-Type") ?? "").toLowerCase().startsWith("application/json");
    let m: Wire;
    try {
      m = json ? JSON.parse(text) : undefined;
    } catch {
      m = undefined;
    }
    if (!resp.ok) {
      // A Connect error is a JSON object in a reply labelled JSON. Anything
      // else, such as a proxy's page, gets Connect's code for the status,
      // and its headers count for nothing.
      if (m === null || typeof m !== "object") {
        throw new TuplError(codeOfStatus(resp.status), `HTTP ${resp.status}`, "", requestId);
      }
      const code = typeof m.code === "string" && codes.has(m.code) ? m.code : "unknown";
      throw new TuplError(code, typeof m.message === "string" ? m.message : `HTTP ${resp.status}`, resp.headers.get("Tupl-Error-Reason") ?? "", requestId);
    }
    if (!json) throw new TuplError("unknown", `the server sent HTTP ${resp.status} with Content-Type ${resp.headers.get("Content-Type") ?? "none"}`, "", requestId);
    if (m === null || typeof m !== "object") throw new TuplError("internal", "the server's reply isn't a JSON object", "", requestId);
    return m;
  }
}

// Wire is a message as the server's JSON has it, read field by field.
type Wire = any;

// Inputs are checked at run time, before anything is sent: a caller without
// types can pass anything, and an ignored field could turn a guard off, as
// resource_id for resourceId would widen a condition to every resource.

/** Whether the URL has a user or a password: an @ between :// and the path. */
function hasCredentials(url: string): boolean {
  const i = url.indexOf("://");
  const rest = i < 0 ? "" : url.slice(i + 3);
  const slash = rest.indexOf("/");
  return (slash < 0 ? rest : rest.slice(0, slash)).includes("@");
}

function invalid(msg: string): TuplError {
  return new TuplError("invalid_argument", msg, "invalid");
}

function fields(v: unknown, what: string, allowed: readonly string[], strings: readonly string[] = []): Wire {
  if (v === null || typeof v !== "object" || Array.isArray(v)) throw invalid(`${what} must be an object`);
  for (const k of Object.keys(v)) {
    if (!allowed.includes(k)) throw invalid(`${what} has no field ${k}; its fields are ${allowed.join(", ")}`);
  }
  for (const k of strings) {
    if (typeof (v as Wire)[k] !== "string") throw invalid(`${what}: ${k} must be a string`);
  }
  return v;
}

function optionalString(v: Wire, k: string, what: string): void {
  if (v[k] !== undefined && typeof v[k] !== "string") throw invalid(`${what}: ${k} must be a string`);
}

function checkObject(o: unknown, what: string): void {
  fields(o, what, ["type", "id"], ["type", "id"]);
}

function checkSubject(s: unknown, what: string): void {
  optionalString(fields(s, what, ["type", "id", "relation"], ["type", "id"]), "relation", what);
}

function checkRelationship(r: unknown): void {
  const v = fields(r, "a relationship", ["resource", "relation", "subject", "expiresAt"], ["relation"]);
  checkObject(v.resource, "a relationship's resource");
  checkSubject(v.subject, "a relationship's subject");
  if (v.expiresAt !== undefined && (typeof v.expiresAt !== "string" || expiration(v.expiresAt) === undefined)) {
    throw invalid(`a relationship: expiresAt must be ${expirationRule}; for a Date, use date.toISOString() or .until(date)`);
  }
}

const expirationRule = "an RFC 3339 time with a zone, such as 2026-12-31T00:00:00Z, after 1970 and before the year 10000, to the microsecond";

// The last second RFC 3339 can write: 9999-12-31T23:59:59Z.
const lastSecond = 253402300799;

/**
 * expiration reads an RFC 3339 time and returns it as the server keeps it, in
 * UTC with no trailing zeros in the fraction: 2026-12-31T00:00:00.5Z. It
 * returns undefined for anything else, a time at or before the epoch, past
 * the year 9999, or finer than a microsecond.
 */
function expiration(s: string): string | undefined {
  const m = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(?:\.(\d{1,9}))?(?:Z|([+-])(\d{2}):(\d{2}))$/.exec(s);
  if (!m) return undefined;
  const [y, mo, d, h, mi, sec] = m.slice(1, 7).map(Number) as [number, number, number, number, number, number];
  const frac = (m[7] ?? "").padEnd(9, "0");
  // The server keeps microseconds: a nanosecond part would be lost.
  if (frac.slice(6) !== "000") return undefined;
  const oh = Number(m[9] ?? 0);
  const om = Number(m[10] ?? 0);
  if (mo < 1 || mo > 12 || h > 23 || mi > 59 || sec > 59 || oh > 23 || om > 59) return undefined;
  const day = new Date(0);
  day.setUTCFullYear(y, mo - 1, d);
  if (day.getUTCFullYear() !== y || day.getUTCMonth() !== mo - 1 || day.getUTCDate() !== d) return undefined;
  const offset = (m[8] === "-" ? -1 : 1) * (oh * 3600 + om * 60);
  const seconds = day.getTime() / 1000 + h * 3600 + mi * 60 + sec - offset;
  const micros = Number(frac.slice(0, 6));
  if (seconds < 0 || (seconds === 0 && micros === 0) || seconds > lastSecond) return undefined;
  const fraction = frac.slice(0, 6).replace(/0+$/, "");
  return new Date(seconds * 1000).toISOString().slice(0, 19) + (fraction ? `.${fraction}` : "") + "Z";
}

function checkFilter(f: unknown): void {
  const v = fields(f, "a filter", ["resourceType", "resourceId", "relation", "subject"]);
  for (const k of ["resourceType", "resourceId", "relation"]) optionalString(v, k, "a filter");
  if (v.subject !== undefined) {
    const sub = fields(v.subject, "a filter's subject", ["type", "id", "relation", "nonWildcard"], ["type"]);
    optionalString(sub, "id", "a filter's subject");
    optionalString(sub, "relation", "a filter's subject");
    if (sub.nonWildcard !== undefined && typeof sub.nonWildcard !== "boolean") throw invalid("a filter's subject: nonWildcard must be a boolean");
  }
}

function checkCheck(r: unknown): void {
  const v = fields(r, "a check", ["resource", "permission", "subject", "legacyAllowed"], ["permission"]);
  if (v.legacyAllowed !== undefined && typeof v.legacyAllowed !== "boolean") throw invalid("a check: legacyAllowed must be a boolean");
  checkObject(v.resource, "a check's resource");
  checkSubject(v.subject, "a check's subject");
}

const updateKinds = ["touch", "create", "delete"];
const conditionKinds = ["require", "forbid", "ensure", "ensureNone"];

function checkOp(o: unknown): void {
  const kind = fields(o, "a write op", ["kind", "relationships", "filter"]).kind;
  if (updateKinds.includes(kind)) {
    const v = fields(o, `a ${kind} op`, ["kind", "relationships"]);
    if (!Array.isArray(v.relationships)) throw invalid(`a ${kind} op needs relationships`);
    v.relationships.forEach(checkRelationship);
  } else if (conditionKinds.includes(kind)) {
    checkFilter(fields(o, `a ${kind} op`, ["kind", "filter"]).filter);
  } else {
    throw invalid(`unknown write op ${JSON.stringify(kind)}; use op.touch, op.create, op.delete, op.require, op.forbid, op.ensure or op.ensureNone`);
  }
}

function checkConsistency(c: unknown): void {
  const mode = fields(c, "a consistency", ["mode", "token"]).mode;
  if (mode === "atLeast" || mode === "exact") {
    fields(c, "a consistency", ["mode", "token"], ["token"]);
  } else if (mode === "latest" || mode === "full") {
    fields(c, "a consistency", ["mode"]);
  } else {
    throw invalid(`unknown consistency mode ${JSON.stringify(mode)}; use latest(), atLeast(tok), exact(tok) or full()`);
  }
}

function checkCallOptions(o: unknown, extra: readonly string[] = []): void {
  if (o === undefined) return;
  const v = fields(o, "the call options", ["signal", "deadline", ...extra]);
  if (v.deadline !== undefined && (typeof v.deadline !== "number" || Number.isNaN(v.deadline))) {
    throw invalid("the call options: deadline must be a number (ms since the epoch)");
  }
}

/** The deny-unless-explicit rule: only RESULT_HAS_PERMISSION allows. */
function allowed(result: unknown): boolean {
  return result === "RESULT_HAS_PERMISSION";
}

const codes = new Set([
  "canceled", "unknown", "invalid_argument", "deadline_exceeded", "not_found", "already_exists", "permission_denied",
  "resource_exhausted", "failed_precondition", "aborted", "out_of_range", "unimplemented", "internal", "unavailable",
  "data_loss", "unauthenticated",
]);

// codeOfStatus is Connect's code for an HTTP status without a Connect error.
function codeOfStatus(status: number): string {
  switch (status) {
    case 400:
      return "internal";
    case 401:
      return "unauthenticated";
    case 403:
      return "permission_denied";
    case 404:
      return "unimplemented";
    case 429:
    case 502:
    case 503:
    case 504:
      return "unavailable";
  }
  return "unknown";
}

function sleep(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve) => {
    const t = setTimeout(resolve, ms);
    signal?.addEventListener("abort", () => {
      clearTimeout(t);
      resolve();
    }, { once: true });
  });
}

function subjectOut(s: SubjectRef): Wire {
  return s.relation ? { type: s.type, id: s.id, relation: s.relation } : { type: s.type, id: s.id };
}

// legacyOut is a check's other decision on the wire: true and false are both
// decisions, so the field is there only when it was set.
function legacyOut(r: CheckRequest): Wire {
  return r.legacyAllowed === undefined ? {} : { legacyAllowed: r.legacyAllowed };
}

// relationshipOut sends expiresAt only when it is set, in the server's form.
function relationshipOut(r: Relationship): Wire {
  const out: Wire = { resource: r.resource, relation: r.relation, subject: subjectOut(r.subject) };
  if (r.expiresAt !== undefined) out.expiresAt = expiration(r.expiresAt);
  return out;
}

function relationshipIn(r: Wire): Relationship {
  const s = r.subject ?? {};
  const subject: SubjectRef = { type: s.type ?? "", id: s.id ?? "" };
  if (s.relation) subject.relation = s.relation;
  const out: Relationship = { resource: { type: r.resource?.type ?? "", id: r.resource?.id ?? "" }, relation: r.relation ?? "", subject };
  // Null is no expiration, as in proto3 JSON. Anything else must be a time,
  // and is never read as no expiration.
  if (r.expiresAt != null) {
    const e = typeof r.expiresAt === "string" ? expiration(r.expiresAt) : undefined;
    if (e === undefined) throw new TuplError("internal", `the server sent an expiresAt that isn't ${expirationRule}: ${JSON.stringify(r.expiresAt)}`);
    out.expiresAt = e;
  }
  return out;
}

function filterOut(f: Filter): Wire {
  const out: Wire = {};
  if (f.resourceType) out.resourceType = f.resourceType;
  if (f.resourceId) out.resourceId = f.resourceId;
  if (f.relation) out.relation = f.relation;
  if (f.subject) {
    out.subject = { type: f.subject.type };
    if (f.subject.id) out.subject.id = f.subject.id;
    // An empty relation is meaningful: plain subjects only.
    if (f.subject.relation !== undefined) out.subject.relation = f.subject.relation;
    if (f.subject.nonWildcard) out.subject.nonWildcard = true;
  }
  return out;
}

function filterIn(f: Wire): Filter {
  const out: Filter = {};
  if (f.resourceType) out.resourceType = f.resourceType;
  if (f.resourceId) out.resourceId = f.resourceId;
  if (f.relation) out.relation = f.relation;
  if (f.subject) {
    out.subject = { type: f.subject.type ?? "" };
    if (f.subject.id) out.subject.id = f.subject.id;
    if (f.subject.relation !== undefined) out.subject.relation = f.subject.relation;
    if (f.subject.nonWildcard) out.subject.nonWildcard = true;
  }
  return out;
}

function explanationIn(e: Wire): Explanation {
  return {
    kind: e.kind ?? "",
    allowed: !!e.allowed,
    object: e.object,
    relation: e.relation,
    expr: e.expr,
    relationship: e.relationship,
    note: e.note,
    children: (e.children ?? []).map(explanationIn),
    more: e.more ?? 0,
  };
}

function treeIn(t: Wire): Tree {
  return {
    kind: t.kind ?? "",
    object: t.object,
    relation: t.relation,
    expr: t.expr,
    subjects: (t.subjects ?? []).map((s: Wire) => relationshipIn({ subject: s }).subject),
    children: (t.children ?? []).map(treeIn),
  };
}

/** The string form of a subject: user:alice, user:*, team:eng#member. */
export function subjectString(s: SubjectRef): string {
  return `${s.type}:${s.id}${s.relation ? `#${s.relation}` : ""}`;
}

/**
 * The string form of a relationship: document:readme#owner@user:alice, and
 * document:readme#viewer@user:alice[expiration:2026-12-31T00:00:00Z] for one
 * that expires.
 */
export function relationshipString(r: Relationship): string {
  const key = `${r.resource.type}:${r.resource.id}#${r.relation}@${subjectString(r.subject)}`;
  return r.expiresAt === undefined ? key : `${key}[expiration:${expiration(r.expiresAt) ?? r.expiresAt}]`;
}
