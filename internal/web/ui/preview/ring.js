// ring.js: the SharedArrayBuffer layout and the single-producer/single-consumer command ring that
// connects the guest worker (producer, blocks with Atomics.wait) and the GPU-service worker
// (consumer, async). Shared by guest-worker.js, gpu-worker.js and player.js. No dependencies.
//
// SAB layout
//   [0, CTRL_BYTES)                 control block (Int32 words, see W; doubles at F64_BASE; fatal text at ERR_BASE)
//   [CTRL_BYTES, +RING_CAP)         command ring (byte ring, all commands are multiples of 8 bytes)
//   [CTRL_BYTES+RING_CAP, +RESP_CAP) response area (read data, shader/pipeline results)
//
// Why this is safe for guests: the wasm guest never sees the SAB. Only the host-side `gpu` import
// functions (guest-gpu.js) write into it, and the consumer validates every command it parses.

export const CTRL_BYTES = 4096;
export const RING_CAP = 32 * 1024 * 1024; // power of two
export const RESP_CAP = 16 * 1024 * 1024;
export const SAB_BYTES = CTRL_BYTES + RING_CAP + RESP_CAP;
export const MAX_CMD_PAYLOAD = RING_CAP / 4; // a single write command carries at most this much data

// Int32 word indices of the control block.
export const W = {
  HEAD: 0, // bytes produced (u32, wraps)
  TAIL: 1, // bytes consumed (u32, wraps)
  RESP_SEQ: 2, // id of the last completed request
  RESP_STATUS: 3, // errno of the last completed request (0 = ok)
  RESP_LEN: 4, // bytes of result data in the response area
  FATAL: 5, // 0 none, 1 being reported, 2 reported (text in the error area)
  HB_COUNT: 6, // guest heartbeat calls
  GPU_PROG: 7, // completed GPU submissions (liveness evidence)
  PROD_WAIT: 8, // 1 while the producer waits for ring space
  STOP: 9, // 1: stop requested (guest unwinds at its next host call)
  REQ_ID: 10, // last issued request id
  ERR_LEN: 11, // bytes of fatal text
  ERR_OP: 12, // reserved
  GUEST_CALLS: 13, // gpu import calls (stats)
  HANDLE_NEXT: 14, // reserved
  GPU_READY: 15, // 1 once the GPU service has a device
};
export const F64_BASE = 128; // byte offset of the Float64 block
export const F64 = { HB_STEP: 0, HB_TOTAL: 1, BYTES_WRITTEN: 2, BYTES_READ: 3 };
export const ERR_BASE = 512;
export const ERR_CAP = 2048;

export const OP = {
  PAD: 1,
  BUFFER_CREATE: 2, // u32 handle, u32 usage, u32 sizeLo, u32 sizeHi
  BUFFER_DESTROY: 3, // u32 handle
  BUFFER_WRITE: 4, // u32 handle, u32 offLo, u32 offHi, u32 len, then data
  DISPATCH: 5, // u32 pipeline, u32 x, y, z, u32 nbinds, nbinds * (u32 slot, u32 buffer)
  SHADER_CREATE: 6, // u32 req, u32 handle, then utf8 source (request/response)
  PIPELINE_CREATE: 7, // u32 req, u32 handle, u32 shader, then utf8 entry (request/response)
  BUFFER_READ: 8, // u32 req, u32 handle, u32 offLo, u32 offHi, u32 len (request/response)
  SYNC: 9, // u32 req (request/response)
  DISPATCH_FIRST: 10, // u32 req, then a DISPATCH payload: first use of this (pipeline, binds): validated before the guest continues
};

export const align8 = (n) => (n + 7) & ~7;

export function views(sab) {
  return {
    ctrl: new Int32Array(sab, 0, CTRL_BYTES / 4),
    f64: new Float64Array(sab, F64_BASE, 16),
    err: new Uint8Array(sab, ERR_BASE, ERR_CAP),
    ring: new Uint8Array(sab, CTRL_BYTES, RING_CAP),
    ringDV: new DataView(sab, CTRL_BYTES, RING_CAP),
    resp: new Uint8Array(sab, CTRL_BYTES + RING_CAP, RESP_CAP),
  };
}

/** Thrown inside the guest worker to unwind the wasm stack (proc_exit, fatal GPU error, stop). */
export class GuestExit extends Error {
  constructor(kind, code = 0, text = '') {
    super(text || `${kind} ${code}`);
    this.kind = kind; // 'exit' | 'fatal' | 'stop'
    this.code = code;
  }
}

/** Record the first fatal error (any thread). Returns true if this call won. */
export function reportFatal(v, text) {
  if (Atomics.compareExchange(v.ctrl, W.FATAL, 0, 1) !== 0) return false;
  const bytes = new TextEncoder().encode(text);
  const n = Math.min(bytes.length, ERR_CAP);
  // Atomics-free copy is fine: the reader waits for FATAL === 2.
  v.err.set(bytes.subarray(0, n));
  Atomics.store(v.ctrl, W.ERR_LEN, n);
  Atomics.store(v.ctrl, W.FATAL, 2);
  // Wake every place the guest may be blocked.
  Atomics.notify(v.ctrl, W.TAIL);
  Atomics.notify(v.ctrl, W.RESP_SEQ);
  Atomics.notify(v.ctrl, W.FATAL);
  Atomics.notify(v.ctrl, W.HEAD);
  return true;
}

