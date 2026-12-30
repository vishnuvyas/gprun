// Login / logout / expired session / server restart / server down against a REAL server (UI_BASE, UI_TOKEN).
// UI_RESTART_CMD: shell command that restarts the server with the same data dir (new process = new signing key = sessions invalid).
// UI_STOP_CMD / UI_START_CMD (optional): stop / start the server, for the "unreachable" banner test.
import { execSync } from "node:child_process";
import { launch, BASE, TOKEN, watchConsole, sleep, pw, CHROME } from "./lib.mjs";
// own browser without the auto-login wrapper of launch()
const b = await pw.chromium.launch({ executablePath: CHROME, headless: true, args: ["--force-color-profile=srgb"] });
let fail = 0; const ok = (c, m) => { console.log(`${c ? "ok  " : "FAIL"} ${m}`); if (!c) fail++; };
const hash = (p) => p.evaluate(() => location.hash);
const ctx = await b.newContext({ viewport: { width: 1280, height: 900 } }); const p = await ctx.newPage(); const logs = []; watchConsole(p, logs);
// 1. not logged in: login view, no API noise
await p.goto(`${BASE}/`); await sleep(1500);
ok((await hash(p)) === "#/login", "unauthenticated visit lands on #/login");
ok(logs.length === 0, `no console errors / 401 noise on the first load (${logs.join(" | ")})`);
ok(/OFF/.test(await p.textContent("#live-status")), "live status says updates are off while logged out: " + (await p.textContent("#live-status")));
ok((await p.locator("button:has-text('Log out')").isVisible()) === false, "no Log out button while logged out");
await p.goto(`${BASE}/#/jobs`); await sleep(1000); ok((await hash(p)) === "#/login", "deep link #/jobs while logged out -> login");
// 2. wrong token
await p.fill("#token", "wrong-token"); await p.click("button[type=submit]"); await sleep(800);
ok(/invalid|credential|Login failed/i.test(await p.textContent("main")), "wrong token shows an error message: " + (await p.textContent("main .error-note").catch(() => "?")));
// 3. right token
await p.fill("#token", TOKEN); await p.click("button[type=submit]"); await p.waitForSelector("#workers-h, h1:has-text('Dashboard')"); await sleep(2000);
ok((await hash(p)) === "#/", "login ok -> dashboard");
ok(/connected/.test(await p.textContent("#live-status")), "SSE connected: " + (await p.textContent("#live-status")));
ok(await p.locator("button:has-text('Log out')").isVisible(), "Log out button visible when logged in");
const cookies = await ctx.cookies(); const ck = cookies.find((c) => c.name.endsWith("gpurun_session"));
ok(ck && ck.httpOnly && ck.sameSite === "Strict", `session cookie HttpOnly + SameSite=Strict (${ck?.name}, secure=${ck?.secure})`);
// a second tab shares the session
const p2 = await ctx.newPage(); await p2.goto(`${BASE}/#/jobs`); await sleep(1500); ok((await p2.textContent("main h1")).startsWith("Queue"), "second tab: logged in without a new login"); await p2.close();
// 4. restart: signing key changes -> session gone -> UI goes to login by itself
execSync(process.env.UI_RESTART_CMD, { stdio: "ignore" });
let t0 = Date.now(); while (Date.now() - t0 < 40000 && (await hash(p)) !== "#/login") await sleep(500);
ok((await hash(p)) === "#/login", `after a server restart the open page is sent to login (${((Date.now() - t0) / 1000).toFixed(1)} s)`);
await sleep(1500);
const before = logs.length;
ok(/OFF/.test(await p.textContent("#live-status")), "live updates stopped on the login view");
await p.fill("#token", TOKEN); await p.click("button[type=submit]"); await sleep(3000);
ok((await hash(p)) === "#/" && /connected/.test(await p.textContent("#live-status")), "login again works and live updates reconnect");
// 5. logout
await p.click("button:has-text('Log out')"); await sleep(1500);
ok((await hash(p)) === "#/login", "Log out -> login view");
await p.reload(); await sleep(1200); ok((await hash(p)) === "#/login", "after logout a reload stays on login (cookie cleared)");
// 6. server down banner + recovery
if (process.env.UI_STOP_CMD) {
  await p.fill("#token", TOKEN); await p.click("button[type=submit]"); await sleep(2500);
  execSync(process.env.UI_STOP_CMD, { stdio: "ignore" }); await sleep(12000);
  const txt = await p.textContent("main"); const st = await p.textContent("#live-status");
  ok(/disconnected|polling|retrying/.test(st), "live status shows the server is unreachable: " + st);
  await p.screenshot({ path: process.env.UI_DOWN_SHOT || "/tmp/down.png" });
  execSync(process.env.UI_START_CMD, { stdio: "ignore" }); await sleep(2000);
  // sessions are per process: after the restart the user is sent to login
  let t1 = Date.now(); while (Date.now() - t1 < 60000 && (await hash(p)) !== "#/login") await sleep(1000);
  ok((await hash(p)) === "#/login", `server back (new process): page recovers to the login view (${((Date.now() - t1) / 1000).toFixed(0)} s)`);
}
console.log(`console messages (info): ${logs.slice(before).join(" | ") || "none after restart"}`);
console.log(fail ? `flows: ${fail} failure(s)` : "flows: all passed"); await b.close(); process.exit(fail ? 1 : 0);
