// player.js: PreviewPlayer, the public interface of the in-browser preview runtime (WEB.md section 7).
//
//   const p = new PreviewPlayer({ jobId, apiBase: '/api/v1', onStatus, onProgress, onLog, onOutputs });
//   p.capabilities() -> {ok, reason};  await p.play();  await p.stop();  p.destroy();
//
// States passed to onStatus(state, text): idle, loading, running, stopping, stopped, finished, failed.
//
// Threads: this page (fetch, verify, unpack, watchdog, UI callbacks) + a guest worker (wasm guest, blocks in
// Atomics.wait) + a GPU-service worker (WebGPU). The workers share one SharedArrayBuffer (ring.js).
// The preview only ever GETs the preview description, the package and the inputs; it never writes to the server.

import { readTar, parseManifest } from './tar.js';
import { wasmImports } from './wasm.js';
import { W, F64, SAB_BYTES, views, fatalText } from './ring.js';

export const INPUT_CAP_BYTES = 256 * 1024 * 1024;
export const PACKAGE_CAP_BYTES = 256 * 1024 * 1024;
const GPU_INIT_TIMEOUT_MS = 60000;
const POLL_MS = 100;
const WATCHDOG_MS = 250;
const MiB = 1024 * 1024;

const fmtMiB = (n) => `${(n / MiB).toFixed(n < 10 * MiB ? 2 : 1)} MiB`;

class Run {
  constructor(id) {
    this.id = id;
    this.ac = new AbortController();
    this.done = false; // a terminal state was (or is being) reached
    this.guest = null;
    this.gpu = null;
    this.sab = null;
    this.v = null;
    this.timer = null;
    this.fatalText = null;
    this.fatalTimer = null;
    this.startedAt = 0;
    this.guestStartedAt = 0;
    this.usesGpu = false;
    this.limits = null;
    this.lastHb = 0;
    this.lastProg = 0;
    this.lastLive = 0;
    this.lastFrac = undefined;
    this.hadTotal = false;
    this.stats = {};
    this.lastStatusAt = 0;
  }
}

export class PreviewPlayer {
  constructor({ jobId, apiBase = '/api/v1', onStatus, onProgress, onLog, onOutputs } = {}) {
    this.jobId = jobId;
    this.apiBase = apiBase.replace(/\/+$/, '');
    this.onStatus = onStatus || (() => {});
    this.onProgress = onProgress || (() => {});
    this.onLog = onLog || (() => {});
    this.onOutputs = onOutputs || (() => {});
    this.state = 'idle';
    this._run = null;
    this._urls = [];
    this._seq = 0;
    this._runId = 0;
    this._destroyed = false;
    /** Informational (not part of the UI contract): text of the last terminal status and run statistics. */
    this.lastText = '';
    this.lastStats = null;
  }

  /** @returns {{ok:boolean, reason:string|null}} never throws */
  capabilities() {
    try {
      const g = globalThis;
      if (typeof g.Worker === 'undefined') return { ok: false, reason: 'Web Workers are not available in this browser, so the preview cannot run the job.' };
      if (typeof g.WebAssembly === 'undefined') return { ok: false, reason: 'WebAssembly is not available in this browser, so the preview cannot run the job.' };
      if (!g.isSecureContext) {
        return {
          ok: false,
          reason: `The preview needs a secure context (https:// or http://localhost), but this page was loaded insecurely (${g.location ? g.location.protocol + '//' + g.location.host : 'unknown origin'}). WebGPU is disabled on insecure pages.`,
        };
      }
      if (typeof g.SharedArrayBuffer === 'undefined' || typeof g.Atomics === 'undefined' || !g.crossOriginIsolated) {
        return {
          ok: false,
          reason:
            'This page is not cross-origin isolated, so SharedArrayBuffer is unavailable (crossOriginIsolated is false). The server must send "Cross-Origin-Opener-Policy: same-origin" and "Cross-Origin-Embedder-Policy: require-corp" on the page and all of its assets.',
        };
      }
      if (!g.crypto || !g.crypto.subtle) return { ok: false, reason: 'crypto.subtle is unavailable (needs a secure context), so the package checksum cannot be verified.' };
      if (!g.navigator || !g.navigator.gpu) {
        return { ok: false, reason: 'WebGPU is not available in this browser (navigator.gpu is undefined). Use a recent Chrome or Edge, or enable WebGPU in your browser settings.' };
      }
      return { ok: true, reason: null };
    } catch (e) {
      return { ok: false, reason: `Capability check failed: ${(e && e.message) || e}` };
    }
  }

