// The landing page's ward: each check travels the relationships it uses to
// the ward, which opens for an allowed one and shuts for a denied one. The
// answers and reasons are the engine's, written into the page when it was
// built; this script only draws them.
import { $, clear, h, reducedMotion } from "./dom.js";

interface Step {
  subject: string;
  allowed: boolean;
  why: string[];
  banned: boolean;
}

// Which drawn lines each check uses. The drawing shows the relationships;
// the answers come from the story.
const edges: Record<string, string[]> = {
  "user:alice": ["edge-alice", "edge-gate"],
  "user:bob": ["edge-bob", "edge-parent", "edge-gate"],
  "user:mallory": ["edge-mallory", "edge-parent", "edge-banned"],
  "user:carol": ["edge-carol"],
};

const travel = 1700; // ms along the route
const hold = 2600; // ms on the answer before the next

function start(): void {
  const figure = document.querySelector<HTMLElement>("[data-story]");
  if (!figure) return;
  const steps = (JSON.parse($("#story").textContent ?? "{}") as { checks: Step[] }).checks;
  const svg = $<SVGSVGElement>("svg.ward", figure);
  const pulse = $<SVGCircleElement>(".pulse", svg);
  const answer = $("[data-answer]", figure);
  const whyEl = $("[data-why]", figure);
  const querySubject = $("[data-query-subject]", figure);
  const chips = Array.from(figure.querySelectorAll<HTMLButtonElement>("[data-ask]"));

  let current = 0;
  let timer = 0;
  let frame = 0;
  let auto = !reducedMotion();
  let visible = false;

  const reset = () => {
    cancelAnimationFrame(frame);
    clearTimeout(timer);
    svg.classList.remove("open", "shut", "moving");
    for (const e of svg.querySelectorAll(".edge.lit")) e.classList.remove("lit");
    for (const n of svg.querySelectorAll(".asking, .granted")) n.classList.remove("asking", "granted");
  };

  const settle = (s: Step) => {
    svg.classList.add(s.allowed ? "open" : "shut");
    if (s.allowed) svg.querySelector(".node.resource")?.classList.add("granted");
    clear(answer, h("span", { class: s.allowed ? "yes" : "no" }, s.allowed ? "Allowed" : "Denied"));
    let why: string;
    if (s.allowed) why = `through ${s.why.join(", then ")}`;
    else if (s.banned) why = `banned by ${s.why.join(", ")}`;
    else why = `every path stopped: ${s.why.join("; ")}`;
    clear(whyEl, why);
  };

  const show = (i: number, animate: boolean) => {
    reset();
    current = i;
    const s = steps[i];
    for (const c of chips) c.setAttribute("aria-pressed", String(c.dataset.ask === s.subject));
    svg.querySelector(`[data-subject="${CSS.escape(s.subject)}"]`)?.classList.add("asking");
    querySubject.textContent = s.subject;
    clear(answer, h("span", {}, "Checking…"));
    clear(whyEl);
    for (const id of edges[s.subject] ?? []) document.getElementById(id)?.classList.add("lit");
    const route = document.getElementById(`route-${s.subject}`) as SVGPathElement | null;
    if (!animate || !route) {
      settle(s);
      return;
    }
    const length = route.getTotalLength();
    const t0 = performance.now();
    svg.classList.add("moving");
    const step = (now: number) => {
      const t = Math.min(1, (now - t0) / travel);
      const eased = t < 0.5 ? 2 * t * t : 1 - (-2 * t + 2) ** 2 / 2;
      const p = route.getPointAtLength(eased * length);
      pulse.setAttribute("cx", String(p.x));
      pulse.setAttribute("cy", String(p.y));
      if (t < 1) {
        frame = requestAnimationFrame(step);
        return;
      }
      settle(s);
      if (!s.allowed) svg.classList.remove("moving");
      if (auto) timer = window.setTimeout(next, hold);
    };
    frame = requestAnimationFrame(step);
  };

  const next = () => {
    if (!auto || !visible || document.hidden) return;
    show((current + 1) % steps.length, true);
  };

  for (const c of chips) {
    c.addEventListener("click", () => {
      // Someone is choosing: stop taking turns on our own.
      auto = false;
      const i = steps.findIndex((s) => s.subject === c.dataset.ask);
      if (i >= 0) show(i, !reducedMotion());
    });
  }

  // Take turns only while the drawing is on screen and the tab is shown.
  new IntersectionObserver((entries) => {
    const was = visible;
    visible = entries.some((e) => e.isIntersecting);
    if (visible && !was && auto) show(current, true);
    if (!visible) reset();
  }).observe(figure);
  document.addEventListener("visibilitychange", () => {
    if (document.hidden) reset();
    else if (visible && auto) show(current, true);
  });

  show(0, false);
}

start();
