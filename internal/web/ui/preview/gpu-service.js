// gpu-service.js: executes the guest's `gpu` ABI calls on a WebGPU device. Runs in its own worker
// (gpu-worker.js) and consumes the command ring written by the guest worker (ring.js).
//
// Semantics follow internal/abi + internal/gpu/wgpu.go:
//   * dispatch only records; every other call first submits the recorded work (call order is kept
//     because the ring is FIFO and this service is a single consumer);
//   * dispatches are recorded into one compute pass per chunk; chunks are submitted when full (adaptive
//     size, aiming at ~60 ms of GPU work) and the number of chunks in flight is bounded, so a fast guest
//     cannot grow the queue without limit (the ring then fills and the guest blocks in `dispatch`);
//   * every GPU error is fatal (fail-fast): it is recorded once with reportFatal() and the service stops;
//   * errors are collected with error scopes around each submission window, so a validation error in a
//     dispatch is reported by the next call that waits (sync / buffer_read / shader_create ...) or when the
//     chunk's scopes are popped, with the exact WebGPU message.

import { OP, W, F64, RING_CAP, RESP_CAP, RingConsumer, reportFatal, views } from './ring.js';

const ERRNO = { INVALID: 1, RANGE: 2, VALIDATION: 3, DEVICE: 4, OTHER: 5 };
const MAX_INFLIGHT = 3; // submitted chunks that may be unfinished
const MIN_CHUNK = 1;
const MAX_CHUNK = 256;
const TARGET_CHUNK_MS = 60;

const textDecoder = new TextDecoder();

function yieldToEventLoop() {
  return new Promise((resolve) => {
    const ch = yieldToEventLoop.ch || (yieldToEventLoop.ch = new MessageChannel());
    ch.port1.onmessage = () => resolve();
    ch.port2.postMessage(0);
  });
}

class ServiceError extends Error {
  constructor(op, errno, msg) {
    super(msg);
    this.op = op;
    this.errno = errno;
  }
}

export class GpuService {
  /**
   * @param {SharedArrayBuffer} sab
   * @param {{onFatal:(text:string)=>void, onLog:(level:string,text:string)=>void}} hooks
   */
  constructor(sab, hooks) {
    this.sab = sab;
    this.v = views(sab);
    this.cons = new RingConsumer(sab);
    this.hooks = hooks;
    this.device = null;
    this.adapter = null;
    this.info = null;
    this.limits = null;
    this.buffers = new Map(); // handle -> {buf, size, alloc, uniform, groups:Set<string>}
    this.shaders = new Map(); // handle -> GPUShaderModule
    this.pipelines = new Map(); // handle -> {pipe, layout, groups:Set<string>}
    this.groups = new Map(); // key -> {group, pipeline, buffers:number[]}
    this.enc = null;
    this.pass = null;
    this.passes = 0;
    this.lastPipe = null;
    this.lastGroup = null;
    this.win = null; // open error-scope window
    this.pending = []; // promises of popped windows
    this.inflight = []; // promises of unfinished submissions (FIFO)
    this.chunk = 8;
    this.staging = null;
    this.stagingSize = 0;
    this.dead = false;
    this.stats = { submits: 0, dispatches: 0, chunkMax: 0 };
  }

  // ---- setup / teardown ------------------------------------------------------------------