export function fatalText(v) {
  if (Atomics.load(v.ctrl, W.FATAL) !== 2) return null;
  const n = Atomics.load(v.ctrl, W.ERR_LEN);
  return new TextDecoder().decode(v.err.slice(0, n));
}

/** Producer side (guest worker). */
export class RingProducer {
  constructor(sab, onWaitCheck) {
    this.v = views(sab);
    this.head = Atomics.load(this.v.ctrl, W.HEAD) >>> 0;
    this.onWaitCheck = onWaitCheck; // called after every wake-up while blocked: may throw to unwind
    this.waits = 0;
  }

  /** Reserve `total` bytes (multiple of 8); returns the ring offset of the command start. */
  reserve(total) {
    const { ctrl, ringDV } = this.v;
    for (;;) {
      const tailInt = Atomics.load(ctrl, W.TAIL);
      const tail = tailInt >>> 0;
      const free = RING_CAP - ((this.head - tail) >>> 0);
      const idx = this.head & (RING_CAP - 1);
      const toEnd = RING_CAP - idx;
      const need = toEnd < total ? total + toEnd : total;
      if (free >= need) {
        if (toEnd < total) {
          ringDV.setUint32(idx, OP.PAD, true);
          ringDV.setUint32(idx + 4, toEnd - 8, true);
          this.head = (this.head + toEnd) >>> 0;
          return 0;
        }
        return idx;
      }
      // Ring full: publish what we have so the consumer drains it, then wait for the tail to move.
      Atomics.store(ctrl, W.HEAD, this.head | 0);
      Atomics.notify(ctrl, W.HEAD);
      Atomics.store(ctrl, W.PROD_WAIT, 1);
      this.waits++;
      Atomics.wait(ctrl, W.TAIL, tailInt, 200);
      Atomics.store(ctrl, W.PROD_WAIT, 0);
      this.onWaitCheck();
    }
  }

  /** Make the reserved command visible to the consumer. */
  commit(total) {
    this.head = (this.head + total) >>> 0;
    Atomics.store(this.v.ctrl, W.HEAD, this.head | 0);
    Atomics.notify(this.v.ctrl, W.HEAD);
  }

  /** Write a command with a fixed-size u32 payload; returns nothing. */
  small(op, words) {
    const plen = words.length * 4;
    const total = 8 + align8(plen);
    const idx = this.reserve(total);
    const dv = this.v.ringDV;
    dv.setUint32(idx, op, true);
    dv.setUint32(idx + 4, plen, true);
    for (let i = 0; i < words.length; i++) dv.setUint32(idx + 8 + i * 4, words[i], true);
    this.commit(total);
  }

  /** Block until request `id` completes. Returns the errno. */
  waitResponse(id) {
    const { ctrl } = this.v;
    for (;;) {
      const seq = Atomics.load(ctrl, W.RESP_SEQ);
      if (seq === id) return Atomics.load(ctrl, W.RESP_STATUS);
      Atomics.wait(ctrl, W.RESP_SEQ, seq, 200);
      this.onWaitCheck();
    }
  }

  nextReq() {
    return (Atomics.add(this.v.ctrl, W.REQ_ID, 1) + 1) | 0;
  }
}

/** Consumer side (GPU service worker). */
export class RingConsumer {
  constructor(sab) {
    this.v = views(sab);
    this.tail = 0;
  }
  head() {
    return Atomics.load(this.v.ctrl, W.HEAD) >>> 0;
  }
  empty() {
    return this.head() === this.tail;
  }
  /** Parse the command at the tail. Returns {op, plen, base} (base = ring offset of the payload). */
  peek() {
    const idx = this.tail & (RING_CAP - 1);
    const dv = this.v.ringDV;
    const op = dv.getUint32(idx, true);
    const plen = dv.getUint32(idx + 4, true);
    const total = 8 + align8(plen);
    if (total > RING_CAP - idx || plen > RING_CAP) throw new Error(`corrupt ring command at ${idx}: op ${op} len ${plen}`);
    return { op, plen, base: idx + 8, total };
  }
  /** Mark the command consumed and tell a blocked producer. */
  advance(total) {
    this.tail = (this.tail + total) >>> 0;
    Atomics.store(this.v.ctrl, W.TAIL, this.tail | 0);
    if (Atomics.load(this.v.ctrl, W.PROD_WAIT)) Atomics.notify(this.v.ctrl, W.TAIL);
  }
  /** Resolve once the head differs from the tail (or `ms` elapsed). */
  async waitForData(ms = 1000) {
    const { ctrl } = this.v;
    const seen = Atomics.load(ctrl, W.HEAD);
    if ((seen >>> 0) !== this.tail) return;
    if (typeof Atomics.waitAsync === 'function') {
      const r = Atomics.waitAsync(ctrl, W.HEAD, seen, ms);
      if (r.async) await r.value;
    } else {
      await new Promise((res) => setTimeout(res, 1));
    }
  }
  respond(id, errno, len = 0) {
    const { ctrl } = this.v;
    Atomics.store(ctrl, W.RESP_STATUS, errno);
    Atomics.store(ctrl, W.RESP_LEN, len);
    Atomics.store(ctrl, W.RESP_SEQ, id);
    Atomics.notify(ctrl, W.RESP_SEQ);
  }
}
