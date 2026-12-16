// The playground: a schema, relationships and assertions in editors, and
// checks, expansions and lookups against them, all run by the engine in
// this page.
import { $, clear, h } from "./dom.js";
import { Editor, type Completer, type Completion, type Mark } from "./editor.js";
import { loadEngine, type Assertion, type Engine, type Loaded, type Problem, type Sample, type Type } from "./engine.js";
import * as hl from "./highlight.js";
import { decode, encode, isShared, type State } from "./share.js";
import { tabs } from "./site.js";
import { tree } from "./tree.js";

const importCap = 2 << 20; // bytes of YAML
// The engine a page loads first leaves CEL out; this one has it, at three
// times the size, and loads only when a schema's caveat needs it.
const celEngine = "tupl-cel.wasm";
const fromSample = (s: Sample): State => ({ ...s, now: s.now ?? "", context: s.context ?? "" });
const say = (text: string, cls = "") => clear($("[data-status]"), cls ? h("span", { class: cls }, text) : text);

async function main(): Promise<void> {
  let z: Engine;
  try {
    z = await loadEngine("tupl.wasm");
  } catch (e) {
    say(`The engine didn't start: ${(e as Error).message}`, "bad");
    return;
  }
  new Playground(z).start();
}

interface Row { line: number; resource: string; relation: string; subject: string }

class Playground {
  private loaded: Loaded = { schema: [], relationships: [], types: [], objects: [], subjects: [], count: 0 };
  private schema: Editor;
  private rels: Editor;
  private asserts: Editor;
  private pending = 0;
  private question = "check";
  private lastVerdict = "";
  private ownHash = "";
  private checkForm = $<HTMLFormElement>("[data-check-form]");
  private expandForm = $<HTMLFormElement>("[data-expand-form]");
  private lookupForm = $<HTMLFormElement>("[data-lookup-form]");
  private subjectsForm = $<HTMLFormElement>("[data-subjects-form]");
  // The moment checks judge expirations at, shared with a link; empty for
  // the time of each check.
  private nowInput = $<HTMLInputElement>("[data-now]");
  // Caveats' parameters for checks and lookups, shared with a link.
  private contextInput = $<HTMLInputElement>("[data-context]");
  // The engine with CEL: not asked for, loading, in use, or failed to start
  // (then a caveat's schema shows the problem it has without it).
  private cel: "none" | "loading" | "ready" | "failed" = "none";

  constructor(private z: Engine) {
    const changed = () => this.changed();
    this.schema = new Editor($('[data-editor="schema"]'), hl.schema, changed);
    this.rels = new Editor($('[data-editor="relationships"]'), hl.relationships, changed, this.completer(false));
    this.asserts = new Editor($('[data-editor="assertions"]'), hl.assertions, changed, this.completer(true));
    this.nowInput.addEventListener("input", changed);
    this.contextInput.addEventListener("input", changed);
  }

  // withCEL swaps in the engine with CEL, once, and runs everything again
  // on it: the editors hold the state, and each run loads it afresh.
  private withCEL(): void {
    this.cel = "loading";
    loadEngine(celEngine).then(
      (z) => {
        this.z = z;
        this.cel = "ready";
        this.run();
      },
      (e: Error) => {
        this.cel = "failed";
        this.run();
        say(`The schema has a caveat, and the engine with CEL didn’t start: ${e.message}`, "bad");
      },
    );
  }

  start(): void {
    const samples = this.z.samples();
    const select = $<HTMLSelectElement>("[data-sample]");
    clear(select, samples.map((s) => h("option", { value: s.name }, s.title)));
    select.addEventListener("change", () => {
      const s = samples.find((x) => x.name === select.value);
      if (!s) return;
      this.set(fromSample(s));
      this.forgetHash();
    });

    for (const f of [this.checkForm, this.expandForm, this.lookupForm, this.subjectsForm]) {
      f.addEventListener("submit", (e) => e.preventDefault());
      f.addEventListener("input", () => {
        this.permissionLists();
        this.ask();
      });
    }
    tabs($(".pane-query [role=tablist]"), (t) => {
      this.question = t.dataset.q ?? "check";
      this.ask();
    });
    tabs($(".pane-rels [role=tablist]"), (t) => {
      if (t.dataset.relsView === "table") this.table();
    });
    this.tableControls();
    this.toolbar();

    window.addEventListener("hashchange", () => {
      if (location.hash !== this.ownHash && isShared(location.hash)) void this.open(location.hash);
    });
    if (isShared(location.hash)) void this.open(location.hash);
    else this.set(fromSample(samples[0]));
  }