  async init() {
    const gpu = globalThis.navigator && globalThis.navigator.gpu;
    if (!gpu) throw new Error('navigator.gpu is not available in the GPU worker (WebGPU is missing or disabled)');
    const adapter = await gpu.requestAdapter({ powerPreference: 'high-performance' });
    if (!adapter) {
      throw new Error('WebGPU is present but no GPU adapter is available (requestAdapter returned null: blocklisted GPU or driver, or WebGPU disabled by policy)');
    }
    this.adapter = adapter;
    let info = adapter.info;
    if (!info && adapter.requestAdapterInfo) info = await adapter.requestAdapterInfo();
    this.info = {
      vendor: (info && info.vendor) || '',
      architecture: (info && info.architecture) || '',
      device: (info && info.device) || '',
      description: (info && info.description) || '',
      isFallback: !!(adapter.isFallbackAdapter || (info && info.isFallbackAdapter)),
    };
    // Ask for the adapter's maximum of every limit (the native backend does the same).
    const required = {};
    for (const k in adapter.limits) {
      const val = adapter.limits[k];
      if (typeof val === 'number') required[k] = val;
    }
    try {
      this.device = await adapter.requestDevice({ label: 'gpurun-preview', requiredLimits: required });
    } catch (e) {
      this.hooks.onLog('warn', `requestDevice with the adapter's maximum limits failed (${e && e.message}); using default limits`);
      this.device = await adapter.requestDevice({ label: 'gpurun-preview' });
    }
    const lim = {};
    for (const k in this.device.limits) {
      const val = this.device.limits[k];
      if (typeof val === 'number') lim[k] = val;
    }
    this.limits = lim;
    this.device.addEventListener('uncapturederror', (ev) => {
      ev.preventDefault && ev.preventDefault();
      const err = ev.error;
      this.fail('dispatch', err && err.constructor && err.constructor.name === 'GPUValidationError' ? ERRNO.VALIDATION : ERRNO.DEVICE, `uncaptured WebGPU error: ${err && err.message}`);
    });
    this.device.lost.then((l) => {
      if (l.reason === 'destroyed') return;
      this.fail('device', ERRNO.DEVICE, `GPU device lost (${l.reason}): ${l.message}`);
    });
    Atomics.store(this.v.ctrl, W.GPU_READY, 1);
    return { info: this.info, limits: this.limits };
  }

  limitsText() {
    const l = this.limits || {};
    const name = [this.info.vendor, this.info.architecture, this.info.description].filter(Boolean).join(' ') || 'unknown adapter';
    return (
      `[device: ${name}; maxBufferSize=${l.maxBufferSize}, maxStorageBufferBindingSize=${l.maxStorageBufferBindingSize}, ` +
      `maxUniformBufferBindingSize=${l.maxUniformBufferBindingSize}, maxComputeWorkgroupStorageSize=${l.maxComputeWorkgroupStorageSize}, ` +
      `maxComputeInvocationsPerWorkgroup=${l.maxComputeInvocationsPerWorkgroup}, maxComputeWorkgroupSizeX/Y/Z=${l.maxComputeWorkgroupSizeX}/${l.maxComputeWorkgroupSizeY}/${l.maxComputeWorkgroupSizeZ}, ` +
      `maxStorageBuffersPerShaderStage=${l.maxStorageBuffersPerShaderStage}, maxComputeWorkgroupsPerDimension=${l.maxComputeWorkgroupsPerDimension}]`
    );
  }

  destroy() {
    this.dead = true;
    try {
      for (const b of this.buffers.values()) b.buf.destroy();
      if (this.staging) this.staging.destroy();
      if (this.device) this.device.destroy();
    } catch (_) {
      /* best effort */
    }
    this.buffers.clear();
    this.shaders.clear();
    this.pipelines.clear();
    this.groups.clear();
    this.staging = null;
    this.enc = this.pass = null;
  }

  fail(op, errno, msg) {
    if (this.dead) return;
    this.dead = true;
    const text = `gpu ${op} failed (errno ${errno}): ${msg}`;
    if (reportFatal(this.v, text)) this.hooks.onFatal(text);
  }

  // ---- error-scope windows and submission ----------------------------------------------------

  openWindow() {
    if (this.win) return;
    const d = this.device;
    d.pushErrorScope('out-of-memory');
    d.pushErrorScope('internal');
    d.pushErrorScope('validation');
    this.win = { dispatches: 0, lastOp: '' };
  }

