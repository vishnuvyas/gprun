// Playwright driver for the preview runtime tests. Usage (see README.md):
//   PW_DIR=<scratch with playwright-core> node run.mjs [--only name,name] [--list]
// Needs: setup.sh done (OUT), bin/gpurun built, system Chrome. Run it under gpulock.sh (it uses WebGPU/Metal).
import os from 'node:os';
import fs from 'node:fs';
import path from 'node:path';
import { startServer, loadPlaywright, CHROME, OUT, native, treeRssMiB, findChromePid } from './lib.mjs';

const argv = process.argv.slice(2);
const only = argv.includes('--only') ? argv[argv.indexOf('--only') + 1].split(',') : null;
const PORT = Number(process.env.PREVIEW_PORT || 20000 + Math.floor(Math.random() * 20000)); // random: other agents' servers may own fixed ports
const BASE = `http://localhost:${PORT}`;
const MARKER = String(Date.now());
const extraArgs = (process.env.CHROME_ARGS || '').split(' ').filter(Boolean);

const results = [];
const tests = [];
const test = (name, fn, opts = {}) => tests.push({ name, fn, ...opts });
if (argv.includes('--list')) {
  // collected below
}

class Ctx {
  constructor(browser, name) {
    this.browser = browser;
    this.name = name;
    this.fails = [];
    this.notes = [];
  }
  ok(cond, msg) {
    if (!cond) this.fails.push(msg);
    return cond;
  }
  note(s) {
    this.notes.push(s);
    console.log(`    note: ${s}`);
  }
  async page(opts = {}) {
    const context = await this.browser.newContext();
    if (opts.init) await context.addInitScript(opts.init);
    const page = await context.newPage();
    page.on('pageerror', (e) => this.notes.push(`pageerror: ${e.message}`));
    page.on('console', (m) => {
      if (m.type() === 'error' && !/favicon|404/.test(m.text())) this.notes.push(`console.error: ${m.text()}`);
    });
    await page.goto(`${BASE}/test/index.html${opts.query || ''}`);
    await page.waitForFunction(() => window.harnessReady);
    this.context = context;
    return page;
  }
  async run(page, job, opts = {}) {
    return page.evaluate(([j, o]) => window.harness.run(j, o), [job, opts]);
  }
}

/** Playwright learns about worker teardown asynchronously: poll until the page has no workers (or give up). */
async function workersGone(page, ms = 3000) {
  const t0 = Date.now();
  while (page.workers().length && Date.now() - t0 < ms) await new Promise((r) => setTimeout(r, 25));
  return page.workers().length;
}

const stdout = (r) => r.logs.filter((l) => l.stream === 'stdout').map((l) => l.text);
const stderrLines = (r) => r.logs.filter((l) => l.stream === 'stderr').map((l) => l.text);
const num = (s, re) => {
  const m = s.match(re);
  return m ? Number(m[1]) : NaN;
};
const fileMap = (r) => Object.fromEntries(r.outputs.map((o) => [o.path, o]));

// ---------------------------------------------------------------------------------------------
// capability detection

test('caps-ok', async (c) => {
  const page = await c.page();
  const caps = await page.evaluate(() => window.harness.capabilities());
  c.ok(caps.ok && caps.reason === null, `expected ok, got ${JSON.stringify(caps)}`);
  const a = await page.evaluate(() => window.harness.adapter());
  c.note(`adapter ${JSON.stringify(a)}`);
});

test('caps-not-isolated', async (c) => {
  const page = await c.page({ query: '?coi=0' });
  const caps = await page.evaluate(() => window.harness.capabilities());
  c.ok(!caps.ok && /cross-origin isolated/.test(caps.reason) && /Cross-Origin-Opener-Policy/.test(caps.reason), `reason: ${caps.reason}`);
  c.note(caps.reason);
  const r = await c.run(page, 'vecscale', { timeoutMs: 5000 });
  c.ok(r.state === 'failed' && r.text === caps.reason, `play() must fail with the reason, got ${r.state}: ${r.text}`);
});

test('caps-no-webgpu', async (c) => {
  const page = await c.page({ init: "Object.defineProperty(Navigator.prototype, 'gpu', { get() { return undefined; }, configurable: true });" });
  const caps = await page.evaluate(() => window.harness.capabilities());
  c.ok(!caps.ok && /WebGPU is not available/.test(caps.reason), `reason: ${caps.reason}`);
  c.note(caps.reason);
  const r = await c.run(page, 'vecscale', { timeoutMs: 5000 });
  c.ok(r.state === 'failed' && /WebGPU is not available/.test(r.text), `got ${r.state}: ${r.text}`);
});