  get elapsedMs() {
    const r = this._run;
    return r && r.guestStartedAt ? performance.now() - r.guestStartedAt : 0;
  }

  _set(state, text) {
    this.state = state;
    this.lastText = text;
    try {
      this.onStatus(state, text);
    } catch (e) {
      console.error('onStatus handler failed', e);
    }
  }

  _log(stream, level, text, t) {
    const line = { seq: ++this._seq, ts: new Date(t || Date.now()).toISOString(), stream, level, text };
    try {
      this.onLog(line);
    } catch (e) {
      console.error('onLog handler failed', e);
    }
  }
  _event(level, text) {
    this._log('event', level, `[preview] ${text}`);
  }

  async play() {
    if (this._destroyed) return;
    if (this._run && !this._run.done) return; // already busy
    this._revokeUrls();
    this._seq = 0;
    const run = new Run(++this._runId);
    this._run = run;
    this.lastStats = null;
    const caps = this.capabilities();
    if (!caps.ok) {
      run.done = true;
      this._set('failed', caps.reason);
      return;
    }
    this._set('loading', 'Loading preview description...');
    this.onProgress(null);
    try {
      await this._play(run);
    } catch (e) {
      if (run.done) return; // stopped meanwhile
      await this._abort(run, 'failed', (e && e.message) || String(e));
    }
  }