  /** Pop the open window's scopes; the returned promise resolves once they are checked. */
  closeWindow() {
    if (!this.win) return;
    const w = this.win;
    this.win = null;
    const d = this.device;
    const pv = d.popErrorScope();
    const pi = d.popErrorScope();
    const po = d.popErrorScope();
    const op = w.dispatches > 0 ? 'dispatch' : w.lastOp || 'submit';
    const p = Promise.all([pv, pi, po]).then(([v, i, o]) => {
      const e = v || i || o;
      if (e) {
        const kind = v ? 'validation' : i ? 'internal' : 'out-of-memory';
        const errno = v ? ERRNO.VALIDATION : ERRNO.DEVICE;
        this.fail(op, errno, `${kind} error: ${e.message} ${this.limitsText()}`);
      }
    });
    this.pending.push(p);
    p.then(() => {
      const i = this.pending.indexOf(p);
      if (i >= 0) this.pending.splice(i, 1);
    });
  }

  hasOpen() {
    return this.enc !== null || this.win !== null;
  }

  /** Finish the recorded chunk (if any), submit it, close the scope window. */
  submitChunk() {
    if (this.pass) {
      this.pass.end();
      this.pass = null;
    }
    if (this.enc) {
      const n = this.passes;
      const cb = this.enc.finish();
      this.enc = null;
      this.passes = 0;
      this.lastPipe = this.lastGroup = null;
      const wasIdle = this.inflight.length === 0;
      const t0 = performance.now();
      this.device.queue.submit([cb]);
      this.stats.submits++;
      const p = this.device.queue.onSubmittedWorkDone().then(() => {
        Atomics.add(this.v.ctrl, W.GPU_PROG, 1);
        const i = this.inflight.indexOf(p);
        if (i >= 0) this.inflight.splice(i, 1);
        if (wasIdle && n > 0) {
          // Latency of a chunk submitted to an empty queue ~ its GPU time: steer to ~60 ms chunks.
          const per = (performance.now() - t0) / n;
          const want = Math.round(TARGET_CHUNK_MS / Math.max(per, 0.005));
          this.chunk = Math.max(MIN_CHUNK, Math.min(MAX_CHUNK, Math.round((this.chunk + want) / 2)));
          if (this.chunk > this.stats.chunkMax) this.stats.chunkMax = this.chunk;
        }
      });
      this.inflight.push(p);
    }
    this.closeWindow();
  }

  async drainPending() {
    while (this.pending.length) await Promise.all(this.pending.slice());
  }

  async waitIdle() {
    this.submitChunk();
    await this.drainPending();
    while (this.inflight.length) await Promise.all(this.inflight.slice());
    await this.drainPending();
  }

  // ---- the consumer loop -----------------------------------------------------------------

  async run() {
    const cons = this.cons;
    let sinceYield = 0;
    let yieldAt = performance.now();
    while (!this.dead) {
      if (cons.empty()) {
        if (this.hasOpen()) {
          await cons.waitForData(2);
          if (cons.empty() && this.hasOpen()) this.submitChunk(); // idle: let the GPU start on what was recorded
        } else {
          await cons.waitForData(500);
        }
        continue;
      }
      const cmd = cons.peek();
      try {
        await this.exec(cmd);
      } catch (e) {
        if (e instanceof ServiceError) this.fail(e.op, e.errno, e.message);
        else this.fail('internal', ERRNO.OTHER, `preview GPU service error: ${(e && e.stack) || e}`);
        return;
      }
      cons.advance(cmd.total);
      while (this.inflight.length >= MAX_INFLIGHT && !this.dead) await this.inflight[0]; // bounded work in flight
      if (++sinceYield >= 64 || performance.now() - yieldAt > 4) {
        sinceYield = 0;
        await yieldToEventLoop();
        yieldAt = performance.now();
      }
    }
  }

