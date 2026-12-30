// guest-worker.js: runs the wasm guest. It blocks (Atomics.wait) in `gpu` imports while the GPU service
// worker does the async WebGPU work. The guest is given exactly two import modules, `gpu` (guest-gpu.js)
// and `wasi_snapshot_preview1` (wasi.js); any other import makes instantiation fail. By construction a
// wasm module can only call the functions in its import object, so it has no way to reach fetch,
// postMessage, the DOM, cookies or storage: none of them is in that object, and the WASI shim only
// touches the in-memory filesystem owned by this worker.
//
// Messages in: {type:'start', ...} (see player.js). Messages out: log{lines}, fatal{text}, exited{...}.

import { GuestExit, W, F64, views } from './ring.js';
import { MemFS, makeWasi } from './wasi.js';
import { makeGpuImports } from './guest-gpu.js';
import { capMemory, wasmImports } from './wasm.js';

const enc = new TextEncoder();

self.onmessage = (ev) => {
  if (ev.data && ev.data.type === 'start') {
    main(ev.data).catch((e) => {
      console.error(e);
      self.postMessage({ type: 'exited', kind: 'error', code: 1, text: `Cannot run the guest: ${(e && e.message) || e}`, outputs: [] });
    });
  }
};

async function main(m) {
  const v = views(m.sab);
  let batch = [];
  let lastFlush = performance.now();
  const flush = () => {
    if (batch.length) {
      self.postMessage({ type: 'log', lines: batch });
      batch = [];
    }
    lastFlush = performance.now();
  };
  const emitLog = (stream, level, text) => {
    batch.push({ stream, level, text, t: Date.now() });
    if (batch.length >= 256) flush();
  };
  const tick = () => {
    if (batch.length && performance.now() - lastFlush > 50) flush();
  };

  // ---- filesystem ----
  const fs = new MemFS();
  const pkgRoot = fs.mountDir('/pkg', true);
  const inRoot = fs.mountDir('/in', true);
  const outRoot = fs.mountDir('/out', false);
  fs.mountDir('/ckpt', false);
  fs.mountDir('/tmp', false);
  const jobRoot = fs.mountDir('/job', true);
  const nodeRoot = fs.mountDir('/node', true);
  for (const f of m.files) fs.addFile(pkgRoot, f.path, new Uint8Array(m.tar, f.offset, f.length));
  for (const f of m.inputs) fs.addFile(inRoot, f.path, new Uint8Array(f.buffer));
  fs.addFile(jobRoot, 'spec.json', enc.encode(JSON.stringify(m.spec, null, 2) + '\n'));
  fs.addFile(nodeRoot, 'info.json', enc.encode(JSON.stringify(m.node, null, 2) + '\n'));

  // ---- module ----
  const wasmBytes = new Uint8Array(m.tar, m.wasmOffset, m.wasmLength);
  const declared = wasmImports(wasmBytes);
  const capped = capMemory(wasmBytes, m.maxPages);
  const module = await WebAssembly.compile(capped.bytes);

  let memory = null;
  const getMemory = () => memory;
  const wasiPart = makeWasi({
    fs,
    args: m.args,
    env: [],
    getMemory,
    onLine: (stream, text) => emitLog(stream, stream === 'stderr' ? 'warn' : 'info', text),
    sleepNs: (ns) => {
      if (ns < 20000) return;
      let ms = ns / 1e6;
      const end = performance.now() + ms;
      while (ms > 0) {
        const r = Atomics.wait(v.ctrl, W.FATAL, 0, Math.min(ms, 100));
        if (r === 'not-equal') throw new GuestExit('fatal', 70);
        ms = end - performance.now();
      }
    },
    onActivity: tick,
  });
  const impObj = { wasi_snapshot_preview1: wasiPart.wasi };
  let gpuPart = null;
  if (m.usesGpu) {
    gpuPart = makeGpuImports({
      sab: m.sab,
      limits: m.gpuLimits,
      getMemory,
      emitLog,
      postFatal: (text) => self.postMessage({ type: 'fatal', text }),
      tick,
    });
    impObj.gpu = gpuPart.imports;
  }
  if (m.maxPages > 32768) {
    // pointers can exceed 2 GiB (negative i32 in JS): normalise every integer argument to unsigned
    for (const mod of Object.keys(impObj)) {
      for (const name of Object.keys(impObj[mod])) {
        const f = impObj[mod][name];
        impObj[mod][name] = (...a) => f(...a.map((x) => (typeof x === 'number' ? x >>> 0 : x)));
      }
    }
  }
  const missing = declared.filter((i) => !(i.kind === 'func' && impObj[i.module] && typeof impObj[i.module][i.name] === 'function'));
  if (missing.length) {
    const list = missing.map((i) => `${i.module}.${i.name}`).join(', ');
    throw new Error(`the guest imports functions the preview runtime does not provide: ${list} (only the "gpu" module and WASI preview1 are available)`);
  }

  const result = { kind: 'exit', code: 0, text: '' };
  try {
    const instance = await WebAssembly.instantiate(module, impObj);
    memory = instance.exports.memory;
    if (!(memory instanceof WebAssembly.Memory)) throw new Error('the guest does not export its memory');
    if (typeof instance.exports._start !== 'function') throw new Error('the guest has no _start export (reactor modules are not supported)');
    self.postMessage({ type: 'started', memory: capped.memory });
    instance.exports._start();
  } catch (e) {
    if (e instanceof GuestExit) {
      result.kind = e.kind;
      result.code = e.code;
      result.text = e.kind === 'fatal' && e.message !== 'fatal 70' ? e.message : '';
    } else if (e instanceof WebAssembly.RuntimeError) {
      result.kind = 'trap';
      result.code = 1;
      result.text = `guest trapped: ${e.message}`;
    } else {
      result.kind = 'trap';
      result.code = 1;
      result.text = `guest failed: ${(e && e.message) || e}`;
    }
  }
  if (gpuPart && result.kind === 'exit') {
    try {
      gpuPart.finalSync();
    } catch (e) {
      if (!(e instanceof GuestExit) || e.kind !== 'fatal') throw e;
      result.kind = 'fatal';
      result.code = 70;
      result.text = '';
    }
  }
  wasiPart.flushOutput();
  flush();

  // /out is collected whatever the outcome (DIST.md section 2); a stopped run is terminated, so it has no outputs.
  const outputs = [];
  const transfer = [];
  for (const { path, node } of fs.files(outRoot)) {
    let buf;
    const d = node.data || new Uint8Array(0);
    if (d.byteOffset === 0 && d.buffer.byteLength === node.size) buf = d.buffer;
    else if (typeof d.buffer.transfer === 'function' && d.byteOffset === 0) buf = d.buffer.transfer(node.size);
    else buf = d.slice(0, node.size).buffer;
    outputs.push({ path, size: node.size, buffer: buf });
    transfer.push(buf);
  }
  self.postMessage(
    {
      type: 'exited',
      kind: result.kind,
      code: result.code,
      text: result.text,
      outputs,
      stats: { gpu: gpuPart ? gpuPart.stats() : null, bytesWritten: v.f64[F64.BYTES_WRITTEN], bytesRead: v.f64[F64.BYTES_READ] },
    },
    transfer,
  );
}