  private async open(hash: string): Promise<void> {
    try {
      this.set(await decode(hash));
      this.ownHash = hash;
      $<HTMLSelectElement>("[data-sample]").value = "";
    } catch (e) {
      this.set(fromSample(this.z.samples()[0]));
      this.note(`This link’s playground didn’t open: ${(e as Error).message}. The first sample is loaded instead.`);
    }
  }

  private set(s: State): void {
    this.schema.value = s.schema;
    this.rels.value = s.relationships;
    this.asserts.value = s.assertions;
    this.nowInput.value = s.now;
    this.contextInput.value = s.context;
    const f = this.checkForm.elements;
    (f.namedItem("resource") as HTMLInputElement).value = s.resource;
    (f.namedItem("permission") as HTMLInputElement).value = s.permission;
    (f.namedItem("subject") as HTMLInputElement).value = s.subject;
    const [type] = s.resource.split(":");
    (this.expandForm.elements.namedItem("object") as HTMLInputElement).value = s.resource;
    (this.expandForm.elements.namedItem("relation") as HTMLInputElement).value = s.permission;
    (this.lookupForm.elements.namedItem("type") as HTMLInputElement).value = type;
    (this.lookupForm.elements.namedItem("permission") as HTMLInputElement).value = s.permission;
    (this.lookupForm.elements.namedItem("subject") as HTMLInputElement).value = s.subject;
    (this.subjectsForm.elements.namedItem("resource") as HTMLInputElement).value = s.resource;
    (this.subjectsForm.elements.namedItem("permission") as HTMLInputElement).value = s.permission;
    (this.subjectsForm.elements.namedItem("type") as HTMLInputElement).value = s.subject.split(":")[0];
    this.run();
  }

  private state(): State {
    const f = this.checkForm.elements;
    return {
      schema: this.schema.value,
      relationships: this.rels.value,
      assertions: this.asserts.value,
      resource: (f.namedItem("resource") as HTMLInputElement).value,
      permission: (f.namedItem("permission") as HTMLInputElement).value,
      subject: (f.namedItem("subject") as HTMLInputElement).value,
      now: this.nowInput.value.trim(),
      context: this.contextInput.value.trim(),
    };
  }

  private changed(): void {
    this.forgetHash();
    clearTimeout(this.pending);
    this.pending = window.setTimeout(() => this.run(), 120);
  }

  // An edit makes a share link in the address bar stale.
  private forgetHash(): void {
    if (location.hash) history.replaceState(null, "", location.pathname + location.search);
    this.ownHash = "";
  }

  private run(): void {
    const nowError = this.z.setNow(this.nowInput.value).error ?? "";
    this.nowInput.setCustomValidity(nowError);
    this.nowInput.setAttribute("aria-invalid", nowError ? "true" : "false");
    this.nowInput.title = nowError || "Checks judge expirations at this RFC 3339 time. Empty: the time of each check.";
    const contextError = this.z.setContext(this.contextInput.value).error ?? "";
    this.contextInput.setCustomValidity(contextError);
    this.contextInput.setAttribute("aria-invalid", contextError ? "true" : "false");
    this.contextInput.title = contextError || "Caveats’ parameters, as a JSON object. Empty: none.";
    const l = (this.loaded = this.z.load(this.schema.value, this.rels.value));
    if (l.schema.some((p) => p.code === "needs-cel") && this.cel !== "failed") {
      if (this.cel === "none") this.withCEL();
      say("The schema has a caveat: loading the engine with CEL…");
      return;
    }
    const kind = (p: Problem): Mark["kind"] => (p.warning ? "warning" : "error");
    this.schema.setMarks(l.schema.map((p) => ({ line: p.line, kind: kind(p), msg: p.msg })));
    this.problems("schema", l.schema.map((p) => ({ ...p, kind: kind(p) })), this.schema);
    this.rels.setMarks(l.relationships.map((p) => ({ line: p.line, kind: "error", msg: p.msg })));
    this.problems("relationships", l.relationships.map((p) => ({ ...p, kind: "error" as const })), this.rels);

    const errors = l.schema.filter((p) => !p.warning).length;
    this.meta("schema", errors ? `${errors} ${errors === 1 ? "error" : "errors"}` : `${l.types.length} definitions`, errors ? "bad" : "");
    const refused = l.relationships.length;
    this.meta("relationships", `${l.count} loaded${refused ? `, ${refused} refused` : ""}`, refused ? "bad" : "");

    const as = this.z.assertions(this.asserts.value);
    this.asserts.setMarks(as.map((a) => ({ line: a.line, kind: a.error ? "error" : a.pass ? "pass" : "fail", msg: assertionMessage(a) })));
    const failing = as.filter((a) => !a.pass);
    this.problems("assertions", failing.map((a) => ({ line: a.line, col: 1, msg: assertionMessage(a), kind: a.error ? "error" : "fail" })), this.asserts);
    const passed = as.length - failing.length;
    this.meta("assertions", as.length ? `${passed} of ${as.length} pass` : "none yet", failing.length ? "bad" : as.length ? "good" : "");

    if (nowError) say(`${nowError}; checks judge expirations at the time of each check meanwhile.`, "bad");
    else if (contextError) say(`${contextError}; checks and lookups go without one meanwhile.`, "bad");
    else if (errors) say(`The schema has ${errors === 1 ? "an error" : `${errors} errors`}: checks wait for a schema that loads.`, "bad");
    else if (failing.length) say(`${failing.length} of ${as.length} assertions fail.`, "bad");
    else if (refused) say(`${refused} ${refused === 1 ? "relationship was" : "relationships were"} refused.`, "bad");
    else say(`The schema loads, with ${l.count} relationships${as.length ? `, and every assertion passes` : ""}.`, "good");

    this.lists();
    this.ask();
    if (!$("#rels-table").hidden) this.table();
  }