  async exec(cmd) {
    const dv = this.v.ringDV;
    const b = cmd.base;
    switch (cmd.op) {
      case OP.PAD:
        return;
      case OP.DISPATCH: {
        const pl = dv.getUint32(b, true);
        const x = dv.getUint32(b + 4, true);
        const y = dv.getUint32(b + 8, true);
        const z = dv.getUint32(b + 12, true);
        const n = dv.getUint32(b + 16, true);
        this.dispatch(pl, b + 20, n, x, y, z);
        if (this.passes >= this.chunk) this.submitChunk();
        return;
      }
      case OP.DISPATCH_FIRST:
        return this.dispatchFirst(dv.getUint32(b, true), b + 4);
      case OP.BUFFER_CREATE:
        return this.bufferCreate(dv.getUint32(b, true), dv.getUint32(b + 4, true), dv.getUint32(b + 8, true) + dv.getUint32(b + 12, true) * 4294967296);
      case OP.BUFFER_DESTROY:
        return this.bufferDestroy(dv.getUint32(b, true));
      case OP.BUFFER_WRITE: {
        const h = dv.getUint32(b, true);
        const off = dv.getUint32(b + 4, true) + dv.getUint32(b + 8, true) * 4294967296;
        const len = dv.getUint32(b + 12, true);
        return this.bufferWrite(h, off, b + 16, len);
      }
      case OP.SHADER_CREATE: {
        const req = dv.getUint32(b, true);
        const h = dv.getUint32(b + 4, true);
        const src = textDecoder.decode(this.v.ring.slice(b + 8, b + cmd.plen));
        return this.shaderCreate(req, h, src);
      }
      case OP.PIPELINE_CREATE: {
        const req = dv.getUint32(b, true);
        const h = dv.getUint32(b + 4, true);
        const sh = dv.getUint32(b + 8, true);
        const entry = textDecoder.decode(this.v.ring.slice(b + 12, b + cmd.plen));
        return this.pipelineCreate(req, h, sh, entry);
      }
      case OP.BUFFER_READ: {
        const req = dv.getUint32(b, true);
        const h = dv.getUint32(b + 4, true);
        const off = dv.getUint32(b + 8, true) + dv.getUint32(b + 12, true) * 4294967296;
        const len = dv.getUint32(b + 16, true);
        return this.bufferRead(req, h, off, len);
      }
      case OP.SYNC:
        return this.sync(dv.getUint32(b, true));
      default:
        throw new ServiceError('internal', ERRNO.OTHER, `unknown ring opcode ${cmd.op}`);
    }
  }

  // ---- operations -------------------------------------------------------------------------

  bufferCreate(h, usage, size) {
    // Creating a buffer does not interact with recorded work, so it does not end the current chunk.
    this.openWindow();
    this.win.lastOp = 'buffer_create';
    const alloc = Math.max(4, Math.ceil(size / 4) * 4);
    const uniform = (usage & 1) !== 0;
    const u = uniform
      ? GPUBufferUsage.UNIFORM | GPUBufferUsage.COPY_DST | GPUBufferUsage.COPY_SRC
      : GPUBufferUsage.STORAGE | GPUBufferUsage.COPY_SRC | GPUBufferUsage.COPY_DST;
    const buf = this.device.createBuffer({ size: alloc, usage: u });
    this.buffers.set(h, { buf, size, alloc, uniform, groups: new Set() });
  }

  bufferDestroy(h) {
    const e = this.buffers.get(h);
    if (!e) throw new ServiceError('buffer_destroy', ERRNO.INVALID, `buffer_destroy: invalid buffer handle ${h}`);
    this.submitChunk(); // submitted work keeps the memory alive until it finishes
    for (const k of e.groups) this.dropGroup(k);
    this.buffers.delete(h);
    e.buf.destroy();
  }

  dropGroup(key) {
    const g = this.groups.get(key);
    if (!g) return;
    this.groups.delete(key);
    const p = this.pipelines.get(g.pipeline);
    if (p) p.groups.delete(key);
    for (const bh of g.buffers) {
      const be = this.buffers.get(bh);
      if (be) be.groups.delete(key);
    }
  }

