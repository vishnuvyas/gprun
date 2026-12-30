// Status vocabulary: WORD + glyph silhouette + border style + fill tier. Hue (tokens.css) is decoration only.
import { svg, h } from "./dom.js";

// Each glyph is drawn in a 16x16 box. `fill` shapes use currentColor; `.cut` strokes are drawn in the badge background
// colour so the symbol stays readable when colour is removed.
const G = {
  ring: () => [svg("circle", { cx: 8, cy: 8, r: 5.5, class: "line" })],
  play: () => [svg("path", { d: "M3.5 2 L14 8 L3.5 14 Z" })],
  pause: () => [svg("rect", { x: 2.5, y: 2, width: 4, height: 12 }), svg("rect", { x: 9.5, y: 2, width: 4, height: 12 })],
  checkCircle: () => [svg("circle", { cx: 8, cy: 8, r: 7.5 }), svg("path", { d: "M4.5 8.2 L7 10.7 L11.7 5.5", class: "cut" })],
  squareX: () => [svg("rect", { x: 1.5, y: 1.5, width: 13, height: 13 }), svg("path", { d: "M5 5 L11 11 M11 5 L5 11", class: "cut" })],
  diamondDash: () => [svg("path", { d: "M8 1.5 L14.5 8 L8 14.5 L1.5 8 Z", class: "line" }), svg("path", { d: "M5 8 H11", class: "line" })],
  triangleBang: () => [svg("path", { d: "M8 1 L15.5 14.5 H0.5 Z" }), svg("path", { d: "M8 6 V10 M8 12.2 V12.6", class: "cut" })],
  octagonX: () => [svg("path", { d: "M5 1 H11 L15 5 V11 L11 15 H5 L1 11 V5 Z" }), svg("path", { d: "M5.3 5.3 L10.7 10.7 M10.7 5.3 L5.3 10.7", class: "cut" })],
  diamondQ: () => [svg("path", { d: "M8 0.8 L15.2 8 L8 15.2 L0.8 8 Z", class: "line" }), svg("path", { d: "M6.2 6.3 Q6.3 4.6 8 4.6 Q9.8 4.6 9.8 6.2 Q9.8 7.2 8 8 V9.2 M8 11.2 V11.6", class: "line" })],
  dot: () => [svg("circle", { cx: 8, cy: 8, r: 6 })],
  slashRing: () => [svg("circle", { cx: 8, cy: 8, r: 5.5, class: "line" }), svg("path", { d: "M3.5 12.5 L12.5 3.5", class: "line" })],
  halfCircle: () => [svg("circle", { cx: 8, cy: 8, r: 6.5, class: "line" }), svg("path", { d: "M8 1.5 A6.5 6.5 0 0 0 8 14.5 Z" })],
};

export function glyph(name) {
  const s = svg("svg", { viewBox: "0 0 16 16", class: "glyph", "aria-hidden": "true", focusable: "false" });
  for (const n of G[name]()) s.appendChild(n);
  return s;
}

// Distinct (glyph, border style, tier) per word within each vocabulary: verified by test/contrast.mjs.
export const JOB_STATUS = {
  queued: { label: "QUEUED", glyph: "ring", border: "dashed", tier: "plain" },
  running: { label: "RUNNING", glyph: "play", border: "solid", tier: "inverse" },
  paused: { label: "PAUSED", glyph: "pause", border: "double", tier: "plain" },
  succeeded: { label: "SUCCEEDED", glyph: "checkCircle", border: "solid", tier: "plain" },
  failed: { label: "FAILED", glyph: "squareX", border: "thick", tier: "inverse" },
  canceled: { label: "CANCELED", glyph: "diamondDash", border: "dotted", tier: "plain" },
};
export const HEALTH = {
  ok: { label: "OK", glyph: "checkCircle", border: "solid", tier: "plain" },
  warn: { label: "WARN", glyph: "triangleBang", border: "dashed", tier: "plain" },
  critical: { label: "CRITICAL", glyph: "octagonX", border: "thick", tier: "inverse" },
  unknown: { label: "UNKNOWN", glyph: "diamondQ", border: "dotted", tier: "plain" },
};
export const WORKER_STATE = {
  online: { label: "ONLINE", glyph: "dot", border: "solid", tier: "plain" },
  offline: { label: "OFFLINE", glyph: "slashRing", border: "dotted", tier: "inverse" },
  draining: { label: "DRAINING", glyph: "halfCircle", border: "double", tier: "plain" },
};
export const VOCABS = { job: JOB_STATUS, health: HEALTH, state: WORKER_STATE };

function badge(vocab, key, prefix) {
  const def = vocab[key] || { label: String(key ?? "UNKNOWN").toUpperCase(), glyph: "diamondQ", border: "dotted", tier: "plain" };
  const label = prefix ? `${prefix} ${def.label}` : def.label;
  return h("span", { class: `badge st-${key} tier-${def.tier} b-${def.border}` },
    h("span", { class: "badge-in" }, glyph(def.glyph), h("span", { class: "badge-word" }, label)));
}
export const jobBadge = (s) => badge(JOB_STATUS, s);
export const healthBadge = (s) => badge(HEALTH, s, "HEALTH");
export const stateBadge = (s) => badge(WORKER_STATE, s);
export const healthBadgePlain = (s) => badge(HEALTH, s);
