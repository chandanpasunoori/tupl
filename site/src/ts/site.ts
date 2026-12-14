// What every page has: the theme switch, and tabs.
import { $ } from "./dom.js";

function themeToggle(): void {
  const button = document.querySelector<HTMLButtonElement>("[data-theme-toggle]");
  if (!button) return;
  const label = () => {
    const next = document.documentElement.dataset.theme === "light" ? "dark" : "light";
    button.setAttribute("aria-label", `Use the ${next} theme`);
  };
  label();
  button.addEventListener("click", () => {
    const next = document.documentElement.dataset.theme === "light" ? "dark" : "light";
    document.documentElement.dataset.theme = next;
    try {
      localStorage.setItem("theme", next);
    } catch {
      // Not kept, then: the switch still works for this page.
    }
    label();
  });
}

// tabs wires a role=tablist: click or arrow keys select a tab and show its
// panel. Panels the page leaves visible (no JavaScript) all stay readable.
export function tabs(list: Element, onSelect?: (tab: HTMLElement) => void): (tab: HTMLElement) => void {
  const all = () => Array.from(list.querySelectorAll<HTMLElement>('[role="tab"]'));
  const select = (tab: HTMLElement, focus = false) => {
    for (const t of all()) {
      const on = t === tab;
      t.setAttribute("aria-selected", String(on));
      t.tabIndex = on ? 0 : -1;
      const panel = document.getElementById(t.getAttribute("aria-controls") ?? "");
      if (panel) {
        panel.hidden = !on;
        panel.toggleAttribute("data-hidden", !on);
      }
    }
    if (focus) tab.focus();
    onSelect?.(tab);
  };
  list.addEventListener("click", (e) => {
    const tab = (e.target as Element).closest<HTMLElement>('[role="tab"]');
    if (tab) select(tab);
  });
  list.addEventListener("keydown", (e) => {
    const ev = e as KeyboardEvent;
    const ts = all();
    const i = ts.indexOf(document.activeElement as HTMLElement);
    if (i < 0) return;
    let j = -1;
    if (ev.key === "ArrowRight") j = (i + 1) % ts.length;
    else if (ev.key === "ArrowLeft") j = (i - 1 + ts.length) % ts.length;
    else if (ev.key === "Home") j = 0;
    else if (ev.key === "End") j = ts.length - 1;
    if (j < 0) return;
    ev.preventDefault();
    select(ts[j], true);
  });
  return (tab) => select(tab);
}

themeToggle();
for (const t of document.querySelectorAll("[data-tabs]")) tabs($('[role="tablist"]', t));