  /** writeBuffer needs 4-byte aligned offset and size; widen unaligned ends with the current contents (like the native backend). */
  async bufferWrite(h, off, ringOff, len) {
    const e = this.buffers.get(h);
    if (!e) throw new ServiceError('buffer_write', ERRNO.INVALID, `buffer_write: invalid buffer handle ${h}`);
    this.submitChunk();
    if (len === 0) return;
    this.openWindow();
    this.win.lastOp = 'buffer_write';
    const q = this.device.queue;
    const start = off - (off % 4);
    const end = off + len + ((4 - ((off + len) % 4)) % 4);
    if (start === off && end === off + len) {
      q.writeBuffer(e.buf, off, this.v.ring, ringOff, len);
      return;
    }
    // Unaligned: read the boundary words back, merge, write the aligned span.
    const tmp = new Uint8Array(end - start);
    if (off !== start) tmp.set(await this.readRaw(e, start, 4), 0);
    if (off + len !== end) tmp.set(await this.readRaw(e, end - 4, 4), tmp.length - 4);
    tmp.set(this.v.ring.subarray(ringOff, ringOff + len), off - start);
    this.openWindow();
    q.writeBuffer(e.buf, start, tmp);
  }

  /** Read an aligned range through the staging buffer. Returns a fresh Uint8Array. */
  async readRaw(e, start, n) {
    const out = new Uint8Array(n);
    await this.readInto(e, start, n, out);
    return out;
  }

  async readInto(e, start, n, dst) {
    this.submitChunk();
    this.openWindow();
    this.win.lastOp = 'buffer_read';
    if (!this.staging || this.stagingSize < n) {
      if (this.staging) this.staging.destroy();
      this.stagingSize = Math.max(n, Math.min(this.stagingSize * 2, 256 * 1024 * 1024), 65536);
      this.staging = this.device.createBuffer({ size: this.stagingSize, usage: GPUBufferUsage.MAP_READ | GPUBufferUsage.COPY_DST });
    }
    const enc = this.device.createCommandEncoder();
    enc.copyBufferToBuffer(e.buf, start, this.staging, 0, n);
    this.device.queue.submit([enc.finish()]);
    this.closeWindow();
    await this.drainPending(); // a validation error in the copy (range, destroyed buffer ...) surfaces here
    if (this.dead) return;
    await this.staging.mapAsync(GPUMapMode.READ, 0, n);
    const mapped = new Uint8Array(this.staging.getMappedRange(0, n));
    dst.set(mapped);
    this.staging.unmap();
    Atomics.add(this.v.ctrl, W.GPU_PROG, 1);
    if (this.stagingSize > 64 * 1024 * 1024) {
      this.staging.destroy();
      this.staging = null;
      this.stagingSize = 0;
    }
  }

  async bufferRead(req, h, off, len) {
    const e = this.buffers.get(h);
    if (!e) throw new ServiceError('buffer_read', ERRNO.INVALID, `buffer_read: invalid buffer handle ${h}`);
    if (len > RESP_CAP) throw new ServiceError('buffer_read', ERRNO.RANGE, `buffer_read: internal chunk too large (${len})`);
    if (len === 0) {
      this.submitChunk();
      await this.drainPending();
      if (!this.dead) this.cons.respond(req, 0, 0);
      return;
    }
    const start = off - (off % 4);
    const end = off + len + ((4 - ((off + len) % 4)) % 4);
    const n = end - start;
    if (start === off && n === len) {
      await this.readInto(e, start, n, this.v.resp.subarray(0, n));
    } else {
      const tmp = await this.readRaw(e, start, n);
      this.v.resp.set(tmp.subarray(off - start, off - start + len));
    }
    if (!this.dead) this.cons.respond(req, 0, len);
  }

  async sync(req) {
    await this.waitIdle();
    if (!this.dead) this.cons.respond(req, 0, 0);
  }

