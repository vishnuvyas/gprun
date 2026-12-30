// Screenshots of every view: desktop (screens/) and phone-sized (screens/mobile/), each in the normal rendering and
// under Chrome's emulated achromatopsia (CDP Emulation.setEmulatedVisionDeficiency), plus dark and high-contrast themes
// and a plain CSS grayscale(1) filter run. Usage: node test/screens.mjs [desktop|mobile|all]
import fs from "node:fs"; import path from "node:path"; import { spawnSync } from "node:child_process";
import { launch, pw, BASE, here, sleep, setTheme, IDS } from "./lib.mjs";
const which = process.argv[2] || "all";
const SUB = process.env.SCREENS_SUBDIR || ""; // e.g. "real": screens/real/ and screens/real/mobile/
const OUT = path.join(here, "screens", SUB), MOUT = path.join(OUT, "mobile");
fs.mkdirSync(MOUT, { recursive: true });
const scrollTo = (sel) => `(() => { const e = document.querySelector(${JSON.stringify(sel)}); if (e) e.scrollIntoView({ block: "start" }); })()`;
const byText = (tag, text) => `(() => { const e = [...document.querySelectorAll(${JSON.stringify(tag)})].find((x) => x.textContent.trim() === ${JSON.stringify(text)}); if (e) e.scrollIntoView({ block: "start" }); })()`;
const play = async (p, state) => { await p.click("#preview-play"); await p.waitForFunction((s) => document.querySelector("#preview-state")?.textContent === s, state, { timeout: 15000 }); if (state === "RUNNING") await sleep(2200); };
const searchLog = async (p) => { await p.fill(".log-search", IDS.logTerm === "heartbeat" ? "needle" : IDS.logTerm); await p.waitForFunction(() => /Match 1 of/.test(document.querySelector(".log-count")?.textContent || ""), null, { timeout: 20000 }); await sleep(600); };
const VIEWS = (mobile) => [
  { id: "01", name: "dashboard-top", hash: "#/" },
  { id: "02", name: "dashboard-workers", hash: "#/", scroll: scrollTo("#workers-h") },
  { id: "03", name: "dashboard-queue", hash: "#/", scroll: scrollTo("#queue-h") },
  { id: "04", name: "worker-history", hash: `#/workers/${IDS.worker}`, scroll: mobile ? scrollTo("#history-h") : scrollTo("#history-h") },
  { id: "05", name: "queue-page2", hash: "#/jobs?size=25", before: async (p) => { await p.locator("button:has-text('Next page')").first().click(); await sleep(1200); }, scroll: scrollTo("main h1") },
  { id: "06", name: "job-metrics", hash: `#/jobs/${IDS.xss}`, scroll: byText("h2", "Metrics") },
  { id: "07", name: "log-search", hash: `#/jobs/${IDS.biglog}`, before: searchLog, scroll: scrollTo(mobile ? ".log-status" : ".log-viewer") },
  { id: "08", name: "preview-idle", hash: `#/jobs/${IDS.previewOk}`, scroll: scrollTo("#preview-h") },
  { id: "09", name: "preview-running", hash: `#/jobs/${IDS.previewOk}`, before: (p) => play(p, "RUNNING"), scroll: scrollTo("#preview-h") },
  { id: "10", name: "preview-failed", hash: `${IDS.stub ? "?stub=fail" : ""}#/jobs/${IDS.previewFail}`, before: (p) => play(p, "FAILED"), scroll: scrollTo("#preview-h") },
  { id: "11", name: "login", hash: "#/login" },
];
async function shoot(ctx, v, label, themes, outDir, { achro = true, gray = false } = {}) {
  const p = await ctx.newPage();
  await p.goto(`${BASE}/${v.hash}`); await p.waitForSelector("main h1"); await sleep(1500);
  const cdp = await ctx.newCDPSession(p);
  for (const theme of themes) {
    await setTheme(p, theme); await sleep(250);
    if (v.before) { try { await v.before(p); } catch (e) { console.log(`  warn ${v.name}: ${e.message.split("\n")[0]}`); } }
    if (v.scroll) { await p.evaluate(v.scroll); await sleep(500); }
    const base = `${v.id}-${v.name}-${label}-${theme}`;
    await p.screenshot({ path: path.join(outDir, `${base}.png`) });
    if (achro) { await cdp.send("Emulation.setEmulatedVisionDeficiency", { type: "achromatopsia" }); await sleep(150); await p.screenshot({ path: path.join(outDir, `${base}-achromatopsia.png`) }); await cdp.send("Emulation.setEmulatedVisionDeficiency", { type: "none" }); }
    if (gray) { await cdp.send("Emulation.setEmulatedVisionDeficiency", { type: "none" }); }
    // the log search / preview state only needs to be created once per page
    v = { ...v, before: null };
  }
  await p.close();
}
const b = await launch();
if (which === "desktop" || which === "all") {
  const ctx = await b.newContext({ viewport: { width: 1280, height: 860 }, deviceScaleFactor: 1 });
  for (const v of VIEWS(false)) await shoot(ctx, v, "desktop", ["light"], OUT);
  for (const v of VIEWS(false).filter((x) => ["01", "03", "07"].includes(x.id))) await shoot(ctx, v, "desktop", ["dark"], OUT);
  for (const v of VIEWS(false).filter((x) => ["01", "07"].includes(x.id))) await shoot(ctx, v, "desktop", ["hc"], OUT, { achro: false });
  await ctx.close();
  // pure CSS grayscale(1) filter run (bypassCSP only for this context so the filter style can be injected)
  const g = await b.newContext({ viewport: { width: 1280, height: 860 }, bypassCSP: true });
  for (const id of ["01", "03", "07"]) {
    const v = VIEWS(false).find((x) => x.id === id); const p = await g.newPage();
    await p.goto(`${BASE}/${v.hash}`); await p.waitForSelector("main h1"); await sleep(1500);
    await p.addStyleTag({ content: "html { filter: grayscale(1) !important; }" });
    if (v.before) await v.before(p); if (v.scroll) { await p.evaluate(v.scroll); await sleep(400); }
    await p.screenshot({ path: path.join(OUT, `${v.id}-${v.name}-desktop-light-grayfilter.png`) }); await p.close();
  }
  await g.close();
}
if (which === "mobile" || which === "all") {
  const phones = { iphone14: { ...pw.devices["iPhone 14"], viewport: { width: 390, height: 844 } }, pixel7: { ...pw.devices["Pixel 7"], viewport: { width: 412, height: 915 } }, w320: { viewport: { width: 320, height: 640 }, deviceScaleFactor: 2, isMobile: true, hasTouch: true, userAgent: pw.devices["Pixel 7"].userAgent } };
  for (const [label, dev] of Object.entries(phones)) {
    const ctx = await b.newContext({ ...dev, deviceScaleFactor: 2 });
    const subset = label === "iphone14" ? VIEWS(true) : VIEWS(true).filter((x) => ["01", "03", "07", "09"].includes(x.id));
    for (const v of subset) await shoot(ctx, v, label, ["light"], MOUT);
    if (label === "iphone14") {
      for (const v of VIEWS(true).filter((x) => ["01", "02", "07"].includes(x.id))) await shoot(ctx, v, label, ["dark"], MOUT);
      for (const v of VIEWS(true).filter((x) => ["01", "09"].includes(x.id))) await shoot(ctx, v, label, ["hc"], MOUT, { achro: false });
    }
    await ctx.close();
  }
}
await b.close();
const dirs = [OUT, MOUT].filter((d) => fs.readdirSync(d).some((f) => f.endsWith(".png")));
const r = spawnSync("python3", [path.join(here, "optimize-pngs.py"), ...dirs], { encoding: "utf8" }); console.log(r.stdout.split("\n").slice(-3).join("\n"), r.stderr);