  async _play(run) {
    const sig = run.ac.signal;
    const alive = () => !run.done;

    // 1. preview description
    const desc = await this._getJSON(`${this.apiBase}/jobs/${encodeURIComponent(this.jobId)}/preview`, sig);
    if (!alive()) return;
    if (!desc || !desc.package || !desc.package.url) throw new Error('The preview description has no package URL (is this job previewable?).');
    for (const n of desc.notes || []) this._event('info', String(n));
    const inputs = Array.isArray(desc.inputs) ? desc.inputs : [];
    const declared = inputs.reduce((a, i) => a + (Number(i.size) || 0), 0);
    if (declared > INPUT_CAP_BYTES) {
      throw new Error(
        `Preview refused: the job's inputs total ${fmtMiB(declared)}, above the preview cap of ${fmtMiB(INPUT_CAP_BYTES)}. The guest needs all of its inputs, so it cannot be run on a partial copy.`,
      );
    }
    if (Number(desc.package.size) > PACKAGE_CAP_BYTES) throw new Error(`Preview refused: the package is ${fmtMiB(desc.package.size)}, above the preview cap of ${fmtMiB(PACKAGE_CAP_BYTES)}.`);

    // 2. package: fetch + sha256
    this._set('loading', `Downloading package (${fmtMiB(Number(desc.package.size) || 0)})...`);
    const pkgBytes = await this._fetchBytes(desc.package.url, sig, { cap: PACKAGE_CAP_BYTES, expected: Number(desc.package.size) || 0, label: 'package' });
    if (!alive()) return;
    const wantSha = String(desc.package.sha256 || '')
      .replace(/^sha256:/i, '')
      .toLowerCase();
    if (!/^[0-9a-f]{64}$/.test(wantSha)) throw new Error('The preview description has no valid package sha256; refusing to run an unverified package.');
    const gotSha = hex(await crypto.subtle.digest('SHA-256', pkgBytes));
    if (!alive()) return;
    if (gotSha !== wantSha) throw new Error(`Package checksum mismatch: expected sha256 ${wantSha}, downloaded ${gotSha}. Refusing to run it.`);
    this._event('info', `package ${fmtMiB(pkgBytes.length)}, sha256 ${gotSha.slice(0, 12)}... verified`);

    // 3. unpack + manifest
    let files;
    let manifest;
    try {
      files = readTar(pkgBytes);
      const mb = files.get('manifest.json');
      if (!mb) throw new Error('package has no manifest.json');
      manifest = parseManifest(mb);
    } catch (e) {
      throw new Error(`Cannot read the package: ${e.message}`);
    }
    const wasm = files.get(manifest.entry);
    if (!wasm) throw new Error(`Cannot read the package: entry "${manifest.entry}" not found in the package`);
    const limits = { ...manifest.limits };
    for (const [k, val] of Object.entries(desc.limits || {})) {
      if (typeof val === 'number' && val > 0 && k in limits) limits[k] = val;
    }
    if (limits.max_memory_pages > 65536) limits.max_memory_pages = 65536;
    let imps;
    try {
      imps = wasmImports(wasm);
    } catch (e) {
      throw new Error(`Cannot read ${manifest.entry}: ${e.message}`);
    }
    run.usesGpu = imps.some((i) => i.module === 'gpu');
    run.limits = limits;

    // 4. inputs
    const loaded = [];
    if (inputs.length) {
      let got = 0;
      const total = declared;
      const queue = inputs.slice();
      const worker = async () => {
        while (queue.length && alive()) {
          const inp = queue.shift();
          const bytes = await this._fetchBytes(inp.url, sig, {
            cap: INPUT_CAP_BYTES - got,
            expected: Number(inp.size) || 0,
            label: `input ${inp.path}`,
            onBytes: (n) => {
              got += n;
              const now = performance.now();
              if (now - run.lastStatusAt > 250) {
                run.lastStatusAt = now;
                this._set('loading', `Downloading inputs ${fmtMiB(got)} / ${fmtMiB(total)}...`);
              }
            },
          });
          loaded.push({ path: String(inp.path), buffer: bytes.buffer });
        }
      };
      await Promise.all([worker(), worker(), worker()]);
      if (!alive()) return;
      this._event('info', `${inputs.length} input file(s), ${fmtMiB(got)} fetched`);
    }

    // 5. GPU service
    let gpuInfo = null;
    let gpuLimits = null;
    run.sab = new SharedArrayBuffer(SAB_BYTES);
    run.v = views(run.sab);
    if (run.usesGpu) {
      this._set('loading', 'Starting the GPU (requesting a WebGPU device)...');
      const w = new Worker(new URL('./gpu-worker.js', import.meta.url), { type: 'module', name: 'gpurun-gpu' });
      run.gpu = w;
      const ready = await new Promise((resolve, reject) => {
        const t = setTimeout(() => reject(new Error(`The WebGPU device did not start within ${GPU_INIT_TIMEOUT_MS / 1000} s.`)), GPU_INIT_TIMEOUT_MS);
        sig.addEventListener('abort', () => {
          clearTimeout(t);
          reject(new Error('stopped'));
        });
        w.onerror = (e) => {
          clearTimeout(t);
          reject(new Error(`The GPU worker failed to start: ${e.message || 'script error'}`));
        };
        w.onmessage = (ev) => {
          const m = ev.data;
          if (m.type === 'ready') {
            clearTimeout(t);
            resolve(m);
          } else if (m.type === 'init-error') {
            clearTimeout(t);
            reject(new Error(m.text));
          } else if (m.type === 'log') this._event(m.level, m.text);
        };
        w.postMessage({ type: 'init', sab: run.sab });
      });
      if (!alive()) return;
      gpuInfo = ready.info;
      gpuLimits = ready.limits;
      this._event('info', `WebGPU adapter: ${adapterName(gpuInfo)}`);
      w.onerror = (e) => this._onFatal(run, `The GPU worker crashed: ${e.message || 'script error'}`);
      w.onmessage = (ev) => this._onGpuMessage(run, ev.data);
    }

    // 6. guest
    const tarBuf = pkgBytes.buffer;
    const fileList = [];
    for (const [path, view] of files) fileList.push({ path, offset: view.byteOffset - pkgBytes.byteOffset, length: view.length });
    const jobArgs = Array.isArray(desc.args) ? desc.args.map(String) : [];
    const spec = {
      job_id: String(this.jobId),
      name: manifest.name,
      attempt: 1,
      args: jobArgs,
      params: desc.params && typeof desc.params === 'object' ? desc.params : {},
      labels: { preview: 'browser' },
      submitter: 'browser-preview',
      limits: { timeout_seconds: limits.timeout_seconds, heartbeat_timeout_seconds: limits.heartbeat_timeout_seconds, max_output_bytes: 1024 * MiB },
      inputs: loaded.map((i) => i.path).sort(),
    };
    const nav = globalThis.navigator;
    const node = {
      name: 'browser-preview',
      hostname: 'browser',
      os: (nav.userAgentData && nav.userAgentData.platform) || nav.platform || 'browser',
      arch: 'wasm32',
      cpu_cores: nav.hardwareConcurrency || 1,
      cpu_slots: 1,
      cpu_slot_ids: [0],
      memory_bytes: Math.round((nav.deviceMemory || 0) * 1024 * MiB),
      gpu: gpuInfo
        ? {
            index: 0,
            name: adapterName(gpuInfo),
            vendor: gpuInfo.vendor,
            backend: 'WebGPU',
            device_type: gpuInfo.isFallback ? 'cpu' : 'unknown',
            driver: gpuInfo.description || gpuInfo.architecture,
            max_buffer_size: gpuLimits.maxBufferSize,
            max_storage_binding_size: gpuLimits.maxStorageBufferBindingSize,
            max_invocations_per_workgroup: gpuLimits.maxComputeInvocationsPerWorkgroup,
          }
        : null,
      abi_version: 1,
      version: 'browser-preview',
      labels: { preview: 'browser', runtime: 'webgpu' },
    };
    const guest = new Worker(new URL('./guest-worker.js', import.meta.url), { type: 'module', name: 'gpurun-guest' });
    run.guest = guest;
    guest.onerror = (e) => this._onFatal(run, `The guest worker crashed: ${e.message || 'script error'}`);
    guest.onmessage = (ev) => this._onGuestMessage(run, ev.data);
    const transfer = [...loaded.map((i) => i.buffer)];
    // the tar buffer is transferred too (the guest reads /pkg and the wasm out of it)
    transfer.push(tarBuf);
    run.startedAt = run.guestStartedAt = performance.now();
    run.lastLive = run.startedAt;
    this._set('running', `Running on your machine (${run.usesGpu ? adapterName(gpuInfo) : 'CPU only'})`);
    guest.postMessage(
      {
        type: 'start',
        sab: run.sab,
        tar: tarBuf,
        files: fileList,
        wasmOffset: wasm.byteOffset - pkgBytes.byteOffset,
        wasmLength: wasm.length,
        inputs: loaded,
        spec,
        node,
        args: [manifest.name, ...manifest.args, ...jobArgs],
        maxPages: limits.max_memory_pages,
        usesGpu: run.usesGpu,
        gpuLimits,
      },
      transfer,
    );
    run.timer = setInterval(() => this._poll(run), POLL_MS);
    run.wdTimer = setInterval(() => this._watchdog(run), WATCHDOG_MS);
  }