test('caps-insecure-context', async (c) => {
  // insecure.test is mapped to 127.0.0.1 by --host-resolver-rules (see launch); a non-localhost http origin is not a secure context
  const context = await c.browser.newContext();
  c.context = context;
  const page = await context.newPage();
  await page.goto(`http://insecure.test:${PORT}/test/index.html`);
  await page.waitForFunction(() => window.harnessReady);
  const caps = await page.evaluate(() => window.harness.capabilities());
  c.ok(!caps.ok && /secure context/.test(caps.reason) && /http:\/\/insecure\.test/.test(caps.reason), `reason: ${caps.reason}`);
  c.note(caps.reason);
});

// ---------------------------------------------------------------------------------------------
// examples vs native

test('vecscale', async (c) => {
  const nat = native('vecscale');
  const page = await c.page();
  const r = await c.run(page, 'vecscale');
  c.ok(r.state === 'finished', `state ${r.state}: ${r.text}`);
  const f = fileMap(r);
  c.ok(f['result.f32'] && f['result.f32'].sha256 === nat.files['result.f32'].sha256, `result.f32 digest ${f['result.f32'] && f['result.f32'].sha256} vs native ${nat.files['result.f32'].sha256}`);
  const bs = JSON.parse(f['summary.json'].text);
  const ns = JSON.parse(nat.files['summary.json'].text);
  c.ok(bs.sum === ns.sum && bs.n === ns.n && bs.factor === ns.factor && bs.max_err === ns.max_err, `summary ${JSON.stringify(bs)} vs ${JSON.stringify(ns)}`);
  c.ok(f['result.f32'] && f['result.f32'].urlScheme === 'blob', 'outputs are blob: URLs');
  c.ok(r.logs.some((l) => l.stream === 'log' && l.level === 'info' && /scaling/.test(l.text) && /"factor":3/.test(l.text)), 'structured log line missing');
  c.ok(r.progress.includes(1), `progress ${JSON.stringify(r.progress)}`);
  c.note(`sum=${bs.sum} (native ${ns.sum}); stdout: ${stdout(r).join(' | ')}`);
});

test('matmul', async (c) => {
  const nat = native('matmul');
  const page = await c.page();
  const r = await c.run(page, 'matmul');
  c.ok(r.state === 'finished', `state ${r.state}: ${r.text}`);
  const out = stdout(r).join('\n');
  c.ok(/PASS/.test(out), `no PASS: ${out}`);
  const be = num(out, /max abs err ([0-9.e+-]+)/);
  const ne = num(nat.stdout, /max abs err ([0-9.e+-]+)/);
  c.ok(be < 1e-4, `max abs err ${be}`);
  c.note(`browser: ${out.split('\n').filter((l) => /ms\/iter|abs err/.test(l)).join(' | ')}`);
  c.note(`native:  ${nat.stdout.split('\n').filter((l) => /ms\/iter|abs err/.test(l)).join(' | ')} (native err ${ne})`);
});

test('mlp', async (c) => {
  const nat = native('mlp');
  const page = await c.page();
  const r = await c.run(page, 'mlp');
  c.ok(r.state === 'finished', `state ${r.state}: ${r.text}`);
  const out = stdout(r).join('\n');
  c.ok(/PASS/.test(out) && /argmax agreement 256\/256/.test(out), out);
  c.ok(num(out, /max abs prob err ([0-9.e+-]+)/) < 1e-5, out);
  c.note(`browser: ${out.split('\n')[0]} | ${out.split('\n')[2]}`);
  c.note(`native:  ${nat.stdout.split('\n')[0]} | ${nat.stdout.split('\n')[2]}`);
});

test('nbody', async (c) => {
  const nat = native('nbody');
  const page = await c.page();
  const r = await c.run(page, 'nbody');
  c.ok(r.state === 'finished', `state ${r.state}: ${r.text}`);
  const out = stdout(r).join('\n');
  c.ok(/PASS/.test(out), out);
  c.ok(num(out, /pos_cpu64\| = ([0-9.e+-]+)/) < 1e-5, out);
  c.ok(Math.abs(num(out, /relative drift=([0-9.e+-]+)/)) < 1e-4, out);
  c.note(`browser: ${out.split('\n').slice(0, 3).join(' | ')}`);
  c.note(`native:  ${nat.stdout.split('\n').slice(0, 3).join(' | ')}`);
});