  /** Run fn inside a validation scope; returns the first captured error message or null. */
  async scoped(fn) {
    this.device.pushErrorScope('validation');
    let thrown = null;
    let result;
    try {
      result = await fn();
    } catch (e) {
      thrown = e;
    }
    const err = await this.device.popErrorScope();
    return { result, thrown, scopeError: err ? err.message : null };
  }

  async shaderCreate(req, h, src) {
    await this.waitIdle(); // everything before shader_create is flushed and checked first
    if (this.dead) return;
    const { result: module, thrown, scopeError } = await this.scoped(async () => {
      const m = this.device.createShaderModule({ code: src });
      const info = await m.getCompilationInfo();
      return { m, info };
    });
    if (thrown) throw new ServiceError('shader_create', ERRNO.VALIDATION, `shader_create: ${thrown.message || thrown} ${this.limitsText()}`);
    const msgs = module.info.messages;
    const errors = msgs.filter((x) => x.type === 'error');
    const lines = src.split('\n');
    const fmt = (x) => {
      const where = x.lineNum ? `${x.lineNum}:${x.linePos}` : '?:?';
      let s = `${where}: ${x.type}: ${x.message}`;
      const code = x.lineNum && lines[x.lineNum - 1];
      if (code !== undefined && code !== '') {
        s += `\n    ${code.length > 200 ? code.slice(0, 200) + '...' : code}\n    ${' '.repeat(Math.max(0, Math.min(x.linePos - 1, 200)))}^`;
      }
      return s;
    };
    let warned = 0;
    for (const x of msgs) {
      if (x.type !== 'error' && warned++ < 20) this.hooks.onLog('warn', `shader_create: ${fmt(x)}`);
    }
    if (errors.length || scopeError) {
      const body = errors.length ? errors.slice(0, 8).map(fmt).join('\n') : scopeError;
      const more = errors.length > 8 ? `\n... and ${errors.length - 8} more` : '';
      throw new ServiceError('shader_create', ERRNO.VALIDATION, `shader_create: WGSL compilation failed (${src.length} bytes):\n${body}${more}\n${this.limitsText()}`);
    }
    this.shaders.set(h, module.m);
    this.cons.respond(req, 0, 0);
  }

  async pipelineCreate(req, h, sh, entry) {
    await this.waitIdle();
    if (this.dead) return;
    const m = this.shaders.get(sh);
    if (!m) throw new ServiceError('pipeline_create', ERRNO.INVALID, `pipeline_create: invalid shader handle ${sh}`);
    const { result: pipe, thrown, scopeError } = await this.scoped(() =>
      this.device.createComputePipelineAsync({ layout: 'auto', compute: { module: m, entryPoint: entry } }),
    );
    if (thrown || !pipe) {
      const msg = thrown ? thrown.message || String(thrown) : scopeError || 'unknown error';
      throw new ServiceError('pipeline_create', ERRNO.VALIDATION, `pipeline_create(${entry}): ${msg} ${this.limitsText()}`);
    }
    if (scopeError) throw new ServiceError('pipeline_create', ERRNO.VALIDATION, `pipeline_create(${entry}): ${scopeError} ${this.limitsText()}`);
    this.pipelines.set(h, { pipe, layout: pipe.getBindGroupLayout(0), groups: new Set() });
    this.cons.respond(req, 0, 0);
  }

  /** First use of a (pipeline, binds) combination: create the bind group and dry-run encode a pass inside a validation scope. */
  async dispatchFirst(req, b) {
    const dv = this.v.ringDV;
    const plh = dv.getUint32(b, true);
    const n = dv.getUint32(b + 16, true);
    const p = this.pipelines.get(plh);
    if (!p) throw new ServiceError('dispatch', ERRNO.INVALID, `dispatch: invalid pipeline handle ${plh}`);
    this.submitChunk(); // the scope below must not nest inside a recording window
    const { thrown, scopeError } = await this.scoped(() => {
      const group = this.bindGroup(plh, p, b + 20, n, true);
      const enc = this.device.createCommandEncoder();
      const pass = enc.beginComputePass();
      pass.setPipeline(p.pipe);
      pass.setBindGroup(0, group);
      pass.dispatchWorkgroups(0, 0, 0); // validates usage scopes and layout compatibility without running anything
      pass.end();
      enc.finish();
    });
    if (thrown instanceof ServiceError) throw thrown;
    if (thrown || scopeError) throw new ServiceError('dispatch', ERRNO.VALIDATION, `dispatch: ${scopeError || thrown.message} ${this.limitsText()}`);
    this.dispatch(plh, b + 20, n, dv.getUint32(b + 4, true), dv.getUint32(b + 8, true), dv.getUint32(b + 12, true));
    if (this.passes >= this.chunk) this.submitChunk();
    this.cons.respond(req, 0, 0);
  }

