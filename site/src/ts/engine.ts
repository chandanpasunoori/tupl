// The playground's engine: tupl's own evaluator compiled to WebAssembly,
// registered by Go as globalThis.tupl. Each call takes strings and returns
// JSON.

declare class Go {
  importObject: WebAssembly.Imports;
  run(instance: WebAssembly.Instance): Promise<void>;
}

/** code is "needs-cel" for a caveat an engine without CEL can't compile. */
export interface Problem { line: number; col: number; msg: string; warning?: boolean; code?: string }
export interface Type { name: string; relations: string[]; permissions: string[] }
export interface Loaded { schema: Problem[]; relationships: Problem[]; types: Type[]; objects: string[]; subjects: string[]; count: number }
export interface Node {
  kind: string;
  allowed: boolean;
  /** Neither allowed nor denied: a caveat the context leaves undecided, or one that failed. */
  conditional?: boolean;
  object?: string;
  relation?: string;
  expr?: string;
  relationship?: string;
  note?: string;
  subjects?: string[];
  more?: number;
  children?: Node[];
}
export type Result = "allowed" | "denied" | "conditional";
export interface Checked { allowed: boolean; result: Result; missing?: string[]; explanation?: Node; text?: string; error?: string }
export interface Expanded { tree?: Node; error?: string }
export interface Found { items: string[]; error?: string }
export interface Assertion { line: number; text: string; want: Result; got: Result | ""; pass: boolean; error?: string }
export interface Formatted { text?: string; problems?: Problem[] }
export interface Imported { schema: string; relationships: string; assertions: string; now: string; error?: string }
export interface Sample {
  name: string; title: string; schema: string; relationships: string; assertions: string;
  resource: string; permission: string; subject: string; now?: string; context?: string;
}

type Raw = Record<string, (...args: string[]) => string>;

export class Engine {
  constructor(private z: Raw) {}
  private call<T>(name: string, ...args: string[]): T {
    return JSON.parse(this.z[name](...args)) as T;
  }
  samples(): Sample[] { return this.call("samples"); }
  load(schema: string, relationships: string): Loaded { return this.call("load", schema, relationships); }
  check(resource: string, permission: string, subject: string): Checked { return this.call("check", resource, permission, subject); }
  expand(object: string, relation: string): Expanded { return this.call("expand", object, relation); }
  lookup(type: string, permission: string, subject: string): Found { return this.call("lookup", type, permission, subject); }
  lookupSubjects(resource: string, permission: string, type: string): Found { return this.call("lookupSubjects", resource, permission, type); }
  assertions(text: string): Assertion[] { return this.call("assertions", text); }
  format(schema: string): Formatted { return this.call("format", schema); }
  importYAML(text: string): Imported { return this.call("importYAML", text); }
  exportYAML(schema: string, relationships: string, assertions: string, now: string): string { return this.call("exportYAML", schema, relationships, assertions, now); }
  /** Sets the moment checks judge expirations at; empty for the time of each check. */
  setNow(now: string): { error?: string } { return this.call("setNow", now); }
  /** Sets the caveat context of checks and lookups: a JSON object, or empty for none. */
  setContext(context: string): { error?: string } { return this.call("setContext", context); }
}

// loadEngine fetches and starts the engine. Hosts that don't label .wasm
// files application/wasm can't stream them, so those are read whole first.
export async function loadEngine(url: string): Promise<Engine> {
  const go = new Go();
  const res = await fetch(url);
  if (!res.ok) throw new Error(`the engine didn't load: ${res.status} ${res.statusText}`);
  const type = res.headers.get("content-type") ?? "";
  const { instance } = type.split(";")[0].trim() === "application/wasm"
    ? await WebAssembly.instantiateStreaming(res, go.importObject)
    : await WebAssembly.instantiate(await res.arrayBuffer(), go.importObject);
  // A second engine registers over the first: forget the first's name, so
  // that one that fails to register isn't taken for it.
  delete (globalThis as unknown as { tupl?: Raw }).tupl;
  void go.run(instance);
  const z = (globalThis as unknown as { tupl?: Raw }).tupl;
  if (!z) throw new Error("the engine started but didn't register itself");
  return new Engine(z);
}
