// Server CPU/RSS with 5 browser tabs open on live pages for 60 s (needs UI_SERVER_PID, UI_BASE, UI_TOKEN).
import { execSync } from "node:child_process";
import { launch, BASE, sleep, IDS } from "./lib.mjs";
const pid = process.env.UI_SERVER_PID; if (!pid) { console.log("needs UI_SERVER_PID"); process.exit(2); }
const cpuSec = () => { const t = execSync(`ps -o time= -p ${pid}`).toString().trim(); const [m, s] = t.split(":"); return Number(m) * 60 + Number(s); };
const rssMiB = () => Number(execSync(`ps -o rss= -p ${pid}`).toString()) / 1024;
async function window(label, secs) {
  const c0 = cpuSec(), t0 = Date.now(); const rs = []; 
  while ((Date.now() - t0) / 1000 < secs) { await sleep(5000); rs.push(rssMiB()); }
  const wall = (Date.now() - t0) / 1000; console.log(`${label}: CPU ${(cpuSec() - c0).toFixed(2)} s over ${wall.toFixed(0)} s = ${(100 * (cpuSec() - c0) / wall).toFixed(1)} % of one core; RSS ${Math.min(...rs).toFixed(0)}-${Math.max(...rs).toFixed(0)} MiB`);
}
await window("baseline, no browser", 20);
const b = await launch(); const pages = [];
for (const h of ["#/", "#/jobs", `#/workers/${IDS.worker}`, `#/jobs/${IDS.livetail}`, "#/"]) { const ctx = await b.newContext({ viewport: { width: 1280, height: 800 } }); const p = await ctx.newPage(); await p.goto(`${BASE}/${h}`); pages.push(p); }
await sleep(3000);
console.log("tabs:", (await Promise.all(pages.map((p) => p.textContent("#live-status")))).join(" | "));
await window("5 tabs open (dashboard x2, queue, worker, running job's log tail)", 60);
await b.close(); await sleep(3000); await window("after closing the tabs", 15);
