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

// UI_TOKEN=<view token>: the scripts run against a REAL `gpurun serve` (scripts/demo-dashboard.sh prints URL and token):
// every context created through launch() is logged in first (POST /login, the cookie lands in the context). Without
// UI_TOKEN the fixture server (no auth) is assumed. UI_BASE selects the server (default the fixture on :8099).
export const TOKEN = process.env.UI_TOKEN || "";
export const REAL = TOKEN !== "";
export async function launch(extra = {}) {
  const b = await pw.chromium.launch({ executablePath: CHROME, headless: true, args: ["--force-color-profile=srgb"], ...extra });
  if (REAL) {
    const nc = b.newContext.bind(b);
    b.newContext = async (o) => { const c = await nc(o); await loginContext(c); return c; };
  }
  return b;
}
export async function loginContext(c, token = TOKEN) {
  const r = await c.request.post(`${BASE}/login`, { data: { token } });
  if (r.status() !== 204) throw new Error(`login failed: HTTP ${r.status()}`);
}
// Ids of the jobs/workers the scripts need. Fixture: constants. Real server: found through the API (names set by demo-dashboard.sh).
async function api(path) {
  const r = await fetch(`${BASE}/api/v1${path}`, { headers: { Authorization: `Bearer ${TOKEN}` } });
  if (!r.ok) throw new Error(`GET ${path}: ${r.status}`);
  return r.json();
}
async function discover() {
  if (!REAL) return { worker: "w-7f3a1c", workerName: "gpu-box-01", biglog: "job-biglog0", xss: "job-xss0000", livetail: "job-livetail", previewOk: "job-xss0000", previewFail: "job-xss0000", logTerm: "heartbeat", keyTerm: "heartbeat", needles: 390, bigTotal: 200000, xssName: "<img src=x onerror=alert(1)> xss-probe", stub: true };
  const find = async (q, status = "all") => (await api(`/jobs?status=${status}&q=${encodeURIComponent(q)}&limit=1`)).items[0]?.id;
  const ws = (await api("/workers")).items.sort((a, c) => (c.totals.succeeded + c.totals.failed) - (a.totals.succeeded + a.totals.failed));
  return {
    worker: ws[0].id, workerName: ws[0].name,
    biglog: await find("noisy-training-log"), xss: await find("onerror"), livetail: await find("long-running"),
    previewOk: (await find("preview-target")) || (await find("long-running")), previewFail: await find("failing-shader"),
    logTerm: "needle", keyTerm: "job_state", needles: 24, bigTotal: 120000, xssName: `<img src=x onerror=alert(1)> html & "quotes" name`, stub: false,
  };
}
export const IDS = await discover();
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