test('cpuhash', async (c) => {
  const nat = native('cpuhash');
  const page = await c.page();
  const r = await c.run(page, 'cpuhash');
  c.ok(r.state === 'finished', `state ${r.state}: ${r.text}`);
  const br = JSON.parse(fileMap(r)['report.json'].text);
  const nr = JSON.parse(nat.files['report.json'].text);
  c.ok(JSON.stringify(br.files) === JSON.stringify(nr.files), 'file digests differ');
  c.ok(br.primes === nr.primes && br.limit === nr.limit, `primes ${br.primes} vs ${nr.primes}`);
  c.ok(br.worker === 'browser-preview' && br.os && br.arch === 'wasm32', `node doc: worker=${br.worker} os=${br.os} arch=${br.arch}`);
  c.ok(br.gpu === null || br.gpu === undefined, `CPU-only guest should have gpu null, got ${JSON.stringify(br.gpu)}`);
  const imports = await page.evaluate(() => 0);
  c.ok(r.stats && r.stats.gpu === null, 'a CPU-only guest must not get a GPU service');
  c.note(`browser: ${stdout(r)[1]}`);
  c.note(`native:  ${nat.stdout.split('\n')[1]}`);
});

test('no-gpu-adapter', async (c) => {
  // Chrome --disable-gpu: navigator.gpu exists but requestAdapter() resolves null. GPU guests fail with a text reason; a CPU-only guest still runs.
  const { chromium } = loadPlaywright();
  const b2 = await chromium.launch({ executablePath: CHROME, headless: true, args: ['--disable-gpu'] });
  try {
    const context = await b2.newContext();
    const page = await context.newPage();
    await page.goto(`${BASE}/test/index.html`);
    await page.waitForFunction(() => window.harnessReady);
    const r = await page.evaluate(() => window.harness.run('vecscale', { timeoutMs: 20000 }));
    c.ok(r.state === 'failed' && /no GPU adapter is available/.test(r.text), `${r.state}: ${r.text}`);
    c.note(r.text);
    const r2 = await page.evaluate(() => window.harness.run('cpuhash', { timeoutMs: 20000 }));
    c.ok(r2.state === 'finished', `CPU-only guest without a GPU: ${r2.state}: ${r2.text}`);
    await context.close();
  } finally {
    await b2.close();
  }
});

test('destroy-and-double-play', async (c) => {
  const page = await c.page();
  const info = await page.evaluate(async () => {
    window.harness.begin('spin');
    window.cur.player.play(); // a second play() while one is active must be ignored
    await window.harness.waitFor('s => s.logs.some(l => l.stream === "log")', 30000);
    const startedCount = window.cur.statuses.filter((s) => s.state === 'running').length;
    window.cur.player.destroy();
    await new Promise((r) => setTimeout(r, 1500));
    return { startedCount, last: window.cur.statuses[window.cur.statuses.length - 1], seq: window.cur.statuses.map((s) => s.state).filter((x, i, a) => a[i - 1] !== x).join('>') };
  });
  c.ok(info.startedCount === 1, `second play() was not ignored: ${info.startedCount} running statuses`);
  c.ok(info.last.state === 'stopped', `after destroy(): ${info.last.state}`);
  c.ok((await workersGone(page)) === 0, 'workers left after destroy()');
  c.note(info.seq);
});

test('jspi-probe', async (c) => {
  // Evaluation only (see README): is JSPI available, what does a suspend/resume cost vs the Atomics ring, does a Go guest survive it?
  const context = await c.browser.newContext();
  c.context = context;
  const page = await context.newPage();
  await page.goto(`${BASE}/test/jspi.html`);
  await page.waitForFunction(() => window.harnessReady);
  const r = await page.evaluate(() => window.jspiProbe());
  c.note(JSON.stringify(r));
  c.ok(r.features.Suspending === 'function', 'JSPI not available');
  c.ok(r.go && r.go.suspendedSyncCalls === 1 && /one sync done/.test((r.go.output || []).join('\n')), `Go guest through JSPI: ${JSON.stringify(r.go)}`);
});

