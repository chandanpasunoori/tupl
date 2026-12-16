// Highlighting for the editors: a list of tokens per line, each a class and
// its text. The editor turns them into text nodes, never HTML.

export type Tok = [cls: string, text: string];

const keywords = new Set(["definition", "relation", "permission", "caveat", "nil", "use", "import", "partial", "with"]);

export function schema(text: string): Tok[][] {
  const out: Tok[][] = [];
  let inBlock = false;
  for (const line of text.split("\n")) {
    const toks: Tok[] = [];
    let i = 0;
    while (i < line.length) {
      if (inBlock) {
        const end = line.indexOf("*/", i);
        const j = end < 0 ? line.length : end + 2;
        toks.push(["t-com", line.slice(i, j)]);
        if (end >= 0) inBlock = false;
        i = j;
        continue;
      }
      const rest = line.slice(i);
      if (rest.startsWith("//")) {
        toks.push(["t-com", rest]);
        break;
      }
      if (rest.startsWith("/*")) {
        inBlock = true;
        toks.push(["t-com", "/*"]);
        i += 2;
        continue;
      }
      const word = /^[A-Za-z_][A-Za-z0-9_/]*/.exec(rest);
      if (word) {
        toks.push([keywords.has(word[0]) ? "t-kw" : "", word[0]]);
        i += word[0].length;
        continue;
      }
      const op = /^(->|[+&|=*\-])/.exec(rest);
      if (op) {
        toks.push(["t-op", op[0]]);
        i += op[0].length;
        continue;
      }
      const other = /^[#:{}(),]/.exec(rest);
      toks.push([other ? "t-sep" : "", rest[0]]);
      i++;
    }
    out.push(toks);
  }
  return out;
}

// relationship highlights type:id#relation@type:id#relation.
function relationship(s: string, toks: Tok[]): void {
  const m = /^(\s*)([^:#@\s]*)(:?)([^#@\s]*)(#?)([^@\s]*)(@?)([^:#\s]*)(:?)([^#\s]*)(#?)(\S*)(.*)$/.exec(s);
  if (!m) {
    toks.push(["", s]);
    return;
  }
  const cls = ["", "t-type", "t-sep", "t-id", "t-sep", "t-rel", "t-sep", "t-type", "t-sep", "t-id", "t-sep", "t-rel", ""];
  for (let i = 1; i < m.length; i++) if (m[i]) toks.push([cls[i - 1], m[i]]);
}

export function relationships(text: string): Tok[][] {
  return text.split("\n").map((line) => {
    const toks: Tok[] = [];
    if (line.trim().startsWith("//")) toks.push(["t-com", line]);
    else relationship(line, toks);
    return toks;
  });
}

export function assertions(text: string): Tok[][] {
  return text.split("\n").map((line) => {
    const toks: Tok[] = [];
    if (line.trim().startsWith("//")) {
      toks.push(["t-com", line]);
      return toks;
    }
    const m = /^(\s*)(allowed|denied|conditional)(\b.*)$/.exec(line);
    if (!m) {
      relationship(line, toks);
      return toks;
    }
    if (m[1]) toks.push(["", m[1]]);
    toks.push([m[2] === "allowed" ? "t-allow" : m[2] === "denied" ? "t-deny" : "t-maybe", m[2]]);
    // A context after " with " is JSON, not part of the relationship.
    const w = m[3].indexOf(" with ");
    relationship(w < 0 ? m[3] : m[3].slice(0, w), toks);
    if (w >= 0) toks.push(["", m[3].slice(w)]);
    return toks;
  });
}