  // ---- worker messages -------------------------------------------------------------------

  _onGuestMessage(run, m) {
    if (run.id !== this._run.id) return;
    switch (m.type) {
      case 'log':
        if (run.done && !run.finishing) return;
        for (const l of m.lines) this._log(l.stream, l.level, l.text, l.t);
        break;
      case 'fatal':
        this._onFatal(run, m.text);
        break;
      case 'started':
        run.guestStartedAt = run.lastLive = performance.now(); // the watchdog clock starts after compilation, as natively
        if (m.memory) this._event('info', `guest memory: initial ${m.memory.min} pages, limit ${m.memory.max} pages`);
        break;
      case 'exited':
        this._onExited(run, m);
        break;
      default:
        break;
    }
  }

  _onGpuMessage(run, m) {
    if (run.id !== this._run.id) return;
    if (m.type === 'fatal') this._onFatal(run, m.text);
    else if (m.type === 'log') this._event(m.level, m.text);
  }

  /** A GPU error: the guest is stopped, the state becomes failed. Wait briefly for the guest to hand over /out. */
  _onFatal(run, text) {
    if (run.done || run.fatalText) return;
    run.fatalText = text;
    run.finishing = true;
    run.fatalTimer = setTimeout(() => this._finish(run, { kind: 'fatal', code: 70, text, outputs: [] }), 1500);
  }

  _onExited(run, m) {
    if (run.done && !run.finishing) return;
    this._finish(run, m);
  }