  private meta(name: string, text: string, cls: string): void {
    clear($(`[data-meta="${name}"]`), cls ? h("span", { class: cls }, text) : text);
  }

  private problems(name: string, list: { line: number; col: number; msg: string; kind: string }[], ed: Editor): void {
    const ul = $(`[data-problems="${name}"]`);
    clear(ul, list.map((p) => {
      const b = h("button", { type: "button" }, h("span", { class: "where" }, `line ${p.line}`), h("span", { class: "what" }, p.msg));
      b.addEventListener("click", () => ed.goTo(p.line, p.col));
      return h("li", { class: p.kind }, b);
    }));
  }

  private type(name: string): Type | undefined {
    return this.loaded.types.find((t) => t.name === name);
  }

  private lists(): void {
    const fill = (id: string, values: string[]) => clear($(`#${id}`), [...new Set(values)].map((v) => h("option", { value: v })));
    const types = this.loaded.types;
    fill("dl-objects", this.loaded.objects);
    fill("dl-subjects", this.loaded.subjects.filter((s) => !s.endsWith(":*")));
    fill("dl-types", types.map((t) => t.name));
    fill("dl-relations", types.flatMap((t) => t.relations));
    this.permissionLists();
  }

  private permissionLists(): void {
    const of = (v: string) => {
      const t = this.type(v.split(":")[0].trim());
      return t ? [...t.permissions, ...t.relations] : [];
    };
    const value = (f: HTMLFormElement, n: string) => (f.elements.namedItem(n) as HTMLInputElement).value;
    const fill = (id: string, values: string[]) => clear($(`#${id}`), values.map((v) => h("option", { value: v })));
    fill("dl-permissions", of(value(this.checkForm, "resource")));
    fill("dl-expand", of(value(this.expandForm, "object")));
    fill("dl-lookup-permissions", of(value(this.lookupForm, "type")));
    fill("dl-subject-permissions", of(value(this.subjectsForm, "resource")));
  }

  private ask(): void {
    const v = (f: HTMLFormElement, n: string) => (f.elements.namedItem(n) as HTMLInputElement).value;
    if (this.question === "check") {
      const res = v(this.checkForm, "resource"), perm = v(this.checkForm, "permission"), sub = v(this.checkForm, "subject");
      const c = this.z.check(res, perm, sub);
      const verdict = $("[data-verdict]");
      const text = $("[data-explain-text]");
      if (c.error) {
        verdict.className = "verdict error";
        clear(verdict, c.error);
        clear($("[data-explain]"));
        clear(text);
        $(".as-text").hidden = true;
        this.lastVerdict = "";
        return;
      }
      const now = `${c.result}|${res}|${perm}|${sub}`;
      const [s, p, r] = [sub.trim(), perm.trim(), res.trim()];
      const [cls, word, detail] = c.result === "allowed" ? ["yes", "Allowed", `${s} has ${p} on ${r}`]
        : c.result === "conditional"
          ? ["maybe", "Conditional", `${s} has ${p} on ${r} only if a caveat holds${c.missing?.length ? `; the context lacks ${c.missing.join(", ")}` : ""}`]
          : ["no", "Denied", `${s} doesn’t have ${p} on ${r}`];
      verdict.className = `verdict ${cls}`;
      clear(verdict, h("span", { class: "stamp-word" }, word), h("span", { class: "detail" }, detail));
      if (now !== this.lastVerdict && this.lastVerdict.split("|")[0] !== c.result) {
        void verdict.offsetWidth;
        verdict.classList.add("press");
      }
      this.lastVerdict = now;
      clear($("[data-explain]"), c.explanation ? tree(c.explanation, true) : null);
      clear(text, c.text ?? "");
      $(".as-text").hidden = !c.text;
    } else if (this.question === "expand") {
      const e = this.z.expand(v(this.expandForm, "object"), v(this.expandForm, "relation"));
      clear($("[data-expand]"), e.error ? h("p", { class: "verdict error" }, e.error) : e.tree ? tree(e.tree, false) : null);
    } else {
      found($("[data-lookup]"), this.z.lookup(v(this.lookupForm, "type"), v(this.lookupForm, "permission"), v(this.lookupForm, "subject")),
        (id) => `${v(this.lookupForm, "type").trim()}:${id}`);
      found($("[data-subjects]"), this.z.lookupSubjects(v(this.subjectsForm, "resource"), v(this.subjectsForm, "permission"), v(this.subjectsForm, "type")),
        (s) => (s.endsWith(":*") ? `${s} (every one)` : s));
    }
  }

