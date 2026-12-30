// Computes WCAG 2.x contrast ratios for every foreground/background token pair used by css/app.css in all themes,
// the status-colour lightness separation, and checks that every status has a unique (word, glyph, border, tier) signature.
// Exit code 1 on any violation. Usage: node test/contrast.mjs [--table]
import fs from "node:fs"; import path from "node:path";
import { here } from "./lib.mjs";
const css = fs.readFileSync(path.join(here, "..", "css", "tokens.css"), "utf8");
const themes = {};
for (const m of css.matchAll(/([^{}]+)\{([^}]*)\}/g)) {
  const sels = m[1].trim(); const body = m[2];
  const vars = {}; for (const v of body.matchAll(/--([\w-]+)\s*:\s*(#[0-9a-fA-F]{6})/g)) vars["--" + v[1]] = v[2];
  for (const name of ["light", "dark", "hc"]) if (new RegExp(`\\[data-theme="${name}"\\]`).test(sels)) themes[name] = { ...(themes[name] || {}), ...vars };
}
const lin = (c) => { c /= 255; return c <= 0.03928 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4; };
const lum = (hex) => { const n = parseInt(hex.slice(1), 16); return 0.2126 * lin(n >> 16) + 0.7152 * lin((n >> 8) & 255) + 0.0722 * lin(n & 255); };
const ratio = (a, b) => { const x = lum(a), y = lum(b); return (Math.max(x, y) + 0.05) / (Math.min(x, y) + 0.05); };

const STATUS = ["succeeded", "running", "queued", "paused", "failed", "canceled", "ok", "warn", "critical", "unknown", "online", "offline", "draining"].map((s) => `--st-${s}`);
const textPairs = [["--fg", "--bg"], ["--fg", "--surface"], ["--fg-strong", "--bg"], ["--fg-muted", "--bg"], ["--fg-muted", "--surface"], ["--link", "--bg"], ["--link", "--surface"],
  ["--mark-fg", "--mark-bg"], ["--mark-cur-fg", "--mark-cur-bg"], ["--sel-fg", "--sel-bg"], ["--on-accent", "--accent"], ["--inverse-fg", "--inverse-bg"]];
const uiPairs = [["--border", "--bg"], ["--border", "--surface"], ["--focus", "--bg"], ["--focus", "--surface"], ["--fg-strong", "--bg"], ["--bar-fill", "--bar-track"], ["--accent", "--bg"],
  ...STATUS.flatMap((s) => [[s, "--bg"], [s, "--surface"]])];
const sepPairs = [["--inverse-bg", "--bg"], ["--mark-cur-bg", "--mark-bg"]]; // fill tiers / current-vs-other match must differ by >= 3:1
const extremes = [["--st-succeeded", "--st-failed"], ["--st-ok", "--st-critical"], ["--st-online", "--st-offline"]];

let fail = 0; const rows = [];
function check(theme, kind, a, b, min) {
  const t = themes[theme]; if (!t[a] || !t[b]) { console.log(`FAIL ${theme}: missing token ${a} or ${b}`); fail++; return; }
  const r = ratio(t[a], t[b]); const ok = r >= min; if (!ok) fail++;
  rows.push([theme, kind, `${a} on ${b}`, t[a], t[b], r.toFixed(2), `>=${min}`, ok ? "pass" : "FAIL"]);
}
for (const th of Object.keys(themes)) {
  for (const [a, b] of textPairs) check(th, "text AAA", a, b, 7);
  for (const [a, b] of uiPairs) check(th, "ui/glyph", a, b, 4.5);
  for (const [a, b] of sepPairs) check(th, "tier separation", a, b, 3);
  for (const [a, b] of extremes) check(th, "status extremes", a, b, th === "hc" ? 1 : 3);
}
for (const th of ["light", "dark", "hc"]) if (!themes[th]) { console.log("FAIL theme missing: " + th); fail++; }

// report-only: pairwise status accent separation
const lines = [];
for (const th of Object.keys(themes)) {
  const ls = STATUS.map((s) => [s.slice(5), lum(themes[th][s])]).sort((a, b) => a[1] - b[1]);
  let minAdj = 99; for (let i = 1; i < ls.length; i++) minAdj = Math.min(minAdj, (ls[i][1] + 0.05) / (ls[i - 1][1] + 0.05));
  lines.push(`${th}: status accent luminance ladder (dark to light): ${ls.map(([n, l]) => `${n}=${l.toFixed(3)}`).join(", ")}`);
}

// signature uniqueness, per vocabulary
const { VOCABS } = await import("../js/glyphs.js");
for (const [vname, vocab] of Object.entries(VOCABS)) {
  const seen = new Map();
  for (const [k, d] of Object.entries(vocab)) {
    for (const key of [`glyph:${d.glyph}`, `word:${d.label}`, `sig:${d.glyph}|${d.border}|${d.tier}`]) {
      if (seen.has(key)) { console.log(`FAIL vocab ${vname}: ${k} duplicates ${seen.get(key)} on ${key}`); fail++; } else seen.set(key, k);
    }
    // within a vocabulary the border style must also differ unless the tier does
    for (const [k2, d2] of Object.entries(vocab)) if (k < k2 && d.border === d2.border && d.tier === d2.tier) { console.log(`FAIL vocab ${vname}: ${k} and ${k2} share border+tier`); fail++; }
  }
}
// focus indicator thickness and gap, forced-colors, reduced motion present
const app = fs.readFileSync(path.join(here, "..", "css", "app.css"), "utf8");
for (const [re, msg] of [[/outline:\s*3px solid var\(--focus\)/, "3px focus outline"], [/@media \(forced-colors: active\)/, "forced-colors block"], [/prefers-reduced-motion: reduce/, "reduced-motion block"], [/outline-offset:\s*2px/, "focus offset"]]) if (!re.test(app)) { console.log("FAIL css missing: " + msg); fail++; }

if (process.argv.includes("--table")) for (const r of rows) console.log(r.join("\t"));
const byTheme = {}; for (const r of rows) { const t = (byTheme[r[0]] ||= { n: 0, min: 99, minName: "" }); t.n++; const v = Number(r[5]); if (v < t.min) { t.min = v; t.minName = r[2]; } }
for (const [t, v] of Object.entries(byTheme)) console.log(`${t}: ${v.n} pairs checked, tightest ${v.min.toFixed(2)}:1 (${v.minName})`);
lines.forEach((l) => console.log(l));
for (const r of rows) if (r[7] === "FAIL") console.log("FAIL", r.join(" | "));
console.log(fail ? `${fail} violation(s)` : "contrast: all checks pass");
process.exit(fail ? 1 : 0);
