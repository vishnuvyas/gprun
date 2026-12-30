// Theme: system | light | dark | hc. Persisted in localStorage; <html data-theme> always holds the RESOLVED value.
const KEY = "gpurun.theme";
export const THEMES = [["system", "System"], ["light", "Light"], ["dark", "Dark"], ["hc", "High contrast"]];
const mq = (q) => window.matchMedia && window.matchMedia(q);

export function getPref() { try { return localStorage.getItem(KEY) || "system"; } catch { return "system"; } }
function resolve(pref) {
  if (pref !== "system") return pref;
  if (mq("(prefers-contrast: more)")?.matches) return "hc";
  return mq("(prefers-color-scheme: dark)")?.matches ? "dark" : "light";
}
export function applyTheme(pref = getPref()) { document.documentElement.setAttribute("data-theme", resolve(pref)); }
export function setPref(pref) { try { localStorage.setItem(KEY, pref); } catch { /* private mode */ } applyTheme(pref); }
export function initTheme() {
  applyTheme();
  for (const q of ["(prefers-color-scheme: dark)", "(prefers-contrast: more)"]) {
    const m = mq(q);
    if (m && m.addEventListener) m.addEventListener("change", () => { if (getPref() === "system") applyTheme(); });
  }
}
