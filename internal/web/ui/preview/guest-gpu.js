// guest-gpu.js: the wasm import module "gpu" as seen by the guest (guest worker side). Every call is
// validated here exactly like internal/abi + internal/gpu do (same errnos, same message texts), then
// forwarded through the command ring to the GPU service. Because the preview is always fail-fast, any
// failing call stops the guest: fatal() records the error and unwinds the wasm stack; the guest never sees
// an error return and never executes another instruction.
//
// Handles are allocated here (the guest needs them synchronously); the service mirrors the tables.

import { MAX_CMD_PAYLOAD, OP, RESP_CAP, RingProducer, F64, W, GuestExit, align8, reportFatal } from './ring.js';

const ERRNO = { INVALID: 1, RANGE: 2, VALIDATION: 3, DEVICE: 4, OTHER: 5, CKPT_DISABLED: 6 };
const MAX_BINDS = 64;
const MAX_LOG_MSG = 8 * 1024;
const MAX_LOG_FIELDS = 64 * 1024;
const CKPT_DISABLED_TEXT = 'checkpointing is not enabled for this run (the package manifest must declare checkpoint.supported)';
const LEVELS = ['debug', 'info', 'warn', 'error'];

/**
 * @param {{
 *   sab: SharedArrayBuffer, limits: Record<string,number>, getMemory: ()=>WebAssembly.Memory,
 *   emitLog: (stream:string, level:string, text:string)=>void, postFatal: (text:string)=>void,
 *   tick: ()=>void
 * }} cfg
 */