  bindGroup(plh, p, bindOff, n, noWindow = false) {
    const dv = this.v.ringDV;
    let key = String(plh);
    for (let i = 0; i < n; i++) key += `,${dv.getUint32(bindOff + i * 8, true)}:${dv.getUint32(bindOff + i * 8 + 4, true)}`;
    const cached = this.groups.get(key);
    if (cached) return cached.group;
    const entries = [];
    const hs = [];
    const lim = this.limits;
    for (let i = 0; i < n; i++) {
      const slot = dv.getUint32(bindOff + i * 8, true);
      const bh = dv.getUint32(bindOff + i * 8 + 4, true);
      const be = this.buffers.get(bh);
      if (!be) throw new ServiceError('dispatch', ERRNO.INVALID, `dispatch: invalid buffer handle ${bh} at slot ${slot}`);
      const cap = be.uniform ? lim.maxUniformBufferBindingSize : lim.maxStorageBufferBindingSize;
      if (be.alloc > cap) {
        throw new ServiceError(
          'dispatch',
          ERRNO.VALIDATION,
          `dispatch: buffer ${bh} (${be.alloc} bytes, ${be.uniform ? 'uniform' : 'storage'}) bound at slot ${slot} is larger than this device's ${be.uniform ? 'maxUniformBufferBindingSize' : 'maxStorageBufferBindingSize'} (${cap}) ${this.limitsText()}`,
        );
      }
      entries.push({ binding: slot, resource: { buffer: be.buf } });
      hs.push(bh);
    }
    if (!noWindow) this.openWindow();
    const group = this.device.createBindGroup({ layout: p.layout, entries });
    this.groups.set(key, { group, pipeline: plh, buffers: hs });
    p.groups.add(key);
    for (const bh of hs) this.buffers.get(bh).groups.add(key);
    return group;
  }

  dispatch(plh, bindOff, n, x, y, z) {
    const p = this.pipelines.get(plh);
    if (!p) throw new ServiceError('dispatch', ERRNO.INVALID, `dispatch: invalid pipeline handle ${plh}`);
    const maxDim = this.limits.maxComputeWorkgroupsPerDimension;
    if (x > maxDim || y > maxDim || z > maxDim) {
      throw new ServiceError('dispatch', ERRNO.VALIDATION, `dispatch: workgroup counts (${x}, ${y}, ${z}) exceed maxComputeWorkgroupsPerDimension (${maxDim}) ${this.limitsText()}`);
    }
    const group = this.bindGroup(plh, p, bindOff, n);
    this.openWindow();
    this.win.dispatches++;
    if (!this.enc) {
      this.enc = this.device.createCommandEncoder();
      this.pass = this.enc.beginComputePass();
      this.lastPipe = this.lastGroup = null;
    }
    if (this.lastPipe !== p.pipe) {
      this.pass.setPipeline(p.pipe);
      this.lastPipe = p.pipe;
      this.lastGroup = null;
    }
    if (this.lastGroup !== group) {
      this.pass.setBindGroup(0, group);
      this.lastGroup = group;
    }
    this.pass.dispatchWorkgroups(x, y, z);
    this.passes++;
    this.stats.dispatches++;
  }
}

export { RING_CAP, F64 };