  // completer suggests the next part of a relationship: a type, an id, a
  // relation. Assertion lines start with allowed, denied or conditional.
  private completer(assertion: boolean): Completer {
    return (line, col) => {
      let start = line.length - line.trimStart().length;
      const before = line.slice(0, col);
      if (assertion) {
        const m = /^(\s*)(\S*)(\s+)?/.exec(before)!;
        if (!m[3]) {
          const items: Completion[] = ["allowed ", "denied ", "conditional "].map((w) => ({ label: w.trim(), insert: w }));
          return { from: m[1].length, items: items.filter((i) => i.insert.startsWith(m[2])) };
        }
        start = m[0].length;
      }
      const rel = before.slice(start);
      const out = (from: number, items: Completion[]) => {
        const typed = before.slice(start + from);
        return { from: start + from, items: items.filter((i) => i.insert.startsWith(typed)) };
      };
      const ids = (type: string, extra: string[] = []) => {
        const seen = this.loaded.objects.filter((o) => o.startsWith(`${type}:`)).map((o) => o.slice(type.length + 1));
        return [...seen, ...extra];
      };
      const types = this.loaded.types;
      const at = rel.indexOf("@");
      if (at < 0) {
        const hash = rel.indexOf("#");
        const colon = rel.indexOf(":");
        if (colon < 0) return out(0, types.map((t) => ({ label: t.name, insert: `${t.name}:`, hint: "type" })));
        const type = rel.slice(0, colon);
        if (hash < 0) return out(colon + 1, ids(type).map((id) => ({ label: id, insert: `${id}#` })));
        const t = this.type(type);
        const names = assertion ? [...(t?.permissions ?? []), ...(t?.relations ?? [])] : (t?.relations ?? []);
        return out(hash + 1, names.map((n) => ({ label: n, insert: `${n}@`, hint: t?.permissions.includes(n) ? "permission" : "relation" })));
      }
      const sub = rel.slice(at + 1);
      const colon = sub.indexOf(":");
      if (colon < 0) return out(at + 1, types.map((t) => ({ label: t.name, insert: `${t.name}:`, hint: "type" })));
      const type = sub.slice(0, colon);
      const hash = sub.indexOf("#");
      if (hash < 0) return out(at + 1 + colon + 1, ids(type, assertion ? [] : ["*"]).map((id) => ({ label: id, insert: id, hint: id === "*" ? "every one" : undefined })));
      const t = this.type(type);
      return out(at + 1 + hash + 1, [...(t?.relations ?? []), ...(t?.permissions ?? [])].map((n) => ({ label: n, insert: n })));
    };
  }

  private rows(): Row[] {
    const out: Row[] = [];
    this.rels.value.split("\n").forEach((text, i) => {
      const t = text.trim();
      if (!t || t.startsWith("//")) return;
      const hash = t.indexOf("#");
      const at = t.indexOf("@", hash + 1);
      out.push(hash < 0 || at < 0
        ? { line: i + 1, resource: t, relation: "", subject: "" }
        : { line: i + 1, resource: t.slice(0, hash), relation: t.slice(hash + 1, at), subject: t.slice(at + 1) });
    });
    return out;
  }

