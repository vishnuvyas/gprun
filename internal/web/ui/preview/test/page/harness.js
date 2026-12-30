// Test harness around PreviewPlayer: records everything the callbacks deliver so the Playwright driver
// (run.mjs) can assert on it. Also gives the manual page (index.html) a working Play/Stop UI.
import { PreviewPlayer } from '/preview/player.js';

const TERMINAL = ['finished', 'failed', 'stopped'];
const hex = (buf) => [...new Uint8Array(buf)].map((b) => b.toString(16).padStart(2, '0')).join('');

function begin(jobId, opts = {}) {
  const cur = { jobId, statuses: [], logs: [], progress: [], outputs: [], t0: performance.now(), player: null };
  const p = new PreviewPlayer({
    jobId,
    apiBase: opts.apiBase || '/api/v1',
    onStatus: (state, text) => cur.statuses.push({ state, text, t: Math.round(performance.now() - cur.t0) }),
    onProgress: (f) => cur.progress.push(f),
    onLog: (l) => cur.logs.push(l),
    onOutputs: async (outs) => {
      // read the blobs now: the URLs are revoked on the next play()
      cur.outputsPending = (async () => {
        for (const o of outs) {
          const buf = await (await fetch(o.downloadUrl)).arrayBuffer();
          const rec = { path: o.path, size: o.size, urlScheme: o.downloadUrl.split(':')[0], got: buf.byteLength, sha256: hex(await crypto.subtle.digest('SHA-256', buf)) };
          if (buf.byteLength <= 65536) rec.text = new TextDecoder().decode(buf);
          cur.outputs.push(rec);
        }
      })();
    },
  });
  cur.player = p;
  cur.playPromise = p.play();
  window.cur = cur;
  return true;
}

function snap(cur = window.cur) {
  const last = cur.statuses[cur.statuses.length - 1] || { state: 'idle', text: '' };
  return {
    state: last.state,
    text: last.text,
    statuses: cur.statuses,
    logs: cur.logs,
    progress: cur.progress,
    outputs: cur.outputs,
    stats: cur.player.lastStats,
    elapsedMs: Math.round(performance.now() - cur.t0),
  };
}

async function waitTerminal(timeoutMs = 120000) {
  const cur = window.cur;
  const t0 = performance.now();
  for (;;) {
    const last = cur.statuses[cur.statuses.length - 1];
    if (last && TERMINAL.includes(last.state)) break;
    if (performance.now() - t0 > timeoutMs) return { ...snap(), timedOut: true };
    await new Promise((r) => setTimeout(r, 50));
  }
  await cur.playPromise;
  if (cur.outputsPending) await cur.outputsPending;
  return snap();
}

async function waitFor(pred, timeoutMs = 60000) {
  const cur = window.cur;
  const f = new Function('s', `return (${pred})(s)`);
  const t0 = performance.now();
  for (;;) {
    if (f(snap(cur))) return snap(cur);
    if (performance.now() - t0 > timeoutMs) return { ...snap(cur), timedOut: true };
    await new Promise((r) => setTimeout(r, 25));
  }
}

window.harness = {
  begin,
  snap: () => snap(),
  waitTerminal,
  waitFor,
  stop: async () => {
    await window.cur.player.stop();
    return snap();
  },
  destroy: () => window.cur.player.destroy(),
  async run(jobId, opts = {}) {
    begin(jobId, opts);
    return waitTerminal(opts.timeoutMs || 120000);
  },
  capabilities: () => new PreviewPlayer({ jobId: 'x' }).capabilities(),
  async adapter() {
    const a = await navigator.gpu.requestAdapter();
    return a ? { vendor: a.info.vendor, architecture: a.info.architecture, description: a.info.description } : null;
  },
};

// manual UI
const $ = (id) => document.getElementById(id);
if ($('play')) {
  let cur = null;
  $('play').onclick = () => {
    begin($('job').value);
    cur = window.cur;
    const render = () => {
      const s = snap(cur);
      $('status').textContent = `${s.state}: ${s.text}`;
      $('log').textContent = s.logs.map((l) => `${l.seq} [${l.stream}/${l.level}] ${l.text}`).join('\n');
      $('outputs').innerHTML = '';
      for (const o of cur.outputs) {
        const li = document.createElement('li');
        li.textContent = `${o.path} (${o.size} bytes)`;
        $('outputs').appendChild(li);
      }
      if (!TERMINAL.includes(s.state)) setTimeout(render, 300);
    };
    render();
  };
  $('stop').onclick = () => window.cur && window.cur.player.stop();
}
window.harnessReady = true;
