// Capacity bar: printed numbers + luminance fill + pattern by level + ruler ticks. Never colour alone.
import { h } from "./dom.js";

export function level(frac) { return frac >= 0.9 ? "crit" : frac >= 0.75 ? "high" : "ok"; }
const WORD = { crit: "very high", high: "high", ok: "" };

export function capbar({ label, used, total, unit, text }) {
  const frac = total > 0 ? Math.min(1, used / total) : 0;
  const lvl = level(frac);
  const fill = h("div", { class: `capbar-fill lvl-${lvl}` });
  fill.style.width = `${(frac * 100).toFixed(1)}%`;
  const msg = text || (total > 0 ? `${used} / ${total}${unit ? " " + unit : ""}, ${Math.round(frac * 100)} %` : "none");
  const el = h("div", { class: "capbar" },
    h("div", { class: "capbar-label" }, label),
    h("div", { class: "capbar-body" },
      h("div", { class: "capbar-track", role: "img", "aria-label": `${label}: ${msg}${WORD[lvl] ? ", " + WORD[lvl] : ""}` }, fill),
      h("div", { class: "capbar-ruler", "aria-hidden": "true" }),
      h("div", { class: "capbar-text" }, msg, WORD[lvl] ? h("span", { class: "lvl-word" }, WORD[lvl].toUpperCase()) : null)));
  return el;
}

// Job progress: number always printed; indeterminate says so.
export function progress(p, etaText) {
  if (p == null) return h("span", { class: "progress" }, h("span", {}, "progress unknown"), etaText ? h("span", { class: "sub" }, etaText) : null);
  const fill = h("div", { class: "capbar-fill" });
  fill.style.width = `${Math.min(100, Math.max(0, p * 100)).toFixed(1)}%`;
  return h("span", { class: "progress" }, h("span", { class: "capbar-track", "aria-hidden": "true" }, fill),
    h("span", {}, `${Math.round(p * 100)} %`, etaText ? ` · ${etaText}` : ""));
}
