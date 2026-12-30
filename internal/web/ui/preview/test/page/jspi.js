// JSPI (WebAssembly.Suspending / promising) evaluation for the preview runtime. Measures
//  1. availability,
//  2. the cost of one suspend/resume round trip vs one Atomics ring round trip (both measured in a worker),
//  3. whether a real Go wasip1 guest can be suspended inside a `gpu` import (the `hang` test guest calls gpu.Sync()).
import { readTar } from '/preview/tar.js';
import { MemFS, makeWasi } from '/preview/wasi.js';
import { GuestExit } from '/preview/ring.js';

// (module (import "e" "f" (func (result i32))) (func (export "run") (param i32) (result i32) (local i32)
//   loop call 0; drop; i++ ; br_if (i < n) end; local.get 1))
const loopWasm = new Uint8Array([
  0, 0x61, 0x73, 0x6d, 1, 0, 0, 0,
  1, 10, 2, 0x60, 0, 1, 0x7f, 0x60, 1, 0x7f, 1, 0x7f, // types
  2, 7, 1, 1, 0x65, 1, 0x66, 0, 0, // import e.f : type 0
  3, 2, 1, 1, // func: type 1
  7, 7, 1, 3, 0x72, 0x75, 0x6e, 0, 1, // export run
  10, 28, 1, 26, 1, 1, 0x7f, 0x03, 0x40, 0x10, 0, 0x1a, 0x20, 1, 0x41, 1, 0x6a, 0x21, 1, 0x20, 1, 0x20, 0, 0x49, 0x0d, 0, 0x0b, 0x20, 1, 0x0b,
]);

const workerSrc = `
const loopWasm = new Uint8Array(${JSON.stringify([...loopWasm])});
self.onmessage = async (ev) => {
  const out = {};
  const N = 200000;
  out.jspiAvailable = typeof WebAssembly.Suspending === 'function' && typeof WebAssembly.promising === 'function';
  if (out.jspiAvailable) {
    const f = new WebAssembly.Suspending(() => Promise.resolve(1));
    const inst = await WebAssembly.instantiate(loopWasm, { e: { f } });
    const run = WebAssembly.promising(inst.instance.exports.run);
    await run(1000);
    const t0 = performance.now();
    await run(N);
    out.jspi_us_per_roundtrip = ((performance.now() - t0) * 1000) / N;
    // the realistic case: the awaited work completes in a later event-loop task (like a WebGPU promise would)
    const ch = new MessageChannel();
    const fm = new WebAssembly.Suspending(() => new Promise((res) => { ch.port1.onmessage = () => res(1); ch.port2.postMessage(0); }));
    const instm = await WebAssembly.instantiate(loopWasm, { e: { f: fm } });
    const runm = WebAssembly.promising(instm.instance.exports.run);
    await runm(1000);
    const NM = 50000;
    const tm = performance.now();
    await runm(NM);
    out.jspi_us_per_roundtrip_macrotask = ((performance.now() - tm) * 1000) / NM;
    // sync (non-suspending) import for comparison: pure wasm->JS call cost
    const g = () => 1;
    const inst2 = await WebAssembly.instantiate(loopWasm, { e: { f: g } });
    const t1 = performance.now();
    inst2.instance.exports.run(N * 10);
    out.plain_import_us_per_call = ((performance.now() - t1) * 1000) / (N * 10);
  }
  // Atomics ring-style ping-pong with a second worker (consumer uses waitAsync like the GPU service)
  const sab = new SharedArrayBuffer(64);
  const c = new Int32Array(sab);
  const peer = new Worker(URL.createObjectURL(new Blob([\`
    self.onmessage = async (e) => {
      const c = new Int32Array(e.data);
      let seen = 0;
      for (;;) {
        // wait for request counter c[0] to move, answer in c[1]
        let v = Atomics.load(c, 0);
        while (v === seen) { const r = Atomics.waitAsync(c, 0, seen); if (r.async) await r.value; v = Atomics.load(c, 0); }
        seen = v; if (v < 0) return;
        Atomics.store(c, 1, v); Atomics.notify(c, 1);
      }
    };\`], { type: 'text/javascript' })));
  peer.postMessage(sab);
  await new Promise((r) => setTimeout(r, 50));
  const M = 20000;
  const t2 = performance.now();
  for (let i = 1; i <= M; i++) {
    Atomics.store(c, 0, i); Atomics.notify(c, 0);
    while (Atomics.load(c, 1) !== i) Atomics.wait(c, 1, i - 1, 1000);
  }
  out.ring_us_per_roundtrip = ((performance.now() - t2) * 1000) / M;
  Atomics.store(c, 0, -1); Atomics.notify(c, 0); peer.terminate();
  self.postMessage(out);
};
`;