export function makeGpuImports(cfg) {
  const lim = cfg.limits;
  const dec = new TextDecoder();
  const enc = new TextEncoder();
  let lastErr = '';
  const producer = new RingProducer(cfg.sab, () => {
    if (Atomics.load(producer.v.ctrl, W.FATAL) !== 0) throw new GuestExit('fatal', 70);
    if (Atomics.load(producer.v.ctrl, W.STOP) !== 0) throw new GuestExit('stop', 0);
  });
  const v = producer.v;
  const ring = v.ring;
  const ringDV = v.ringDV;

  // First use of a (pipeline, bindings) combination is validated synchronously (bind group creation and a dry-run
  // pass encode in the service), so layout/usage errors stop the guest at the dispatch that caused them, as natively.
  // Later uses are asynchronous (bounded: after FIRST_USE_BUDGET distinct combinations the checks stop).
  const seenDispatch = new Set();
  let firstUseBudget = 1024;
  const buffers = new Map(); // handle -> size
  const shaders = new Set();
  const pipelines = new Set();
  let next = 1;
  const newHandle = () => {
    const h = next++;
    if (next > 0x7fffffff) next = 1;
    return h;
  };

  let lastBuf = null;
  let u8 = null;
  let dv = null;
  const mem = () => {
    const b = cfg.getMemory().buffer;
    if (b !== lastBuf) {
      lastBuf = b;
      u8 = new Uint8Array(b);
      dv = new DataView(b);
    }
  };

  const limitsHint = () =>
    ` [device limits: maxBufferSize=${lim.maxBufferSize}, maxStorageBufferBindingSize=${lim.maxStorageBufferBindingSize}, maxUniformBufferBindingSize=${lim.maxUniformBufferBindingSize}]`;

  /** Record the failure and unwind the guest. Never returns. */
  function fatal(op, errno, msg) {
    const text = `gpu ${op} failed (errno ${errno}): ${msg}`;
    if (reportFatal(v, text)) cfg.postFatal(text);
    throw new GuestExit('fatal', 70, text);
  }
  const bad = (op, msg) => fatal(op, ERRNO.RANGE, msg);

  /** Called at the top of every import: surface an error raised asynchronously by the GPU service. */
  function check() {
    if (Atomics.load(v.ctrl, W.FATAL) !== 0) throw new GuestExit('fatal', 70);
    cfg.tick();
  }

  const u64 = (b) => {
    const n = BigInt.asUintN(64, b);
    if (n > 9007199254740991n) return Infinity;
    return Number(n);
  };

  function bufEntry(op, h) {
    const size = buffers.get(h);
    if (size === undefined) fatal(op, ERRNO.INVALID, `${op}: invalid buffer handle ${h}`);
    return size;
  }

  const imports = {
    buffer_create(sizeBig, usage) {
      check();
      lastErr = '';
      const size = u64(sizeBig);
      if (size > 2 ** 40) fatal('buffer_create', ERRNO.RANGE, `buffer size ${sizeBig} too large`);
      const alloc = Math.max(4, Math.ceil(size / 4) * 4);
      if (alloc > lim.maxBufferSize) {
        fatal('buffer_create', ERRNO.VALIDATION, `buffer_create: a ${size}-byte buffer exceeds this device's maxBufferSize (${lim.maxBufferSize})${limitsHint()}`);
      }
      const h = newHandle();
      producer.small(OP.BUFFER_CREATE, [h, usage >>> 0, size % 4294967296, Math.floor(size / 4294967296)]);
      buffers.set(h, size);
      return h;
    },

    buffer_write(buf, offBig, ptr, len) {
      check();
      ptr >>>= 0;
      len >>>= 0;
      mem();
      if (ptr + len > u8.length) bad('buffer_write', 'buffer_write: guest pointer/length out of range');
      lastErr = '';
      const size = bufEntry('buffer_write', buf);
      const off = u64(offBig);
      if (off > size || len > size - off) fatal('buffer_write', ERRNO.RANGE, `buffer_write: range [${off},+${len}) exceeds size ${size}`);
      if (len === 0) return 0;
      for (let pos = 0; pos < len; ) {
        const n = Math.min(len - pos, MAX_CMD_PAYLOAD);
        const plen = 16 + n;
        const total = 8 + align8(plen);
        const idx = producer.reserve(total);
        mem(); // the guest memory object is unchanged while we block, but stay safe
        ringDV.setUint32(idx, OP.BUFFER_WRITE, true);
        ringDV.setUint32(idx + 4, plen, true);
        const o = off + pos;
        ringDV.setUint32(idx + 8, buf, true);
        ringDV.setUint32(idx + 12, o % 4294967296, true);
        ringDV.setUint32(idx + 16, Math.floor(o / 4294967296), true);
        ringDV.setUint32(idx + 20, n, true);
        ring.set(u8.subarray(ptr + pos, ptr + pos + n), idx + 24);
        producer.commit(total);
        pos += n;
      }
      v.f64[F64.BYTES_WRITTEN] += len;
      return 0;
    },

    buffer_read(buf, offBig, ptr, len) {
      check();
      ptr >>>= 0;
      len >>>= 0;
      mem();
      if (ptr + len > u8.length) bad('buffer_read', 'buffer_read: guest pointer/length out of range');
      lastErr = '';
      const size = bufEntry('buffer_read', buf);
      const off = u64(offBig);
      if (off > size || len > size - off) fatal('buffer_read', ERRNO.RANGE, `buffer_read: range [${off},+${len}) exceeds size ${size}`);
      if (len === 0) return 0;
      for (let pos = 0; pos < len; ) {
        const n = Math.min(len - pos, RESP_CAP);
        const req = producer.nextReq();
        const o = off + pos;
        producer.small(OP.BUFFER_READ, [req, buf, o % 4294967296, Math.floor(o / 4294967296), n]);
        const errno = producer.waitResponse(req);
        if (errno !== 0) fatal('buffer_read', errno, 'buffer_read failed');
        mem();
        u8.set(v.resp.subarray(0, n), ptr + pos);
        pos += n;
      }
      v.f64[F64.BYTES_READ] += len;
      return 0;
    },

    buffer_destroy(buf) {
      check();
      lastErr = '';
      bufEntry('buffer_destroy', buf);
      buffers.delete(buf);
      producer.small(OP.BUFFER_DESTROY, [buf]);
      return 0;
    },

    shader_create(srcPtr, srcLen) {
      check();
      srcPtr >>>= 0;
      srcLen >>>= 0;
      mem();
      if (srcPtr + srcLen > u8.length) bad('shader_create', 'shader_create: guest pointer/length out of range');
      lastErr = '';
      if (srcLen > MAX_CMD_PAYLOAD) fatal('shader_create', ERRNO.RANGE, `shader_create: source is ${srcLen} bytes (preview limit ${MAX_CMD_PAYLOAD})`);
      const h = newHandle();
      const req = producer.nextReq();
      const plen = 8 + srcLen;
      const total = 8 + align8(plen);
      const idx = producer.reserve(total);
      ringDV.setUint32(idx, OP.SHADER_CREATE, true);
      ringDV.setUint32(idx + 4, plen, true);
      ringDV.setUint32(idx + 8, req, true);
      ringDV.setUint32(idx + 12, h, true);
      ring.set(u8.subarray(srcPtr, srcPtr + srcLen), idx + 16);
      producer.commit(total);
      const errno = producer.waitResponse(req);
      if (errno !== 0) fatal('shader_create', errno, 'shader_create failed');
      shaders.add(h);
      return h;
    },

    pipeline_create(shader, entryPtr, entryLen) {
      check();
      entryPtr >>>= 0;
      entryLen >>>= 0;
      mem();
      if (entryPtr + entryLen > u8.length) bad('pipeline_create', 'pipeline_create: guest pointer/length out of range');
      lastErr = '';
      if (!shaders.has(shader)) fatal('pipeline_create', ERRNO.INVALID, `pipeline_create: invalid shader handle ${shader}`);
      if (entryLen === 0) fatal('pipeline_create', ERRNO.VALIDATION, 'pipeline_create: empty entry point');
      const h = newHandle();
      const req = producer.nextReq();
      const plen = 12 + entryLen;
      const total = 8 + align8(plen);
      const idx = producer.reserve(total);
      ringDV.setUint32(idx, OP.PIPELINE_CREATE, true);
      ringDV.setUint32(idx + 4, plen, true);
      ringDV.setUint32(idx + 8, req, true);
      ringDV.setUint32(idx + 12, h, true);
      ringDV.setUint32(idx + 16, shader, true);
      ring.set(u8.subarray(entryPtr, entryPtr + entryLen), idx + 20);
      producer.commit(total);
      const errno = producer.waitResponse(req);
      if (errno !== 0) fatal('pipeline_create', errno, 'pipeline_create failed');
      pipelines.add(h);
      return h;
    },

    dispatch(pl, bindsPtr, bindsLen, x, y, z) {
      check();
      bindsPtr >>>= 0;
      bindsLen >>>= 0;
      if (bindsLen > MAX_BINDS) bad('dispatch', 'dispatch: too many binds (max 64)');
      mem();
      if (bindsPtr + bindsLen * 8 > u8.length) bad('dispatch', 'dispatch: binds pointer out of range');
      lastErr = '';
      if (!pipelines.has(pl)) fatal('dispatch', ERRNO.INVALID, `dispatch: invalid pipeline handle ${pl}`);
      for (let i = 0; i < bindsLen; i++) {
        const bh = dv.getUint32(bindsPtr + i * 8 + 4, true);
        if (!buffers.has(bh)) fatal('dispatch', ERRNO.INVALID, `dispatch: invalid buffer handle ${bh} at slot ${dv.getUint32(bindsPtr + i * 8, true)}`);
      }
      let first = false;
      if (firstUseBudget > 0) {
        let h = (0x811c9dc5 ^ pl) >>> 0;
        for (let i = 0; i < bindsLen * 2; i++) h = Math.imul(h ^ dv.getUint32(bindsPtr + i * 4, true), 0x01000193) >>> 0;
        if (!seenDispatch.has(h)) {
          seenDispatch.add(h);
          firstUseBudget--;
          first = true;
        }
      }
      const base = first ? 4 : 0; // DISPATCH_FIRST carries a request id before the dispatch payload
      const plen = base + 20 + bindsLen * 8;
      const total = 8 + align8(plen);
      const idx = producer.reserve(total);
      let req = 0;
      ringDV.setUint32(idx, first ? OP.DISPATCH_FIRST : OP.DISPATCH, true);
      ringDV.setUint32(idx + 4, plen, true);
      if (first) {
        req = producer.nextReq();
        ringDV.setUint32(idx + 8, req, true);
      }
      ringDV.setUint32(idx + 8 + base, pl, true);
      ringDV.setUint32(idx + 12 + base, x >>> 0, true);
      ringDV.setUint32(idx + 16 + base, y >>> 0, true);
      ringDV.setUint32(idx + 20 + base, z >>> 0, true);
      ringDV.setUint32(idx + 24 + base, bindsLen, true);
      if (bindsLen) ring.set(u8.subarray(bindsPtr, bindsPtr + bindsLen * 8), idx + 28 + base);
      producer.commit(total);
      if (first) {
        const errno = producer.waitResponse(req);
        if (errno !== 0) fatal('dispatch', errno, 'dispatch failed');
      }
      return 0;
    },

    sync() {
      check();
      lastErr = '';
      const req = producer.nextReq();
      producer.small(OP.SYNC, [req]);
      const errno = producer.waitResponse(req);
      if (errno !== 0) fatal('sync', errno, 'sync failed');
      return 0;
    },

    last_error(ptr, cap) {
      ptr >>>= 0;
      cap >>>= 0;
      mem();
      let b = enc.encode(lastErr);
      if (b.length > cap) b = b.subarray(0, cap);
      if (ptr + b.length > u8.length) return 0;
      u8.set(b, ptr);
      return b.length;
    },

    log(level, msgPtr, msgLen, fPtr, fLen) {
      check();
      msgPtr >>>= 0;
      msgLen >>>= 0;
      fPtr >>>= 0;
      fLen >>>= 0;
      mem();
      if (msgPtr + msgLen > u8.length) bad('log', 'log: message pointer/length out of range');
      if (fLen > 0 && fPtr + fLen > u8.length) bad('log', 'log: fields pointer/length out of range');
      const lvl = level < 0 ? 0 : level > 3 ? 3 : level;
      let truncated = false;
      let mlen = msgLen;
      if (mlen > MAX_LOG_MSG) {
        mlen = MAX_LOG_MSG;
        truncated = true;
      }
      let text = dec.decode(u8.subarray(msgPtr, msgPtr + mlen));
      if (fLen > 0) {
        if (fLen > MAX_LOG_FIELDS) {
          truncated = true;
        } else {
          const raw = dec.decode(u8.subarray(fPtr, fPtr + fLen)).trim();
          let ok = false;
          if (raw.startsWith('{')) {
            try {
              JSON.parse(raw);
              ok = true;
            } catch (_) {
              ok = false;
            }
          }
          text += ok ? ` ${raw}` : ` ${JSON.stringify(raw)} [fields_invalid]`;
        }
      }
      if (truncated) text += ' [truncated]';
      cfg.emitLog('log', LEVELS[lvl], text);
      return 0;
    },

    heartbeat(step, total) {
      v.f64[F64.HB_STEP] = Number(step);
      v.f64[F64.HB_TOTAL] = Number(total);
      Atomics.add(v.ctrl, W.HB_COUNT, 1);
      if (Atomics.load(v.ctrl, W.FATAL) !== 0) throw new GuestExit('fatal', 70);
      cfg.tick();
      return 0;
    },

    // Host-to-guest signals: the preview never pauses, checkpoints or migrates.
    control_poll() {
      return 0;
    },

    checkpoint_commit(_step, metaPtr, metaLen) {
      check();
      metaPtr >>>= 0;
      metaLen >>>= 0;
      mem();
      if (metaLen > 0 && metaPtr + metaLen > u8.length) bad('checkpoint_commit', 'checkpoint_commit: meta pointer/length out of range');
      lastErr = CKPT_DISABLED_TEXT;
      return ERRNO.CKPT_DISABLED; // errnos 6-8 are never fatal
    },
  };
  /**
   * Called once when the guest ended on its own: an implicit sync, so that a GPU error raised by work the guest
   * recorded but never waited for (e.g. an invalid dispatch right before exit) still fails the run.
   */
  function finalSync() {
    check();
    const req = producer.nextReq();
    producer.small(OP.SYNC, [req]);
    const errno = producer.waitResponse(req);
    if (errno !== 0) fatal('sync', errno, 'sync failed');
  }
  return { imports, finalSync, stats: () => ({ ringWaits: producer.waits }) };
}
