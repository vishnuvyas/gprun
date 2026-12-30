// Screenshots of error / empty / offline / draining states, normal + emulated achromatopsia, desktop and iPhone 14.
// UI_BASE/UI_TOKEN = the busy demo server (offline + draining workers); UI_EMPTY_BASE/UI_EMPTY_TOKEN = a fresh server with no workers and no jobs.
// Output: screens/<SCREENS_SUBDIR>/states/NN-name-{desktop,iphone14}[-achromatopsia].png
import fs from "node:fs"; import path from "node:path";
import { pw, CHROME, here, BASE, TOKEN, sleep, loginContext } from "./lib.mjs";
const OUT = path.join(here, "screens", process.env.SCREENS_SUBDIR || "real", "states"); fs.mkdirSync(OUT, { recursive: true });
const EMPTY = process.env.UI_EMPTY_BASE, ETOK = process.env.UI_EMPTY_TOKEN || TOKEN;
const b = await pw.chromium.launch({ executablePath: CHROME, headless: true, args: ["--force-color-profile=srgb"] });
const devs = { desktop: { viewport: { width: 1280, height: 800 } }, iphone14: { ...pw.devices["iPhone 14"], viewport: { width: 390, height: 844 } } };
const cases = [
  { n: "01-empty-dashboard", base: EMPTY, tok: ETOK, hash: "#/" },
  { n: "02-empty-queue", base: EMPTY, tok: ETOK, hash: "#/jobs" },
  { n: "03-offline-draining-workers", hash: "#/", scroll: "#workers-h" },
  { n: "04-server-error-500", hash: "#/", route: (r) => r.fulfill({ status: 500, contentType: "application/json", body: JSON.stringify({ error: { code: "internal", message: "internal error (simulated)" } }) }) },
  { n: "05-server-unreachable", hash: "#/", route: (r) => r.abort("connectionrefused"), afterLoad: true },
  { n: "06-job-not-found", hash: "#/jobs/20200101-000000-nothere" },
  { n: "07-worker-not-found", hash: "#/workers/nosuchworker" },
];
for (const c of cases) for (const [dn, dev] of Object.entries(devs)) {
  const base = c.base || BASE; if (!base) continue;
  const ctx = await b.newContext({ ...dev, deviceScaleFactor: dn === "desktop" ? 1 : 2 });
  const r = await ctx.request.post(`${base}/login`, { data: { token: c.tok || TOKEN } }); if (r.status() !== 204) throw new Error("login " + r.status());
  const p = await ctx.newPage();
  if (c.route && !c.afterLoad) await p.route("**/api/v1/{summary,workers,jobs,jobs?*}", c.route);
  await p.goto(`${base}/${c.hash}`); await p.waitForSelector("main h1", { timeout: 15000 }).catch(() => {}); await sleep(2500);
  if (c.route && c.afterLoad) { await p.route("**/api/v1/**", c.route); await p.reload(); await sleep(1500); await p.evaluate(() => { /* trigger a poll */ }); await sleep(9000); }
  if (c.scroll) { await p.evaluate((s) => document.querySelector(s)?.scrollIntoView(), c.scroll); await sleep(300); }
  const f = path.join(OUT, `${c.n}-${dn}`);
  await p.screenshot({ path: `${f}.png` });
  const cdp = await ctx.newCDPSession(p); await cdp.send("Emulation.setEmulatedVisionDeficiency", { type: "achromatopsia" }); await sleep(150);
  await p.screenshot({ path: `${f}-achromatopsia.png` });
  console.log(`${c.n} ${dn}: ${JSON.stringify((await p.textContent("main")).replace(/\s+/g, " ").slice(0, 140))}`);
  await ctx.close();
}
await b.close();