test('large-input-200mib', async (c) => {
  const nat = native('cpuhash-200mib');
  const page = await c.page();
  const r = await c.run(page, 'cpuhash-200mib', { timeoutMs: 120000 });
  c.ok(r.state === 'finished', `state ${r.state}: ${r.text}`);
  const br = JSON.parse(fileMap(r)['report.json'].text);
  const nr = JSON.parse(nat.files['report.json'].text);
  c.ok(JSON.stringify(br.files) === JSON.stringify(nr.files), `digest ${JSON.stringify(br.files)} vs ${JSON.stringify(nr.files)}`);
  c.note(`200 MiB input hashed in the guest; ${r.elapsedMs} ms in the browser (native ${nat.ms} ms incl. process start)`);
});

// ---------------------------------------------------------------------------------------------
// fail-fast

const failureCases = [
  ['failure', 'shader_create', /gpu shader_create failed \(errno 3\)/, /this_is_not_defined/, /1:|3:\d+/],
  ['failure-bind', 'dispatch', /gpu dispatch failed \(errno 3\)/, /bind group|binding|Bind/i, null],
  ['failure-read', 'buffer_read', /gpu buffer_read failed \(errno 2\): buffer_read: range \[0,\+512\) exceeds size 256/, null, null],
];
for (const [job, op, re1, re2, re3] of failureCases) {
  test(`fail-fast-${job}`, async (c) => {
    const page = await c.page();
    const r = await c.run(page, job);
    c.ok(r.state === 'failed', `state ${r.state}: ${r.text}`);
    c.ok(re1.test(r.text), `text ${r.text}`);
    if (re2) c.ok(re2.test(r.text), `text lacks detail ${re2}: ${r.text}`);
    if (re3) c.ok(re3.test(r.text), `text lacks line:col ${re3}: ${r.text}`);
    const so = stdout(r).join('\n');
    c.ok(!/guest saw error|UNREACHABLE|finished without errors/.test(so), `guest ran past the error: ${so}`);
    c.ok(!r.statuses.some((s) => s.state === 'finished'), 'must never report finished');
    c.note(r.text.replace(/\n/g, ' / ').slice(0, 400));
  });
}
test('failure-ok', async (c) => {
  const page = await c.page();
  const r = await c.run(page, 'failure-ok');
  c.ok(r.state === 'finished', `state ${r.state}: ${r.text}`);
  c.ok(stdout(r).includes('finished without errors'), stdout(r).join('|'));
});

// ---------------------------------------------------------------------------------------------
// watchdog and stop

test('watchdog-silent-guest', async (c) => {
  const page = await c.page();
  const t0 = Date.now();
  const r = await c.run(page, 'hang', { timeoutMs: 30000 });
  c.ok(r.state === 'failed' && /no heartbeat and no GPU progress/.test(r.text) && /limit 3 s/.test(r.text), `${r.state}: ${r.text}`);
  c.ok(r.statuses.some((s) => s.state === 'stopping'), 'no stopping state');
  const dt = Date.now() - t0;
  c.ok(dt > 2500 && dt < 8000, `stopped after ${dt} ms (limit 3 s)`);
  const left = await workersGone(page);
  c.ok(left === 0, `workers left: ${left}`);
  c.note(`${r.text} (after ${dt} ms)`);
});

test('watchdog-busy-cpu-guest', async (c) => {
  const page = await c.page();
  const r = await c.run(page, 'hang-busy', { timeoutMs: 30000 });
  c.ok(r.state === 'failed' && /no heartbeat and no GPU progress/.test(r.text), `${r.state}: ${r.text}`);
  const left = await workersGone(page);
  c.ok(left === 0, `workers left: ${left}`);
});

test('watchdog-gpu-progress-is-liveness', async (c) => {
  // heartbeat limit 3 s, the guest never heartbeats but keeps the GPU busy for 7 s: must NOT be stopped.
  const page = await c.page();
  const r = await c.run(page, 'spin-nohb', { timeoutMs: 40000 });
  c.ok(r.state === 'finished', `${r.state}: ${r.text}`);
  c.ok(r.elapsedMs > 6000, `elapsed ${r.elapsedMs}`);
  c.note(`ran ${r.elapsedMs} ms with a 3 s heartbeat limit and no heartbeat calls`);
});

