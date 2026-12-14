// A code editor: a textarea over a copy of its text that carries the
// highlighting, with line numbers, marks on lines, and completions.
import { clear, h } from "./dom.js";
import type { Tok } from "./highlight.js";

export interface Mark {
  line: number;
  kind: "error" | "warning" | "pass" | "fail";
  msg?: string;
}

export interface Completion {
  label: string;
  insert: string;
  hint?: string;
}

// complete gives the completions at col of a line's text, and the column
// they replace from.
export type Completer = (line: string, col: number) => { from: number; items: Completion[] } | null;

export class Editor {
  readonly textarea: HTMLTextAreaElement;
  private pre: HTMLPreElement;
  private gutter: HTMLDivElement;
  private area: HTMLDivElement;
  private popup: HTMLUListElement;
  private marks = new Map<number, Mark>();
  private items: Completion[] = [];
  private from = 0;
  private selected = 0;
  private escaped = false;
  private charWidth = 0;

  constructor(
    root: HTMLElement,
    private highlight: (text: string) => Tok[][],
    private onChange: (text: string) => void,
    private completer?: Completer,
  ) {
    const label = root.dataset.label ?? "Editor";
    const hintId = `${root.dataset.editor}-keys`;
    this.gutter = h("div", { class: "gutter", "aria-hidden": "true" });
    this.pre = h("pre", { "aria-hidden": "true" });
    this.textarea = h("textarea", {
      "aria-label": label,
      "aria-describedby": hintId,
      spellcheck: "false",
      autocapitalize: "off",
      autocomplete: "off",
      wrap: "off",
    });
    this.popup = h("ul", { class: "complete", role: "listbox", "aria-label": "Completions", hidden: true });
    this.area = h("div", { class: "code-area" }, this.pre, this.textarea);
    // The list lives outside the editor, which clips what it holds.
    document.body.appendChild(this.popup);
    window.addEventListener("scroll", () => this.close(), { passive: true });
    window.addEventListener("resize", () => this.close());
    clear(root, this.gutter, this.area, h("span", { id: hintId, class: "visually-hidden" },
      "Tab inserts a tab. Press Escape, then Tab, to move on." + (completer ? " Control-Space shows completions." : "")));

    this.textarea.addEventListener("input", (e) => {
      this.render();
      this.onChange(this.textarea.value);
      const ie = e as InputEvent;
      if (this.completer && ie.inputType === "insertText") this.suggest(false);
      else this.close();
    });
    this.textarea.addEventListener("scroll", () => this.sync());
    this.textarea.addEventListener("keydown", (e) => this.key(e));
    this.textarea.addEventListener("blur", () => this.close());
    this.popup.addEventListener("mousedown", (e) => {
      e.preventDefault();
      const li = (e.target as Element).closest("li");
      if (li) this.accept(Number(li.dataset.i));
    });
  }

  get value(): string {
    return this.textarea.value;
  }

  set value(text: string) {
    this.textarea.value = text;
    this.render();
  }

  setMarks(marks: Mark[]): void {
    this.marks = new Map();
    for (const m of marks) {
      const old = this.marks.get(m.line);
      // An error outranks a warning on the same line.
      if (!old || old.kind === "warning" || old.kind === "pass") this.marks.set(m.line, m);
    }
    this.render();
  }

  goTo(line: number, col = 1): void {
    const lines = this.textarea.value.split("\n");
    let at = 0;
    for (let i = 0; i < Math.min(line - 1, lines.length); i++) at += lines[i].length + 1;
    at += Math.max(0, Math.min(col - 1, (lines[line - 1] ?? "").length));
    this.textarea.focus();
    this.textarea.setSelectionRange(at, at);
    const lh = parseFloat(getComputedStyle(this.textarea).lineHeight) || 20;
    this.textarea.scrollTop = Math.max(0, (line - 3) * lh);
  }

  private render(): void {
    const lines = this.highlight(this.textarea.value);
    const rows: HTMLElement[] = [];
    const nums: HTMLElement[] = [];
    lines.forEach((toks, i) => {
      const m = this.marks.get(i + 1);
      const row = h("span", { class: m ? `line ${m.kind}` : "line" });
      for (const [cls, text] of toks) row.appendChild(cls ? h("span", { class: cls }, text) : document.createTextNode(text));
      if (toks.length === 0) row.appendChild(document.createTextNode(" "));
      rows.push(row);
      nums.push(h("div", { class: m?.kind, title: m?.msg }, i + 1));
    });
    clear(this.pre, rows);
    clear(this.gutter, nums);
    this.sync();
  }

  private sync(): void {
    this.pre.scrollTop = this.textarea.scrollTop;
    this.pre.scrollLeft = this.textarea.scrollLeft;
    this.gutter.scrollTop = this.textarea.scrollTop;
  }

