// Preview end to end against a REAL server: UI_BASE + UI_TOKEN (see README). Takes the GPU: hold the GPU lock.
// For each named job: open its page, press Play, wait for a final state, print state/text/log tail/outputs, then check that the
// preview issued only GETs and changed nothing on the server (job counts, the job's events_total and status).
// Usage: node preview-real.mjs [name,name,...]   (names of jobs found through the API; default: the whole list below)
import { launch, BASE, TOKEN, watchConsole, sleep } from "./lib.mjs";
if (!TOKEN) { console.log("needs UI_TOKEN"); process.exit(2); }
const api = async (p) => (await fetch(`${BASE}/api/v1${p}`, { headers: { Authorization: `Bearer ${TOKEN}` } })).json();
const CASES = {
  "vecscale-real": { expect: "FINISHED", outputs: ["result.f32", "summary.json"] },
  "matmul-real": { expect: "FINISHED" },
  "mlp-real": { expect: "FINISHED" },
  "nbody-real": { expect: "FINISHED" },
  "preview-target": { expect: "FINISHED", note: "CPU-only guest, 40 s of ticks (finished job)" },
  "preview-target2": { expect: "STOPPED", note: "a still-running job: Play, then Stop after 4 s (events of a running job grow by themselves, so only its status is compared)" },
  "ckpt-real": { expect: "FINISHED" },
  "failing-shader-real": { expect: "FAILED", text: /gpu .* failed|shader|WGSL/i },
  "input-too-big": { expect: "FAILED", text: /above the preview cap|256/i },
  "pkg-gone": { expect: "UNAVAILABLE", text: /no longer in the server's store/ },
};
const want = (process.argv[2] || Object.keys(CASES).join(",")).split(",");
const b = await launch(); let fail = 0;
for (const name of want) {
  const c = CASES[name] || { expect: "FINISHED" };
  const j = (await api(`/jobs?status=all&q=${encodeURIComponent(name)}&limit=1`)).items[0];
  if (!j) { console.log(`FAIL ${name}: no such job`); fail++; continue; }
  const before = { all: (await api("/jobs?status=all&limit=1")).total, ev: (await api(`/jobs/${j.id}`)).events_total, st: j.status };
  const ctx = await b.newContext({ viewport: { width: 1280, height: 900 } }); const p = await ctx.newPage(); const logs = []; watchConsole(p, logs);
  const reqs = []; p.on("request", (r) => reqs.push(`${r.method()} ${new URL(r.url()).pathname}`));
  await p.goto(`${BASE}/#/jobs/${j.id}`); await p.waitForSelector("#preview-h"); await sleep(1500);
  let line;
  if (c.expect === "UNAVAILABLE") {
    const t = await p.textContent("#preview"); const ok = c.text.test(t) && (await p.locator("#preview-play").count()) === 0;
    line = `${ok ? "ok  " : "FAIL"} ${name}: ${t.replace(/\s+/g, " ").slice(0, 230)}`; if (!ok) fail++; console.log(line); await ctx.close(); continue;
  }
  const t0 = Date.now(); await p.click("#preview-play");
  const final = /^(FINISHED|FAILED|STOPPED)$/;
  let st = ""; const stop = name === "preview-target2";
  if (stop) { await p.waitForFunction(() => document.querySelector("#preview-state")?.textContent === "RUNNING", null, { timeout: 60000 }); await sleep(4000); const s0 = Date.now(); await p.click("#preview-stop"); await p.waitForFunction(() => /^(STOPPED|FINISHED|FAILED)$/.test(document.querySelector("#preview-state")?.textContent), null, { timeout: 15000 }); console.log(`     Stop took ${Date.now() - s0} ms`); }
  try { await p.waitForFunction(() => /^(FINISHED|FAILED|STOPPED)$/.test(document.querySelector("#preview-state")?.textContent), null, { timeout: 120000 }); } catch { /* reported below */ }
  st = await p.textContent("#preview-state"); const text = await p.textContent("#preview-text"); const dur = ((Date.now() - t0) / 1000).toFixed(1);
  const logTail = (await p.$$eval("#preview-log .log-row .txt", (e) => e.map((x) => x.textContent))).slice(-4);
  const outs = await p.$$eval("#preview-outputs a", (e) => e.map((x) => x.textContent.replace("Download ", "")));
  const prog = await p.textContent("#preview-progress");
  const after = { all: (await api("/jobs?status=all&limit=1")).total, ev: (await api(`/jobs/${j.id}`)).events_total, st: (await api(`/jobs/${j.id}`)).job.status };
  const nonGet = reqs.filter((r) => !r.startsWith("GET") && !r.startsWith("POST /login"));
  const exp = stop ? "STOPPED" : c.expect;
  const issues = [];
  if (st !== exp) issues.push(`state ${st}, expected ${exp}`);
  if (c.text && !c.text.test(text)) issues.push(`text ${JSON.stringify(text)} does not match ${c.text}`);
  if (c.outputs && !c.outputs.every((o) => outs.some((x) => x.endsWith(o)))) issues.push(`outputs ${outs}`);
  if (nonGet.length) issues.push(`non-GET requests: ${nonGet.join(",")}`);
  if (before.all !== after.all || (before.st === "succeeded" || before.st === "failed" ? before.ev !== after.ev : false) || before.st !== after.st) issues.push(`server state changed: ${JSON.stringify(before)} -> ${JSON.stringify(after)}`);
  if (!(await p.evaluate(() => self.crossOriginIsolated))) issues.push("not crossOriginIsolated");
  if (logs.length) issues.push("console: " + logs.slice(0, 3).join(" | "));
  console.log(`${issues.length ? "FAIL" : "ok  "} ${name}: ${st} in ${dur}s; ${text.slice(0, 160)}; ${prog}; outputs [${outs}]; log tail ${JSON.stringify(logTail.map((x) => x.slice(0, 80)))}${issues.length ? "\n     " + issues.join("\n     ") : ""}`);
  fail += issues.length ? 1 : 0; await ctx.close();
}
await b.close(); console.log(fail ? `preview-real: ${fail} failure(s)` : "preview-real: all passed"); process.exit(fail ? 1 : 0);