test('stop-mid-run', async (c) => {
  const page = await c.page();
  await page.evaluate(() => window.harness.begin('spin'));
  const s = await page.evaluate(() => window.harness.waitFor('s => s.logs.some(l => /step/.test(l.text) && l.stream === "log")', 30000));
  c.ok(!s.timedOut && s.state === 'running', `not running: ${s.state} ${s.text}`);
  c.ok(page.workers().length === 2, `expected 2 workers while running, got ${page.workers().length}`);
  const t0 = Date.now();
  const r = await page.evaluate(() => window.harness.stop());
  const dt = Date.now() - t0;
  c.ok(r.state === 'stopped', `state ${r.state}`);
  const seq = r.statuses.map((x) => x.state).join('>');
  c.ok(/running>stopping>stopped$/.test(seq), `sequence ${seq}`);
  const left = await workersGone(page);
  c.ok(left === 0, `workers left after stop: ${left}`);
  c.ok(r.stats && r.stats.gpuService, 'GPU service did not acknowledge device destruction');
  c.note(`stop took ${dt} ms; ${seq}`);
  await new Promise((res) => setTimeout(res, 1500));
  const after = await page.evaluate(() => window.harness.snap().state);
  c.ok(after === 'stopped', `state changed after stop: ${after}`);
});

async function cycles(c, job, cycles, mode) {
  const page = await c.page();
  const pid = findChromePid(MARKER);
  if (!pid) return c.ok(false, 'cannot find the Chrome main process');
  const samples = [];
  const every = Math.max(1, Math.round(cycles / 6));
  const heap = () => page.evaluate(() => { if (window.gc) { window.gc(); window.gc(); } return performance.memory ? Math.round(performance.memory.usedJSHeapSize / 1048576) : -1; });
  const measure = async (i) => {
    await new Promise((res) => setTimeout(res, 800));
    samples.push({ cycle: i, rssMiB: Math.round(treeRssMiB(pid)), jsHeapMiB: await heap() });
  };
  await measure(0);
  for (let i = 1; i <= cycles; i++) {
    await page.evaluate((j) => window.harness.begin(j), job);
    if (mode === 'stop') {
      const s = await page.evaluate(() => window.harness.waitFor('s => s.logs.some(l => l.stream === "log")', 30000));
      if (s.timedOut) {
        c.ok(false, `cycle ${i}: guest never started: ${s.state} ${s.text}`);
        break;
      }
      await page.evaluate(() => window.harness.stop());
    } else {
      const r = await page.evaluate(() => window.harness.waitTerminal(60000));
      if (r.state !== 'finished') {
        c.ok(false, `cycle ${i}: ${r.state} ${r.text}`);
        break;
      }
    }
    if (await workersGone(page)) c.ok(false, `cycle ${i}: workers left`);
    if (i % every === 0 || i === cycles) await measure(i);
  }
  c.note(`samples ${JSON.stringify(samples)}`);
  const first = samples[1] || samples[0];
  const last = samples[samples.length - 1];
  const peak = Math.max(...samples.map((x) => x.rssMiB));
  c.ok(last.rssMiB - first.rssMiB < 250, `RSS grew from ${first.rssMiB} to ${last.rssMiB} MiB between cycle ${first.cycle} and ${last.cycle}`);
  // RSS is a sawtooth (the allocator and the GC release lazily): compare the end with the start, generously, and look at the trend in the samples
  c.ok(last.rssMiB < samples[0].rssMiB + 400, `RSS after ${cycles} cycles ${last.rssMiB} MiB vs ${samples[0].rssMiB} MiB before (peak ${peak})`);
  c.ok(last.jsHeapMiB < 0 || last.jsHeapMiB - samples[0].jsHeapMiB < 40, `JS heap ${samples[0].jsHeapMiB} -> ${last.jsHeapMiB}`);
}

test('play-stop-cycles', (c) => cycles(c, 'spin', Number(process.env.CYCLES || 20), 'stop'), { timeout: 900000 });
test('play-finish-cycles', (c) => cycles(c, 'vecscale', Number(process.env.CYCLES || 20), 'finish'), { timeout: 900000 });

// ---------------------------------------------------------------------------------------------
// refusals

