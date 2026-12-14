// Runs before the page is drawn, so a chosen theme shows without a flash.
// The choice is kept in this browser only.
(() => {
  let theme: string | null = null;
  try {
    theme = localStorage.getItem("theme");
  } catch {
    // Storage can be off; the system's theme is used then.
  }
  if (theme !== "light" && theme !== "dark") {
    theme = matchMedia("(prefers-color-scheme: light)").matches ? "light" : "dark";
  }
  document.documentElement.dataset.theme = theme;
  document.documentElement.classList.add("js");
})();
