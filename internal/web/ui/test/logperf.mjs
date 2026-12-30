// Log viewer performance + behaviour on the 200,000-line fixture, live-tail stability, XSS inertness, CSP.
// Usage: node test/logperf.mjs   (fixture server must be running; prints a table of numbers; exit 1 on failed assertions)
import { launch, BASE, watchConsole, sleep, IDS } from "./lib.mjs";
const b = await launch(); const ctx = await b.newContext({ viewport: { width: 1280, height: 900 } }); const p = await ctx.newPage();
const logs = []; watchConsole(p, logs); let dialogs = 0; p.on("dialog", (d) => { dialogs++; d.dismiss(); });
let fail = 0; const rows = [];
const ok = (c, m) => { if (!c) { fail++; console.log("FAIL " + m); } else console.log("ok   " + m); };
const nodes = () => p.evaluate(() => document.querySelectorAll("*").length);
const ms = (v) => `${v.toFixed(0)} ms`;
const timeIt = async (label, fn) => { const t = performance.now(); await fn(); const d = performance.now() - t; rows.push([label, ms(d)]); return d; };

// ---- first paint
await p.goto(`${BASE}/#/`); await sleep(800);
const tNav = performance.now();
await p.evaluate((ID) => { location.hash = ID; }, `#/jobs/${IDS.biglog}`);
await p.waitForFunction(() => document.querySelector(".log-row:not(.placeholder)"));
rows.push(["time to first painted log line (200,000-line log, hash navigation to rows visible)", ms(performance.now() - tNav)]);
rows.push(["viewer-internal first chunk fetch + paint", (await p.getAttribute(".log-viewer", "data-first-paint-ms")) + " ms"]);
const base = await nodes(); rows.push(["DOM nodes on the job page after first paint", String(base)]);
ok(Math.abs(Number(await p.getAttribute(".log-viewer", "data-total")) - IDS.bigTotal) < 100, `viewer knows total_lines ~ ${IDS.bigTotal}`);

// ---- scrolling: jump around the log, measure time until the target rows are real text
const jump = async (frac) => {
  const t = performance.now();
  const seq = await p.evaluate((f) => { const s = document.querySelector(".log-scroller"); s.scrollTop = f * (s.scrollHeight - s.clientHeight); return Math.floor(s.scrollTop / 20); }, frac);
  await p.waitForFunction((sq) => { const rs = [...document.querySelectorAll(".log-row")]; const near = rs.some((x) => Math.abs(Number(x.dataset.seq) - sq) < 30); return near && !document.querySelector(".log-row.placeholder"); }, seq, { timeout: 15000 });
  return performance.now() - t;
};
const jumps = []; for (const f of [0.5, 0.9, 0.25, 0.75, 0.01, 1, 0.33, 0.66]) jumps.push(await jump(f));
rows.push(["scroll jump to random position until text is painted (median of 8)", ms(jumps.sort((a, c) => a - c)[4])], ["scroll jump (max)", ms(Math.max(...jumps))]);
const afterScroll = await nodes(); rows.push(["DOM nodes after 8 jumps", String(afterScroll)]);
ok(afterScroll < base + 400, "DOM node count stays bounded while scrolling 200k lines");
const rendered = Number(await p.getAttribute(".log-viewer", "data-rendered")); ok(rendered < 120, `rendered rows bounded (${rendered})`);
// smooth wheel scrolling frame check
const fr = await p.evaluate(async () => { const s = document.querySelector(".log-scroller"); s.scrollTop = 0; const t0 = performance.now(); let frames = 0, worst = 0, last = t0; await new Promise((res) => { const step = () => { frames++; const n = performance.now(); worst = Math.max(worst, n - last); last = n; s.scrollTop += 400; if (n - t0 < 1500) requestAnimationFrame(step); else res(); }; requestAnimationFrame(step); }); return { frames, worst }; });
rows.push(["programmatic fast scroll 1.5 s: frames / worst frame gap", `${fr.frames} / ${fr.worst.toFixed(0)} ms`]);

