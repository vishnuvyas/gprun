// Shared helpers for the UI test scripts. Playwright-core and axe-core are installed in a SCRATCH dir outside the repo:
//   UI_TEST_SCRATCH=/some/dir  (npm i playwright-core axe-core there). Default: $TMPDIR/scratch.
import { createRequire } from "node:module";
import path from "node:path";
import os from "node:os";
import { fileURLToPath } from "node:url";

export const here = path.dirname(fileURLToPath(import.meta.url));
export const scratch = process.env.UI_TEST_SCRATCH || path.join(process.env.TMPDIR || os.tmpdir(), "scratch");
const req = createRequire(path.join(scratch, "x.js"));
export const pw = req("playwright-core");
export const axeSource = () => req("fs").readFileSync(req.resolve("axe-core/axe.min.js"), "utf8");
export const BASE = process.env.UI_BASE || "http://127.0.0.1:8099";
export const CHROME = process.env.CHROME || "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome";

export async function launch(extra = {}) {
  return pw.chromium.launch({ executablePath: CHROME, headless: true, args: ["--force-color-profile=srgb"], ...extra });
}
export function watchConsole(page, sink) {
  page.on("console", (m) => { if (["error", "warning"].includes(m.type())) sink.push(`${m.type()}: ${m.text()}`); });
  page.on("pageerror", (e) => sink.push(`pageerror: ${e.message}`));
}
export const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
export async function waitIdle(page, sel = "main h1") { await page.waitForSelector(sel); await sleep(500); }
export async function setTheme(page, theme) {
  await page.evaluate((t) => { localStorage.setItem("gpurun.theme", t); document.documentElement.setAttribute("data-theme", t === "system" ? "light" : t); }, theme);
}
export async function vision(page, kind) {
  const c = await page.context().newCDPSession(page);
  await c.send("Emulation.setEmulatedVisionDeficiency", { type: kind });
  return c;
}