test('refuse-bad-sha256', async (c) => {
  const page = await c.page();
  const r = await c.run(page, 'badsha');
  c.ok(r.state === 'failed' && /checksum mismatch/.test(r.text) && /expected sha256 0{64}/.test(r.text), `${r.state}: ${r.text}`);
  c.ok(!r.statuses.some((s) => s.state === 'running'), 'must not start running');
  c.ok(page.workers().length === 0, 'workers started');
});

test('refuse-input-over-cap', async (c) => {
  const page = await c.page();
  const r = await c.run(page, 'bigin');
  c.ok(r.state === 'failed' && /Preview refused/.test(r.text) && /300\.0 MiB/.test(r.text) && /256\.0 MiB/.test(r.text), `${r.state}: ${r.text}`);
  c.ok(!r.statuses.some((s) => /Downloading inputs/.test(s.text)), 'refused before downloading');
  c.note(r.text);
});

test('unknown-job-and-http-errors', async (c) => {
  const page = await c.page();
  const r = await c.run(page, 'no-such-job');
  c.ok(r.state === 'failed' && /HTTP 404/.test(r.text) && /no such job/.test(r.text), `${r.state}: ${r.text}`);
  c.note(r.text);
});

// ---------------------------------------------------------------------------------------------
// isolation: a guest only gets the gpu and WASI imports

test('guest-has-no-other-capabilities', async (c) => {
  for (const job of ['evil-fetch', 'evil-postmessage', 'evil-wasi-socket', 'evil-memory-import']) {
    const page = await c.page();
    const r = await c.run(page, job, { timeoutMs: 10000 });
    c.ok(r.state === 'failed' && /does not provide/.test(r.text), `${job}: ${r.state}: ${r.text}`);
    c.note(`${job}: ${r.text.slice(0, 220)}`);
    await page.close();
  }
});

// ---------------------------------------------------------------------------------------------
// filesystem / WASI

test('wasi-filesystem-vs-native', async (c) => {
  const nat = native('wasitest');
  const page = await c.page();
  const r = await c.run(page, 'wasitest');
  c.ok(r.state === 'finished', `state ${r.state}: ${r.text}`);
  const norm = (lines) => lines.filter((l) => !/^write \/pkg\/manifest\.json fails/.test(l)); // wazero lets O_WRONLY open succeed on a read-only mount; the shim is stricter
  const bl = norm(stdout(r));
  const nl = norm(nat.stdout.trimEnd().split('\n'));
  // /pkg entries and node gpu key differ legitimately: node info says gpu is present only if the package imports gpu (it does not here)
  const diffs = [];
  for (let i = 0; i < Math.max(bl.length, nl.length); i++) if (bl[i] !== nl[i]) diffs.push(`line ${i}: browser ${JSON.stringify(bl[i])} native ${JSON.stringify(nl[i])}`);
  c.ok(diffs.length === 0, diffs.join('\n      '));
  const f = fileMap(r);
  for (const p of Object.keys(nat.files)) c.ok(f[p] && f[p].sha256 === nat.files[p].sha256, `output ${p} differs`);
  c.ok(Object.keys(f).length === Object.keys(nat.files).length, `outputs ${Object.keys(f)} vs ${Object.keys(nat.files)}`);
  c.ok(stderrLines(r).includes('wasitest: stderr line'), 'stderr line missing');
});

test('oom-memory-cap', async (c) => {
  const page = await c.page();
  const r = await c.run(page, 'memhog', { timeoutMs: 60000 });
  c.ok(r.state === 'failed', `state ${r.state}: ${r.text}`);
  const all = r.logs.map((l) => l.text).join('\n');
  c.ok(!/UNREACHABLE/.test(all), 'allocation beyond max_memory_pages succeeded');
  c.ok(/out of memory/.test(all), `expected a Go out-of-memory message: ${all.slice(-300)}`);
  c.note(`${r.text}`);
});

test('rust-guest', async (c) => {
  const page = await c.page();
  const r = await c.run(page, 'rust', { timeoutMs: 120000 });
  c.ok(r.state === 'finished', `state ${r.state}: ${r.text}`);
  c.note(stdout(r).slice(0, 6).join(' | '));
});

test('ckptdemo-checkpoint-not-enabled-is-not-fatal', async (c) => {
  const page = await c.page();
  const r = await c.run(page, 'ckptdemo', { timeoutMs: 120000 });
  c.note(`${r.state}: ${r.text}; stdout: ${stdout(r).slice(-4).join(' | ')}`);
  c.ok(r.state === 'finished' || /checkpoint/i.test(stdout(r).concat(stderrLines(r)).join('\n')), `unexpected: ${r.state} ${r.text}`);
});

