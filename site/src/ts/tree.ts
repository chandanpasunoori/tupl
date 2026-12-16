// Draws an explanation or an expansion as a tree that folds: select a row
// to fold or unfold what's under it.
import { h } from "./dom.js";
import type { Node } from "./engine.js";

const kinds: Record<string, string> = {
  union: "union",
  intersection: "intersection",
  exclusion: "exclusion",
  arrow: "arrow",
  cycle: "cycle",
  fixpoint: "fixpoint",
};

function label(n: Node, explain: boolean): (string | HTMLElement)[] {
  const out: (HTMLElement | string)[] = [];
  const at = n.object ? `${n.object}#${n.relation ?? ""}` : "";
  switch (n.kind) {
    case "permission":
      out.push(at, h("span", { class: "expr" }, ` = ${n.expr ?? ""}`));
      break;
    case "relation":
      out.push(at);
      if (!explain) out.push(h("span", { class: "expr" }, `: ${(n.subjects ?? []).length} direct`));
      break;
    case "self":
      out.push(at, h("span", { class: "expr" }, " is the subject"));
      break;
    case "relationship":
    case "wildcard":
      out.push(h("span", { class: "rel" }, n.relationship ?? ""));
      break;
    case "cycle":
    case "fixpoint":
      out.push(h("span", { class: "kind" }, kinds[n.kind]), at || n.expr || "");
      break;
    default:
      if (kinds[n.kind]) out.push(h("span", { class: "kind" }, kinds[n.kind]));
      out.push(h("span", { class: "expr" }, n.expr ?? n.kind));
  }
  if (n.note) out.push(h("span", { class: "note" }, n.note));
  return out;
}

function item(n: Node, explain: boolean): HTMLLIElement {
  const kids = n.children ?? [];
  const foldable = kids.length > 0 || (n.subjects ?? []).length > 0;
  const [state, sign, said] = n.allowed ? ["yes", "✓", "allowed"] : n.conditional ? ["maybe", "?", "conditional"] : ["no", "✗", "denied"];
  const mark = explain ? h("span", { class: `mark-${state}`, "aria-label": said }, sign) : null;
  const parts = [foldable ? h("span", { class: "fold", "aria-hidden": "true" }, "▾") : null, mark, ...label(n, explain)];
  const cls = explain ? `row ${state}-row` : "row";
  const row = foldable ? h("button", { type: "button", class: cls, "aria-expanded": "true" }, ...parts) : h("div", { class: cls }, ...parts);
  const li = h("li", {}, row);
  if (!explain && (n.subjects ?? []).length > 0) {
    li.appendChild(h("div", { class: "subjects" }, (n.subjects ?? []).map((s) => h("span", { class: "subj" }, s))));
  }
  if (kids.length > 0 || n.more) {
    const ul = h("ul", {}, kids.map((k) => item(k, explain)));
    if (n.more) ul.appendChild(h("li", {}, h("div", { class: "row" }, h("span", { class: "note" }, `… ${n.more} more`))));
    li.appendChild(ul);
  }
  if (foldable) {
    row.addEventListener("click", () => {
      const folded = li.classList.toggle("folded");
      row.setAttribute("aria-expanded", String(!folded));
      const f = row.querySelector(".fold");
      if (f) f.textContent = folded ? "▸" : "▾";
    });
  }
  return li;
}

export function tree(n: Node, explain: boolean): HTMLUListElement {
  return h("ul", {}, item(n, explain));
}