  async _finish(run, m) {
    if (run.finishingDone) return;
    run.finishingDone = true;
    run.done = true;
    clearTimeout(run.fatalTimer);
    this._stopTimers(run);
    this._poll(run, true);
    const elapsed = performance.now() - run.guestStartedAt;
    run.stats = { elapsedMs: elapsed, ...(m.stats || {}), gpuSubmits: Atomics.load(run.v.ctrl, W.GPU_PROG) };
    this.lastStats = run.stats;
    let shmText = null; // read before the shared buffer is released
    if (run.v && (m.kind === 'fatal' || run.fatalText)) {
      for (let i = 0; i < 100 && (shmText = fatalText(run.v)) === null; i++) await new Promise((r) => setTimeout(r, 5));
    }
    const urls = [];
    const outs = [];
    for (const o of m.outputs || []) {
      const url = URL.createObjectURL(new Blob([o.buffer], { type: 'application/octet-stream' }));
      urls.push(url);
      outs.push({ path: o.path, size: o.size, downloadUrl: url });
    }
    this._urls.push(...urls);
    await this._teardown(run);
    const secs = (elapsed / 1000).toFixed(1);
    let state;
    let text;
    if (run.fatalText || m.kind === 'fatal') {
      state = 'failed';
      text = run.fatalText || shmText || m.text || 'GPU error';
    } else if (m.kind === 'exit' && m.code === 0) {
      state = 'finished';
      text = `Finished in ${secs} s (exit code 0)`;
    } else if (m.kind === 'exit') {
      state = 'failed';
      text = `The guest exited with code ${m.code} after ${secs} s`;
    } else if (m.kind === 'stop') {
      state = 'stopped';
      text = 'Stopped';
    } else {
      state = 'failed';
      text = m.text || `The guest ended abnormally (${m.kind})`;
    }
    if (state === 'finished' && run.hadTotal && run.lastFrac !== 1) this.onProgress(1);
    try {
      this.onOutputs(outs);
    } catch (e) {
      console.error('onOutputs handler failed', e);
    }
    this._set(state, text);
  }

  // ---- polling: progress + liveness ---------------------------------------------------------

  _poll(run, final = false) {
    if (!run.v || (run.done && !final)) return;
    const c = run.v.ctrl;
    const hb = Atomics.load(c, W.HB_COUNT);
    const prog = Atomics.load(c, W.GPU_PROG);
    const now = performance.now();
    if (hb !== run.lastHb || prog !== run.lastProg) {
      run.lastLive = now;
      if (hb !== run.lastHb) {
        const step = run.v.f64[F64.HB_STEP];
        const total = run.v.f64[F64.HB_TOTAL];
        const frac = total > 0 ? Math.max(0, Math.min(1, step / total)) : null;
        if (total > 0) run.hadTotal = true;
        if (frac !== run.lastFrac) {
          run.lastFrac = frac;
          try {
            this.onProgress(frac);
          } catch (e) {
            console.error('onProgress handler failed', e);
          }
        }
      }
      run.lastHb = hb;
      run.lastProg = prog;
    }
  }

  _watchdog(run) {
    if (run.done || !run.v) return;
    this._poll(run);
    const now = performance.now();
    const l = run.limits;
    // Liveness is the most recent of: guest start, a heartbeat call, GPU progress (SPEC.md "Guest liveness watchdog").
    // Only guests that import the gpu module can heartbeat, so CPU-only guests have no watchdog (as natively).
    if (run.usesGpu && l.heartbeat_timeout_seconds > 0) {
      const age = now - run.lastLive;
      if (age > l.heartbeat_timeout_seconds * 1000) {
        this._abort(
          run,
          'failed',
          `The preview stopped the guest: no heartbeat and no GPU progress for ${(age / 1000).toFixed(1)} s (limit ${l.heartbeat_timeout_seconds} s, from the package manifest's heartbeat_timeout_seconds).`,
        );
        return;
      }
    }
    if (l.timeout_seconds > 0 && now - run.guestStartedAt > l.timeout_seconds * 1000) {
      this._abort(run, 'failed', `The preview stopped the guest: the package's timeout_seconds (${l.timeout_seconds} s) elapsed.`);
    }
  }

  _stopTimers(run) {
    clearInterval(run.timer);
    clearInterval(run.wdTimer);
    run.timer = run.wdTimer = null;
  }

  // ---- stop / teardown ---------------------------------------------------------------------

  /** Terminate everything immediately (no outputs) and end in `state`. */
  async _abort(run, state, text) {
    if (run.done) return;
    run.done = true;
    run.ac.abort();
    clearTimeout(run.fatalTimer);
    this._stopTimers(run);
    this._set('stopping', state === 'stopped' ? 'Stopping...' : 'Stopping the guest...');
    run.stats = { elapsedMs: run.guestStartedAt ? performance.now() - run.guestStartedAt : 0, gpuSubmits: run.v ? Atomics.load(run.v.ctrl, W.GPU_PROG) : 0 };
    this.lastStats = run.stats;
    await this._teardown(run);
    this._set(state, text);
  }

  async stop() {
    const run = this._run;
    if (!run || run.done) return;
    await this._abort(run, 'stopped', 'Stopped');
  }