// ---- search (server side for >20k lines)
async function search(label, text, { regex = false, cs = false, only = false } = {}) {
  await p.evaluate(() => { document.querySelector(".log-search").value = ""; document.querySelector(".log-search").dispatchEvent(new Event("input", { bubbles: true })); });
  await sleep(300);
  await p.evaluate(({ r, c, o }) => { const d = document.querySelector(".log-opts"); d.open = true; const set = (txt, v) => { const l = [...d.querySelectorAll("label.check")].find((x) => x.textContent.startsWith(txt)); const i = l.querySelector("input"); if (i.checked !== v) i.click(); }; set("Regular", r); set("Match case", c); set("Show only", o); }, { r: regex, c: cs, o: only });
  await sleep(300);
  const t = performance.now();
  await p.fill(".log-search", text);
  await p.waitForFunction(() => /Match \d+ of|No matches|Invalid/.test(document.querySelector(".log-count").textContent), null, { timeout: 30000 });
  const d = performance.now() - t; const c = await p.textContent(".log-count"); rows.push([`search ${label}: ${JSON.stringify(text)}`, `${ms(d)} (${c.trim()})`]); return c;
}
await p.evaluate(() => { document.querySelector(".log-scroller").scrollTop = 0; }); await sleep(500);
let c = await search("plain, 390 matches", "needle"); ok(new RegExp(`Match 1 of ${IDS.needles}`).test(c), `plain search finds ${IDS.needles} 'needle' lines`);
const d1 = await timeIt("next match", async () => { await p.click(".nav-btn >> text=Next match"); await p.waitForFunction((n) => new RegExp(`Match 2 of ${n}`).test(document.querySelector(".log-count").textContent), IDS.needles); });
await timeIt("previous match", async () => { await p.click(".nav-btn >> text=Previous match"); await p.waitForFunction((n) => new RegExp(`Match 1 of ${n}`).test(document.querySelector(".log-count").textContent), IDS.needles); });
ok(await p.evaluate(() => document.querySelectorAll(".log-row.is-cur mark").length > 0), "current match row outlined and its text marked");
c = await search("no match (full server scan)", "zzqqxx"); ok(/No matches/.test(c), "no-match search reports 'No matches'");
c = await search("regex", "needle|ERROR.*haystack", { regex: true }); ok(/of \d+/.test(c), "regex search works");
c = await search("regex invalid", "(", { regex: true }); ok(/Invalid regular expression|No matches/.test(c), "invalid regex is reported in text, no crash");
c = await search("case-sensitive", "NEEDLE", { cs: true }); ok(/No matches/.test(c), "case-sensitive search for NEEDLE finds nothing");
c = await search("only matching + 2 context", "needle", { only: true });
ok(Number(await p.getAttribute(".log-viewer", "data-rendered")) > 0 && /Showing .* of /.test(await p.textContent(".log-status")), "only-matching view with context: " + (await p.textContent(".log-status")).slice(0, 90));
const gaps = await p.evaluate(() => document.querySelectorAll(".log-row.gap").length); ok(gaps > 0, "non-adjacent context groups are separated (dashed rule)");
await p.evaluate(() => { const s = document.querySelector(".log-search"); s.value = ""; s.dispatchEvent(new Event("input", { bubbles: true })); }); await sleep(500);
const afterSearch = await nodes(); ok(afterSearch < base + 400, `DOM nodes bounded after searches (${afterSearch})`);

