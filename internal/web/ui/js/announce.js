// One polite live region, rate-limited: at most one announcement per MIN_GAP ms; newest wins; duplicates dropped.
const MIN_GAP = 4000;
let last = 0, timer = null, pending = null, lastText = "";

export function announce(text) {
  if (!text || text === lastText) return;
  pending = text;
  const wait = Math.max(0, last + MIN_GAP - Date.now());
  if (timer) return;
  timer = setTimeout(flush, wait);
}
function flush() {
  timer = null;
  const el = document.getElementById("live-region");
  if (!el || !pending) return;
  // Toggle content so identical text can be re-announced after a gap; textContent only.
  el.textContent = "";
  const t = pending; pending = null; lastText = t; last = Date.now();
  setTimeout(() => { el.textContent = t; }, 30);
  setTimeout(() => { if (lastText === t) lastText = ""; }, MIN_GAP * 2);
}
