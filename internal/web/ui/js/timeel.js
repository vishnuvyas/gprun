// <time> elements: relative text with absolute time in title/datetime; a global toggle switches to absolute text.
import { h } from "./dom.js";
import { absTime, relTime } from "./format.js";

const KEY = "gpurun.timemode";
let mode = "relative";
try { mode = localStorage.getItem(KEY) || "relative"; } catch { /* ignore */ }

export function getTimeMode() { return mode; }
export function setTimeMode(m) {
  mode = m;
  try { localStorage.setItem(KEY, m); } catch { /* ignore */ }
  refreshTimes();
}
export function timeEl(iso) {
  if (!iso) return h("span", { class: "muted" }, "n/a");
  const t = h("time", { datetime: iso, "data-rel": "1" });
  paint(t);
  return t;
}
function paint(t) {
  const iso = t.getAttribute("datetime");
  const abs = absTime(iso);
  const text = mode === "absolute" ? abs : relTime(iso);
  if (t.textContent !== text) t.textContent = text;
  const title = mode === "absolute" ? relTime(iso) : abs;
  if (t.title !== title) t.title = title;
}
export function refreshTimes(root = document) { for (const t of root.querySelectorAll("time[data-rel]")) paint(t); }
setInterval(() => refreshTimes(), 15000);