  private table(): void {
    const bad = new Set(this.loaded.relationships.map((p) => p.line));
    const body = $("[data-rel-rows]");
    clear(body, this.rows().map((r) => {
      const remove = h("button", { type: "button", "aria-label": `Remove ${r.resource}#${r.relation}@${r.subject}` }, "Remove");
      remove.addEventListener("click", () => {
        const lines = this.rels.value.split("\n");
        lines.splice(r.line - 1, 1);
        this.rels.value = lines.join("\n");
        this.changed();
        this.table();
      });
      return h("tr", { class: bad.has(r.line) ? "bad" : undefined }, h("td", {}, r.resource), h("td", {}, r.relation), h("td", {}, r.subject), h("td", {}, remove));
    }));
  }

  private tableControls(): void {
    const form = $<HTMLFormElement>("[data-rel-add]");
    form.addEventListener("submit", (e) => {
      e.preventDefault();
      const get = (n: string) => $<HTMLInputElement>(`[data-add="${n}"]`, form);
      const [res, rel, sub] = ["resource", "relation", "subject"].map((n) => get(n).value.trim());
      if (!res || !rel || !sub) {
        say("A relationship needs a resource, a relation and a subject.", "bad");
        return;
      }
      const text = this.rels.value;
      this.rels.value = `${text}${text === "" || text.endsWith("\n") ? "" : "\n"}${res}#${rel}@${sub}`;
      for (const n of ["relation", "subject"]) get(n).value = "";
      get("relation").focus();
      this.changed();
      this.run();
    });
  }

  private toolbar(): void {
    $("[data-format]").addEventListener("click", () => {
      const f = this.z.format(this.schema.value);
      if (f.problems?.length) {
        say("The schema doesn’t parse, so it can’t be formatted yet.", "bad");
        return;
      }
      if (f.text !== undefined && f.text !== this.schema.value) {
        this.schema.value = f.text;
        this.changed();
      }
    });

    const file = $<HTMLInputElement>("[data-import-file]");
    $("[data-import]").addEventListener("click", () => file.click());
    file.addEventListener("change", async () => {
      const f = file.files?.[0];
      file.value = "";
      if (!f) return;
      if (f.size > importCap) {
        say(`That file is over ${importCap >> 20} MB, the playground’s limit.`, "bad");
        return;
      }
      const got = this.z.importYAML(await f.text());
      if (got.error) {
        say(`That file didn’t import: ${got.error}`, "bad");
        return;
      }
      const first = /^(?:allowed|denied|conditional)\s+([^#\s]+)#([^@\s]+)@(\S+)/m.exec(got.assertions);
      const cur = this.state();
      this.set({ ...got, resource: first?.[1] ?? cur.resource, permission: first?.[2] ?? cur.permission, subject: first?.[3] ?? cur.subject, context: cur.context });
      $<HTMLSelectElement>("[data-sample]").value = "";
      this.forgetHash();
    });

    $("[data-export]").addEventListener("click", () => {
      const text = this.z.exportYAML(this.schema.value, this.rels.value, this.asserts.value, this.nowInput.value);
      const url = URL.createObjectURL(new Blob([text], { type: "application/yaml" }));
      const a = h("a", { href: url, download: "playground.yaml" });
      document.body.appendChild(a);
      a.click();
      a.remove();
      setTimeout(() => URL.revokeObjectURL(url), 1000);
    });

    $("[data-share]").addEventListener("click", async () => {
      let hash: string;
      try {
        hash = await encode(this.state());
      } catch (e) {
        this.note((e as Error).message);
        return;
      }
      this.ownHash = hash;
      history.replaceState(null, "", hash);
      const url = location.href;
      let copied = false;
      try {
        await navigator.clipboard.writeText(url);
        copied = true;
      } catch {
        // No clipboard here: the link is shown to copy by hand.
      }
      const input = h("input", { readonly: true, value: url, "aria-label": "Share link", class: "mono" });
      input.addEventListener("focus", () => input.select());
      this.note(copied ? "The link is copied. It holds the whole playground, so anyone who opens it sees what you see." : "Copy this link. It holds the whole playground.", input);
    });
  }

  private note(text: string, extra?: HTMLElement): void {
    const n = $("[data-share-note]");
    clear(n, text, extra ?? null);
    n.hidden = false;
  }
}

function assertionMessage(a: Assertion): string {
  if (a.error) return a.error;
  return a.pass ? `${a.want}, as expected` : `expected ${a.want}, got ${a.got}`;
}

function found(ul: HTMLElement, f: { items: string[]; error?: string }, show: (s: string) => string): void {
  if (f.error) clear(ul, h("li", { class: "error" }, f.error));
  else if (f.items.length === 0) clear(ul, h("li", { class: "empty" }, "None."));
  else clear(ul, f.items.map((i) => h("li", {}, show(i))));
}

void main();
