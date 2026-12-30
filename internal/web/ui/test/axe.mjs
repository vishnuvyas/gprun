// axe-core on every view in light, dark and high-contrast themes (and with the help dialog open).
// Fails on any serious/critical violation. Usage: node test/axe.mjs
import { launch, axeSource, BASE, watchConsole, sleep, setTheme } from "./lib.mjs";
import { VIEWS } from "./views.mjs";
const b = await launch(); const src = axeSource();
let bad = 0, total = 0; const summary = [];
for (const theme of ["light", "dark", "hc"]) {
  for (const v of VIEWS) {
    const ctx = await b.newContext({ viewport: { width: 1280, height: 900 } }); const p = await ctx.newPage(); const logs = []; watchConsole(p, logs);
    await p.goto(`${BASE}/${v.hash.startsWith("?") ? v.hash : v.hash}`); await p.waitForSelector("main h1"); await sleep(1200);
    await setTheme(p, theme);
    await p.click("#pause-live");
    if (v.before) await v.before(p);
    await sleep(500);
    await p.evaluate(src);
    const res = await p.evaluate(async () => { const r = await axe.run(document, { runOnly: { type: "tag", values: ["wcag2a", "wcag2aa", "wcag21a", "wcag21aa", "wcag22aa", "best-practice"] } }); return r.violations.map((x) => ({ id: x.id, impact: x.impact, n: x.nodes.length, help: x.help, targets: x.nodes.slice(0, 3).map((n) => n.target.join(" ")) })); });
    const serious = res.filter((x) => ["serious", "critical"].includes(x.impact));
    total++; bad += serious.length;
    summary.push(`${theme.padEnd(5)} ${v.name.padEnd(16)} serious/critical=${serious.length} other=${res.length - serious.length}`);
    for (const x of res) console.log(`  [${theme}/${v.name}] ${x.impact} ${x.id}: ${x.help} (${x.n}) ${x.targets.join(" | ")}`);
    if (logs.length) console.log(`  console [${theme}/${v.name}]:`, logs.join("; "));
    await ctx.close();
  }
}
// help dialog open
{
  const ctx = await b.newContext({ viewport: { width: 1280, height: 900 } }); const p = await ctx.newPage();
  await p.goto(`${BASE}/#/`); await p.waitForSelector("main h1"); await sleep(1000); await p.click("#help-btn"); await p.evaluate(src);
  const res = await p.evaluate(async () => (await axe.run(document)).violations.filter((x) => ["serious", "critical"].includes(x.impact)).map((x) => x.id));
  summary.push(`help dialog serious/critical=${res.length}`); bad += res.length; await ctx.close();
}
// empty / error states (real server only: UI_EMPTY_BASE = a fresh server, UI_EMPTY_TOKEN its view token)
if (process.env.UI_EMPTY_BASE) {
  for (const [name, hash, route] of [["empty-dashboard", "#/"], ["empty-queue", "#/jobs"], ["error-500", "#/", true], ["not-found-job", "#/jobs/nope", false]]) for (const theme of ["light", "dark", "hc"]) {
    const base = name.startsWith("empty") ? process.env.UI_EMPTY_BASE : BASE;
    const ctx = await b.newContext({ viewport: { width: 1280, height: 900 } }); const p = await ctx.newPage();
    if (name.startsWith("empty")) { await ctx.request.post(`${base}/login`, { data: { token: process.env.UI_EMPTY_TOKEN } }); }
    if (route) await p.route("**/api/v1/{summary,workers,jobs,jobs?*}", (r) => r.fulfill({ status: 500, contentType: "application/json", body: JSON.stringify({ error: { code: "internal", message: "internal error" } }) }));
    await p.goto(`${base}/${hash}`); await p.waitForSelector("main h1"); await sleep(1500); await setTheme(p, theme); await p.click("#pause-live"); await sleep(300); await p.evaluate(src);
    const res = await p.evaluate(async () => (await axe.run(document, { runOnly: { type: "tag", values: ["wcag2a", "wcag2aa", "wcag21a", "wcag21aa", "wcag22aa", "best-practice"] } })).violations.filter((x) => ["serious", "critical"].includes(x.impact)).map((x) => x.id + " " + x.nodes[0].target.join(" ")));
    summary.push(`${theme.padEnd(5)} ${name.padEnd(16)} serious/critical=${res.length} ${res.join("; ")}`); bad += res.length; total++; await ctx.close();
  }
}
console.log(summary.join("\n")); console.log(bad ? `FAIL: ${bad} serious/critical violations` : `axe: ${total} view/theme combinations, zero serious/critical violations`);
await b.close(); process.exit(bad ? 1 : 0);
