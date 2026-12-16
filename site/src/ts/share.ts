// A share link carries the playground's state after the #, compressed. The
// fragment never reaches a server. A link is anyone's input, so it's read
// with care: its size is capped while it inflates, and every field must be
// text.

export interface State {
  schema: string;
  relationships: string;
  assertions: string;
  resource: string;
  permission: string;
  subject: string;
  /** The moment checks judge expirations at, so a link answers the same whenever it's opened; empty for the time of each check. */
  now: string;
  /** Caveats' parameters for checks and lookups, a JSON object; empty for none. */
  context: string;
}

export const stateCap = 1 << 20; // bytes of state, inflated
const prefix = "#s=";

export async function encode(s: State): Promise<string> {
  const bytes = new TextEncoder().encode(JSON.stringify({ v: 1, ...s }));
  if (bytes.length > stateCap) throw new Error(`the state is over ${stateCap >> 20} MB, too big to share`);
  const packed = await new Response(new Blob([bytes]).stream().pipeThrough(new CompressionStream("deflate-raw"))).arrayBuffer();
  return prefix + toBase64url(new Uint8Array(packed));
}

export function isShared(hash: string): boolean {
  return hash.startsWith(prefix);
}

export async function decode(hash: string): Promise<State> {
  if (!isShared(hash)) throw new Error("not a share link");
  const text = hash.slice(prefix.length);
  // Deflate rarely shrinks text below a quarter, so a longer fragment
  // can't hold a state under the cap anyway.
  if (text.length > stateCap * 2) throw new Error("the link is too long to be a playground state");
  const bytes = fromBase64url(text);
  const reader = new Blob([bytes]).stream().pipeThrough(new DecompressionStream("deflate-raw")).getReader();
  const chunks: Uint8Array[] = [];
  let total = 0;
  let tooBig = false;
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      total += value.length;
      if (total > stateCap) {
        tooBig = true;
        await reader.cancel();
        break;
      }
      chunks.push(value);
    }
  } catch {
    throw new Error("the link's state is damaged: it doesn't inflate");
  }
  if (tooBig) throw new Error(`the link's state is over ${stateCap >> 20} MB, the playground's limit`);
  const all = new Uint8Array(total);
  let at = 0;
  for (const c of chunks) {
    all.set(c, at);
    at += c.length;
  }
  let v: unknown;
  try {
    v = JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(all));
  } catch {
    throw new Error("the link's state is damaged: it isn't JSON text");
  }
  if (typeof v !== "object" || v === null || (v as { v?: unknown }).v !== 1) throw new Error("the link's state isn't one this playground writes");
  const o = v as Record<string, unknown>;
  const field = (k: keyof State): string => {
    const x = o[k];
    if (x === undefined) return "";
    if (typeof x !== "string") throw new Error(`the link's ${k} isn't text`);
    return x;
  };
  return {
    schema: field("schema"),
    relationships: field("relationships"),
    assertions: field("assertions"),
    resource: field("resource"),
    permission: field("permission"),
    subject: field("subject"),
    now: field("now"),
    context: field("context"),
  };
}

function toBase64url(b: Uint8Array): string {
  let s = "";
  for (let i = 0; i < b.length; i += 0x8000) s += String.fromCharCode(...b.subarray(i, i + 0x8000));
  return btoa(s).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

function fromBase64url(s: string): Uint8Array<ArrayBuffer> {
  if (!/^[A-Za-z0-9_-]*$/.test(s)) throw new Error("the link's state is damaged: it isn't base64url");
  let bin: string;
  try {
    bin = atob(s.replace(/-/g, "+").replace(/_/g, "/") + "===".slice((s.length + 3) % 4));
  } catch {
    throw new Error("the link's state is damaged: it isn't base64url");
  }
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}