async function measureInWorker() {
  const w = new Worker(URL.createObjectURL(new Blob([workerSrc], { type: 'text/javascript' })));
  return new Promise((res, rej) => {
    w.onmessage = (e) => {
      res(e.data);
      w.terminate();
    };
    w.onerror = (e) => rej(new Error(e.message));
    w.postMessage(1);
  });
}

/** Run the Go `hang` guest on the main thread with its gpu.sync import suspended through JSPI. */
async function goGuestThroughJSPI() {
  const desc = await (await fetch('/api/v1/jobs/hang/preview')).json();
  const tar = new Uint8Array(await (await fetch(desc.package.url)).arrayBuffer());
  const files = readTar(tar);
  const fs = new MemFS();
  const pkg = fs.mountDir('/pkg', true);
  for (const [p, d] of files) fs.addFile(pkg, p, d);
  const lines = [];
  let done = false;
  let mem = null;
  const { wasi } = makeWasi({
    fs,
    args: ['hang'],
    env: [],
    getMemory: () => mem,
    onLine: (s, t) => {
      lines.push(t);
      if (/one sync done/.test(t)) done = true;
    },
    sleepNs: () => {
      if (done) throw new GuestExit('exit', 0);
    },
  });
  let handle = 1;
  const suspendedCalls = { sync: 0 };
  const gpu = {
    buffer_create: () => handle++,
    sync: new WebAssembly.Suspending(async () => {
      suspendedCalls.sync++;
      await new Promise((r) => setTimeout(r, 20)); // a real async wait (the event loop runs while the guest is suspended)
      return 0;
    }),
  };
  const m = await WebAssembly.compile(files.get('main.wasm'));
  const need = WebAssembly.Module.imports(m).filter((i) => i.module === 'gpu').map((i) => i.name);
  for (const n of need) if (!gpu[n]) gpu[n] = () => 0;
  const inst = await WebAssembly.instantiate(m, { wasi_snapshot_preview1: wasi, gpu });
  mem = inst.exports.memory;
  let ticks = 0;
  const iv = setInterval(() => ticks++, 5);
  let exit = null;
  try {
    await WebAssembly.promising(inst.exports._start)();
  } catch (e) {
    exit = e instanceof GuestExit ? `exit ${e.code}` : String(e);
  }
  clearInterval(iv);
  return { gpuImports: need, suspendedSyncCalls: suspendedCalls.sync, eventLoopTicksWhileSuspended: ticks, output: lines, ended: exit };
}

window.jspiProbe = async () => {
  const out = { features: { Suspending: typeof WebAssembly.Suspending, promising: typeof WebAssembly.promising, waitAsync: typeof Atomics.waitAsync } };
  out.microbench = await measureInWorker();
  try {
    out.go = await goGuestThroughJSPI();
  } catch (e) {
    out.go = { error: String((e && e.stack) || e) };
  }
  return out;
};
window.jspiProbe.micro = measureInWorker;
window.jspiProbe.go = goGuestThroughJSPI;
window.harnessReady = true;