// ---- live tail: user scrolls up -> no jumping
await p.goto(`${BASE}/#/jobs/${IDS.livetail}`); await sleep(2500);
ok((await p.getAttribute("button[aria-pressed]:has-text('Follow tail')", "aria-pressed")) === "true", "running job: Follow tail starts on");
const before1 = await p.evaluate(() => document.querySelector(".log-scroller").scrollTop);
await p.evaluate(() => document.querySelector("#log").scrollIntoView());
const box = await p.locator(".log-scroller").boundingBox(); await p.mouse.move(box.x + 200, box.y + 100);
await p.mouse.wheel(0, -900); await sleep(600);
ok((await p.getAttribute("button:has-text('Follow tail')", "aria-pressed")) === "false", "scrolling up turns Follow tail off");
const snap = () => p.evaluate(() => ({ top: document.querySelector(".log-scroller").scrollTop, first: document.querySelector(".log-row")?.dataset.seq, total: document.querySelector(".log-viewer").dataset.total }));
const s1 = await snap(); await sleep(4000); const s2 = await snap();
ok(s1.top === s2.top && s1.first === s2.first, `while scrolled up, 4 s of live lines (${s2.total - s1.total} new) did not move the view (scrollTop ${s1.top} -> ${s2.top}, first seq ${s1.first} -> ${s2.first})`);
ok(Number(s2.total) > Number(s1.total), "new live lines arrived while scrolled up");
ok(/new lines below/.test(await p.textContent(".log-status")), "status says how many new lines are below");
await p.focus(".log-scroller"); await p.keyboard.press("End"); await sleep(1500);
ok((await p.getAttribute("button:has-text('Follow tail')", "aria-pressed")) === "true", "End key at the bottom re-enables follow");
const s3 = await snap(); await sleep(1500); const s4 = await snap(); ok(Number(s4.total) > Number(s3.total), "following: view stays at the tail as lines arrive");

// ---- XSS inertness
await p.goto(`${BASE}/#/jobs/${IDS.xss}`); await sleep(2500);
const xss = await p.evaluate(() => ({ imgs: document.querySelectorAll("main img, .log-row img").length, scripts: document.querySelectorAll("main script").length, svgs: document.querySelectorAll(".log-row svg").length, injected: document.getElementById("injected") !== null, iframes: document.querySelectorAll("iframe").length, anchors: document.querySelectorAll(".log-row a").length, hasText: [...document.querySelectorAll(".log-row .txt")].some((e) => /<img src=x onerror=alert\(1\)>|<script>alert|<svg onload|<iframe|<h1 id="injected">/.test(e.textContent)), h1: document.querySelector("h1").textContent }));
ok(xss.imgs === 0 && xss.scripts === 0 && xss.svgs === 0 && !xss.injected && xss.iframes === 0 && xss.anchors === 0, "XSS payload lines created no img/script/svg/iframe/a/#injected elements");
ok(xss.hasText, "payload text is visible verbatim as inert text in the log");
ok(xss.h1 === IDS.xssName, "job name with HTML is shown as text in the heading");
await p.goto(`${BASE}/#/jobs`); await sleep(1500);
ok(dialogs === 0, "no alert() dialog fired");
// ---- CSP
const hdr = await p.evaluate(async () => { const r = await fetch("/"); return { csp: r.headers.get("content-security-policy"), coop: r.headers.get("cross-origin-opener-policy"), coep: r.headers.get("cross-origin-embedder-policy") }; });
ok(/default-src 'self'/.test(hdr.csp) && hdr.coop === "same-origin" && hdr.coep === "require-corp", "CSP/COOP/COEP headers are active during the tests");
ok(await p.evaluate(() => window.crossOriginIsolated === true), "page is crossOriginIsolated (SharedArrayBuffer available for stream C)");
const cspErr = logs.filter((l) => /Content.Security|CSP|Refused to/i.test(l)); ok(cspErr.length === 0, `no CSP violations in the console (${logs.length} console warnings/errors total${logs.length ? ": " + logs.slice(0, 3).join(" | ") : ""})`);

console.log("\n| measurement | result |\n|---|---|"); for (const r of rows) console.log(`| ${r[0]} | ${r[1]} |`);
console.log(fail ? `\nlogperf: ${fail} failure(s)` : "\nlogperf: all assertions passed");
await b.close(); process.exit(fail ? 1 : 0);