// ---------------------------------------------------------------------------------------------
// the demanding test: bench/gpurun GPT training

test('gpt-tiny-vs-native', async (c) => {
  const nat = native('gpt-tiny', { timeoutMs: 600000 });
  const page = await c.page();
  const r = await c.run(page, 'gpt-tiny', { timeoutMs: 600000 });
  c.ok(r.state === 'finished', `state ${r.state}: ${r.text}`);
  const loss = (s) => [...s.matchAll(/step\s+(\d+) train_loss ([0-9.]+)/g)].map((m) => [Number(m[1]), Number(m[2])]);
  const bl = loss(stdout(r).join('\n'));
  const nl = loss(nat.stdout);
  c.note(`browser losses ${JSON.stringify(bl)}; native ${JSON.stringify(nl)}`);
  c.ok(bl.length > 0 && bl.length === nl.length && bl.every(([s, l], i) => s === nl[i][0] && Math.abs(l - nl[i][1]) < 0.02), 'loss curves differ');
  c.note(`browser: ${stdout(r).filter((l) => /STEADY|TOTAL|EVAL/.test(l)).join(' | ')}`);
  c.note(`native:  ${nat.stdout.split('\n').filter((l) => /STEADY|TOTAL|EVAL/.test(l)).join(' | ')}`);
}, { timeout: 900000 });

test('gpt-spec-config', async (c) => {
  const nat = native('gpt', { timeoutMs: 900000 });
  const page = await c.page();
  const r = await c.run(page, 'gpt', { timeoutMs: 900000 });
  c.ok(r.state === 'finished', `state ${r.state}: ${r.text}`);
  const loss = (s) => [...s.matchAll(/step\s+(\d+) train_loss ([0-9.]+)/g)].map((m) => [Number(m[1]), Number(m[2])]);
  const bl = loss(stdout(r).join('\n'));
  const nl = loss(nat.stdout);
  c.note(`browser losses ${JSON.stringify(bl)}; native ${JSON.stringify(nl)}`);
  c.ok(bl.length > 0 && bl.length === nl.length && bl.every(([s, l], i) => s === nl[i][0] && Math.abs(l - nl[i][1]) < 0.02), 'loss curves differ');
  c.note(`browser: ${stdout(r).filter((l) => /STEADY|TOTAL|startup/.test(l)).join(' | ')}`);
  c.note(`native:  ${nat.stdout.split('\n').filter((l) => /STEADY|TOTAL|startup/.test(l)).join(' | ')}`);
}, { timeout: 1800000 });

test('wgsl-dialect-probes', async (c) => {
  // Informational: which WGSL snippets does wgpu-native (naga) accept vs the browser (Tint)? Only the bench kernel must agree.
  const jobs = Object.keys(JSON.parse(fs.readFileSync(path.join(OUT, 'jobs.json'), 'utf8'))).filter((j) => j.startsWith('probe-'));
  const page = await c.page();
  const rows = [];
  for (const j of jobs) {
    const nat = native(j, { timeoutMs: 60000 });
    const nOk = nat.code === 0 && /PROBE OK/.test(nat.stdout);
    const nMsg = nOk ? '' : (nat.stderr.match(/guest stopped: (.*)/) || [, nat.stderr.slice(0, 200)])[1] + (nat.stderr.split('\n').slice(0, 12).join(' ').match(/error: [^|]*/) || [''])[0];
    const r = await c.run(page, j, { timeoutMs: 60000 });
    const bOk = r.state === 'finished' && stdout(r).some((l) => /PROBE OK/.test(l));
    rows.push({ probe: j.slice(6), native: nOk ? 'ok' : 'error', browser: bOk ? 'ok' : 'error', nMsg: nMsg.replace(/\s+/g, ' ').slice(0, 260), bMsg: bOk ? '' : r.text.replace(/\s+/g, ' ').slice(0, 260) });
  }
  for (const r of rows) c.note(`${r.native === r.browser ? 'same ' : 'DIFF '} ${r.probe}: native=${r.native} browser=${r.browser}${r.bMsg ? ` | browser: ${r.bMsg}` : ''}${r.nMsg ? ` | native: ${r.nMsg}` : ''}`);
  fs.writeFileSync(path.join(OUT, 'wgsl-probes.json'), JSON.stringify(rows, null, 1));
  const bench = rows.find((r) => r.probe === 'bench-attn_v1_unused');
  c.ok(bench && bench.browser === 'ok', `bench kernel attn_v1_unused: ${bench && bench.bMsg}`);
}, { timeout: 600000 });

