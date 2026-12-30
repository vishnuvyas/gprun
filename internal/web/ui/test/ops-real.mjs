// Request limits, stalled SSE client, stream caps against a REAL server (UI_BASE, UI_TOKEN; optional UI_SERVER_PID for RSS/CPU).
import net from "node:net";
import { execSync } from "node:child_process";
import { BASE, TOKEN, sleep } from "./lib.mjs";
const u = new URL(BASE); const H = { Authorization: `Bearer ${TOKEN}` };
let fail = 0; const ok = (c, m) => { console.log(`${c ? "ok  " : "FAIL"} ${m}`); if (!c) fail++; };
const get = async (p, o = {}) => fetch(BASE + p, { headers: H, ...o });
const rss = () => process.env.UI_SERVER_PID ? Number(execSync(`ps -o rss= -p ${process.env.UI_SERVER_PID}`).toString()) / 1024 : NaN;
// 1. API limits and clamps
let r = await get("/api/v1/jobs?limit=100000&status=all"); let j = await r.json(); ok(r.status === 200 && j.items.length === Math.min(500, j.total), `limit=100000 is clamped to 500 (got ${j.items.length} of ${j.total})`);
r = await get("/api/v1/jobs?limit=abc"); ok(r.status === 400, `limit=abc -> ${r.status}`);
r = await get("/api/v1/jobs?sort=bogus"); ok(r.status === 400, `unknown sort -> ${r.status}`);
r = await get("/api/v1/jobs?cursor=garbage"); ok(r.status === 400, `garbage cursor -> ${r.status}`);
r = await get("/api/v1/jobs?q=" + "a".repeat(100000)); ok([400, 414, 431].includes(r.status), `100 KB query string -> ${r.status}`);
r = await fetch(BASE + "/api/v1/jobs", { method: "POST", headers: H, body: "{}" }); ok(r.status === 405, `POST to the API -> ${r.status}`);
r = await fetch(BASE + "/login", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ token: "x".repeat(2_000_000) }) }); ok([400, 401, 413].includes(r.status), `2 MB login body -> ${r.status}`);
const big = (await (await get("/api/v1/jobs?status=all&limit=1&q=noisy-training-log")).json()).items[0];
r = await get(`/api/v1/jobs/${big.id}/log?limit=1000000`); j = await r.json(); ok(r.status === 200 && j.lines.length <= 5000, `log limit clamped (${j.lines.length} lines)`);
r = await get(`/api/v1/jobs/${big.id}/log?q=${"(a+)+".repeat(200)}&regex=1`); ok(r.status === 400, `oversized regex -> ${r.status}`);
let t = Date.now(); r = await get(`/api/v1/jobs/${big.id}/log?q=${encodeURIComponent("(a*)*b")}&regex=1&limit=5000`); const dt = Date.now() - t; ok(r.status === 200 && dt < 5000, `catastrophic-backtracking regex is linear: ${dt} ms (RE2)`);
// 2. stream caps: 20 per address
const streams = []; let refused = 0;
for (let i = 0; i < 24; i++) { const res = await fetch(BASE + "/api/v1/stream", { headers: H }); if (res.status === 429) { refused++; await res.body?.cancel(); } else streams.push(res); }
ok(streams.length === 20 && refused === 4, `20 streams per client address, the rest refused with 429 (accepted ${streams.length}, refused ${refused})`);
for (const s of streams) await s.body.cancel();
await sleep(500);
// 3. a stalled SSE client (raw socket that never reads) must not block anything
// (a) a live-update stream whose client never reads; (b) a log tail of a 120k-line log whose client never reads: its writes DO block,
// so the server must drop it after the 30 s write stall instead of holding a goroutine and memory forever
const sock = net.connect(Number(u.port), u.hostname, () => {}); sock.setNoDelay(true); sock.pause(); await new Promise((res) => sock.on("connect", res));
sock.write(`GET /api/v1/jobs/${big.id}/log/stream?from=0 HTTP/1.1\r\nHost: ${u.host}\r\nAuthorization: Bearer ${TOKEN}\r\nAccept: text/event-stream\r\n\r\n`);
await sleep(500); const rss0 = rss();
const lat = []; for (let i = 0; i < 60; i++) { const s = Date.now(); const x = await get("/api/v1/summary"); await x.text(); lat.push(Date.now() - s); await sleep(250); }
lat.sort((a, c) => a - c); ok(lat[Math.floor(lat.length * 0.95)] < 200, `summary latency with a stalled stream client: median ${lat[30]} ms, p95 ${lat[57]} ms, max ${lat[59]} ms`);
ok(!isNaN(rss0) ? Math.abs(rss() - rss0) < 40 : true, `server RSS stable: ${rss0.toFixed(0)} -> ${rss().toFixed(0)} MiB`);
// 4. the same socket after the 30 s no-read window: dropped by the server
await sleep(35000); sock.resume(); const closed = await new Promise((res) => { let got = 0; sock.on("data", (d) => { got += d.length; }); sock.on("close", () => res(true)); sock.on("end", () => res(true)); setTimeout(() => res(false), 5000); });
ok(closed, "a log-tail client that never reads was disconnected by the server (stalled write)");
console.log(fail ? `ops: ${fail} failure(s)` : "ops: all passed"); process.exit(fail ? 1 : 0);