  private insert(text: string): void {
    // execCommand keeps the browser's undo history; setRangeText is the
    // fallback where it's gone.
    if (!document.execCommand("insertText", false, text)) {
      this.textarea.setRangeText(text, this.textarea.selectionStart, this.textarea.selectionEnd, "end");
      this.textarea.dispatchEvent(new Event("input"));
    }
  }

  private key(e: KeyboardEvent): void {
    const open = !this.popup.hidden;
    if (open && (e.key === "ArrowDown" || e.key === "ArrowUp")) {
      e.preventDefault();
      this.selected = (this.selected + (e.key === "ArrowDown" ? 1 : this.items.length - 1)) % this.items.length;
      this.paint();
      return;
    }
    if (open && (e.key === "Enter" || e.key === "Tab")) {
      e.preventDefault();
      this.accept(this.selected);
      return;
    }
    if (e.key === "Escape") {
      if (open) {
        e.preventDefault();
        this.close();
      }
      this.escaped = true;
      return;
    }
    if (e.key === " " && e.ctrlKey && this.completer) {
      e.preventDefault();
      this.suggest(true);
      return;
    }
    if (e.key === "Tab" && !e.shiftKey && !e.ctrlKey && !e.metaKey && !e.altKey && !this.escaped) {
      e.preventDefault();
      this.insert("\t");
      return;
    }
    this.escaped = false;
  }

  private caret(): { line: number; col: number; text: string } {
    const before = this.textarea.value.slice(0, this.textarea.selectionStart);
    const line = before.split("\n").length - 1;
    const start = before.lastIndexOf("\n") + 1;
    const end = this.textarea.value.indexOf("\n", start);
    return { line, col: before.length - start, text: this.textarea.value.slice(start, end < 0 ? undefined : end) };
  }

  private suggest(asked: boolean): void {
    if (!this.completer || this.textarea.selectionStart !== this.textarea.selectionEnd) return this.close();
    const c = this.caret();
    const got = this.completer(c.text, c.col);
    const typed = got ? c.text.slice(got.from, c.col) : "";
    // Don't offer what's already typed in full.
    const items = got?.items.filter((i) => i.insert !== typed) ?? [];
    if (items.length === 0 || (!asked && typed === "" && got?.from !== c.col)) return this.close();
    this.items = items.slice(0, 50);
    this.from = got!.from;
    this.selected = 0;
    if (!this.charWidth) {
      const probe = h("span", {}, "MMMMMMMMMM");
      this.pre.appendChild(probe);
      this.charWidth = probe.getBoundingClientRect().width / 10 || 8;
      probe.remove();
    }
    const cs = getComputedStyle(this.textarea);
    const lh = parseFloat(cs.lineHeight) || 20;
    const box = this.textarea.getBoundingClientRect();
    const x = box.left + parseFloat(cs.paddingLeft) + this.from * this.charWidth - this.textarea.scrollLeft;
    const y = box.top + parseFloat(cs.paddingTop) + (c.line + 1) * lh - this.textarea.scrollTop;
    this.popup.hidden = false;
    this.paint();
    const height = this.popup.offsetHeight;
    this.popup.style.left = `${Math.max(4, Math.min(x, innerWidth - this.popup.offsetWidth - 4))}px`;
    // Below the line if it fits, else above it.
    this.popup.style.top = `${y + 2 + height > innerHeight ? y - lh - height - 2 : y + 2}px`;
  }

  private paint(): void {
    clear(this.popup, this.items.map((it, i) =>
      h("li", { role: "option", "data-i": i, "aria-selected": String(i === this.selected), id: `${this.popup.id || "c"}-${i}` },
        it.label, it.hint ? h("span", { class: "hint" }, it.hint) : null)));
    // Keep the selected one in view, scrolling the list only, not the page.
    const li = this.popup.children[this.selected] as HTMLElement | undefined;
    if (li && li.offsetTop < this.popup.scrollTop) this.popup.scrollTop = li.offsetTop;
    else if (li && li.offsetTop + li.offsetHeight > this.popup.scrollTop + this.popup.clientHeight) {
      this.popup.scrollTop = li.offsetTop + li.offsetHeight - this.popup.clientHeight;
    }
  }

  private accept(i: number): void {
    const it = this.items[i];
    if (!it) return;
    const start = this.textarea.selectionStart - (this.caret().col - this.from);
    this.textarea.setSelectionRange(start, this.textarea.selectionStart);
    this.close();
    this.insert(it.insert);
    // Completing a part often leads to the next one.
    if (/[:#@]$/.test(it.insert)) this.suggest(true);
  }

  private close(): void {
    this.popup.hidden = true;
    this.items = [];
  }
}