test('microbench-vs-native', async (c) => {
  const nat = native('microbench');
  const page = await c.page();
  const r = await c.run(page, 'microbench', { timeoutMs: 300000 });
  c.ok(r.state === 'finished', `state ${r.state}: ${r.text}`);
  const out = stdout(r);
  c.ok(out.includes('counter after 20000 dispatches: 20000'), out.join('|'));
  c.ok(out.includes('roundtrip data verified'), 'bulk roundtrip not verified');
  const pick = (lines) => Object.fromEntries(lines.filter((l) => l.startsWith('BENCH')).map((l) => l.split(' ').slice(1)).map(([n, v, u]) => [n, `${v} ${u}`]));
  c.note(`browser ${JSON.stringify(pick(out))}`);
  c.note(`native  ${JSON.stringify(pick(nat.stdout.split('\n')))}`);
}, { timeout: 600000 });

test('gpt-overhead-vs-native', async (c) => {
  const nat = native('gpt-overhead');
  const page = await c.page();
  const r = await c.run(page, 'gpt-overhead', { timeoutMs: 300000 });
  c.ok(r.state === 'finished', `state ${r.state}: ${r.text}`);
  c.note(`browser ${stdout(r).slice(-1)[0]}`);
  c.note(`native  ${nat.stdout.trim().split('\n').slice(-1)[0]}`);
}, { timeout: 600000 });

test('gpt-check', async (c) => {
  const page = await c.page();
  const r = await c.run(page, 'gpt-check', { timeoutMs: 1500000 });
  c.ok(r.state === 'finished' && /CHECK PASS/.test(stdout(r).join('\n')), `state ${r.state}: ${r.text}; ${stdout(r).slice(-3).join('|')}`);
  c.note(`${stdout(r).filter((l) => /loss GPU|worst|CHECK/.test(l)).join(' | ')} (elapsed ${r.elapsedMs} ms)`);
}, { timeout: 1800000, slow: true });

// ---------------------------------------------------------------------------------------------

if (argv.includes('--list')) {
  console.log(tests.map((t) => t.name).join('\n'));
  process.exit(0);
}

const { chromium } = loadPlaywright();
const server = await startServer(PORT);
const browser = await chromium.launch({ executablePath: CHROME, headless: !argv.includes('--headed'), args: ['--host-resolver-rules=MAP insecure.test 127.0.0.1', `--gpurun-preview-test=${MARKER}`, '--js-flags=--expose-gc', ...extraArgs] });
console.log(`Chrome ${browser.version()} flags: ${JSON.stringify(extraArgs)} headless=${!argv.includes('--headed')}`);
let failed = 0;
for (const t of tests) {
  if (only && !only.includes(t.name)) continue;
  if (!only && t.slow && !process.env.SLOW) continue;
  const c = new Ctx(browser, t.name);
  const t0 = Date.now();
  let err = null;
  try {
    await Promise.race([t.fn(c), new Promise((_, rej) => setTimeout(() => rej(new Error(`test timeout ${t.timeout || 180000} ms`)), t.timeout || 180000))]);
  } catch (e) {
    err = e;
  }
  if (c.context) await c.context.close().catch(() => {});
  const ok = !err && c.fails.length === 0;
  if (!ok) failed++;
  results.push({ name: t.name, ok, ms: Date.now() - t0, fails: c.fails, error: err && String(err.stack || err), notes: c.notes });
  console.log(`${ok ? 'PASS' : 'FAIL'} ${t.name} (${Date.now() - t0} ms)`);
  for (const f of c.fails) console.log(`    - ${f}`);
  if (err) console.log(`    ! ${err.stack || err}`);
}
await browser.close();
server.kill();
fs.writeFileSync(path.join(OUT, 'results.json'), JSON.stringify(results, null, 1));
console.log(`${results.length - failed}/${results.length} passed`);
process.exit(failed ? 1 : 0);
