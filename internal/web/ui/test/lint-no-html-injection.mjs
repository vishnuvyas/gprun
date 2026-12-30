// Fails if shipped UI code (js/, index.html) or the stub player uses any HTML-injection / dynamic-code API.
import fs from "node:fs"; import path from "node:path";
import { here } from "./lib.mjs";
const ui = path.join(here, "..");
const files = [];
(function walk(d) { for (const f of fs.readdirSync(d, { withFileTypes: true })) { const p = path.join(d, f.name); if (f.isDirectory()) { if (["js", "css"].includes(f.name) || d !== ui) { if (d === ui && f.name === "js") walk(p); else if (d !== ui) walk(p); } } else if (/\.(js|mjs|html)$/.test(f.name)) files.push(p); } })(path.join(ui, "js"));
files.push(path.join(ui, "index.html"), path.join(here, "stub-player.js"));
const bad = [/innerHTML/, /outerHTML/, /insertAdjacentHTML/, /document\.write/, /\beval\s*\(/, /new\s+Function\b/, /\bsetTimeout\s*\(\s*["'`]/, /\bsetInterval\s*\(\s*["'`]/, /createContextualFragment/, /srcdoc/, /\.setAttribute\(\s*["']on[a-z]+["']/i, /javascript:/i];
let fail = 0;
for (const f of files) {
  const lines = fs.readFileSync(f, "utf8").split("\n");
  lines.forEach((l, i) => { for (const re of bad) if (re.test(l)) { console.log(`FAIL ${path.relative(ui, f)}:${i + 1}: ${re} -> ${l.trim()}`); fail++; } });
}
if (/<script(?![^>]*\bsrc=)[^>]*>/.test(fs.readFileSync(path.join(ui, "index.html"), "utf8"))) { console.log("FAIL index.html has an inline <script>"); fail++; }
if (/\sstyle=|<style/.test(fs.readFileSync(path.join(ui, "index.html"), "utf8"))) { console.log("FAIL index.html has inline style"); fail++; }
console.log(`${files.length} files scanned, ${fail} violations`);
process.exit(fail ? 1 : 0);