  /** Destroy the GPU device and terminate both workers; frees the shared buffer and guest memory. */
  async _teardown(run) {
    if (run.guest) {
      run.guest.onmessage = run.guest.onerror = null;
      run.guest.terminate();
      run.guest = null;
    }
    if (run.v) {
      // wake anything still blocked in the shared buffer
      Atomics.store(run.v.ctrl, W.STOP, 1);
      Atomics.notify(run.v.ctrl, W.TAIL);
      Atomics.notify(run.v.ctrl, W.RESP_SEQ);
    }
    if (run.gpu) {
      const gw = run.gpu;
      run.gpu = null;
      await new Promise((resolve) => {
        const t = setTimeout(resolve, 2000);
        gw.onerror = null;
        gw.onmessage = (ev) => {
          if (ev.data && ev.data.type === 'destroyed') {
            run.stats.gpuService = ev.data.stats;
            clearTimeout(t);
            resolve();
          }
        };
        try {
          gw.postMessage({ type: 'destroy' });
        } catch (_) {
          resolve();
        }
      });
      gw.terminate();
    }
    run.sab = null;
    run.v = null;
  }

  _revokeUrls() {
    for (const u of this._urls) URL.revokeObjectURL(u);
    this._urls = [];
  }

  destroy() {
    this._destroyed = true;
    const run = this._run;
    if (run && !run.done) {
      this._abort(run, 'stopped', 'Stopped').finally(() => this._revokeUrls());
    } else {
      this._revokeUrls();
    }
  }

  // ---- network ---------------------------------------------------------------------------

  async _getJSON(url, signal) {
    const r = await fetch(url, { signal, credentials: 'same-origin', headers: { Accept: 'application/json' } });
    if (!r.ok) throw new Error(await httpError(r, 'preview description'));
    try {
      return await r.json();
    } catch (e) {
      throw new Error(`The preview description is not valid JSON: ${e.message}`);
    }
  }

  async _fetchBytes(url, signal, { cap, expected, label, onBytes }) {
    const u = new URL(url, globalThis.location.href);
    if (u.origin !== globalThis.location.origin) throw new Error(`Refusing to fetch ${label} from another origin (${u.origin}); the preview is same-origin only.`);
    const r = await fetch(u.href, { signal, credentials: 'same-origin' });
    if (!r.ok) throw new Error(await httpError(r, label));
    const len = Number(r.headers.get('content-length')) || expected || 0;
    if (len > cap) throw new Error(`Preview refused: ${label} is ${fmtMiB(len)}, above the remaining preview cap of ${fmtMiB(Math.max(0, cap))}.`);
    // With a known length, stream straight into one preallocated buffer (no 2x peak); otherwise collect chunks.
    let out = len > 0 ? new Uint8Array(len) : null;
    const chunks = [];
    let got = 0;
    const reader = r.body.getReader();
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      if (got + value.length > cap) {
        reader.cancel().catch(() => {});
        throw new Error(`Preview refused: ${label} is larger than the preview cap of ${fmtMiB(cap)}.`);
      }
      if (out && got + value.length <= out.length) out.set(value, got);
      else {
        if (out) {
          chunks.push(out.slice(0, got)); // the server sent more than it announced
          out = null;
        }
        chunks.push(value);
      }
      got += value.length;
      if (onBytes) onBytes(value.length);
    }
    if (expected && got !== expected) throw new Error(`${label} is ${got} bytes but the preview description says ${expected}.`);
    if (!out || got !== out.length) {
      const all = new Uint8Array(got);
      let o = 0;
      for (const c of out ? [out.subarray(0, got)] : chunks) {
        all.set(c, o);
        o += c.length;
      }
      out = all;
    }
    return out;
  }
}

async function httpError(r, what) {
  let detail = '';
  try {
    const j = await r.json();
    if (j && j.error && j.error.message) detail = `: ${j.error.message}`;
  } catch (_) {
    /* not JSON */
  }
  if (r.status === 401 || r.status === 403) return `Not allowed to fetch the ${what} (HTTP ${r.status}); log in again${detail}`;
  return `Could not fetch the ${what}: HTTP ${r.status} ${r.statusText}${detail}`;
}

function adapterName(info) {
  if (!info) return 'no GPU';
  return [info.vendor, info.architecture, info.description].filter(Boolean).join(' ') || 'WebGPU adapter';
}

function hex(buf) {
  return [...new Uint8Array(buf)].map((b) => b.toString(16).padStart(2, '0')).join('');
}
