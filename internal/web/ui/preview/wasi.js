// wasi.js: an in-memory filesystem with the standard gpurun mounts and a WASI preview1 shim, enough for
// Go (GOOS=wasip1) and Rust (wasm32-wasip1) guests. Runs inside the guest worker.
//
// Mounts (DIST.md section 2): /pkg ro, /in ro, /out rw, /ckpt rw (empty), /tmp rw, /job/spec.json ro,
// /node/info.json ro. Nothing else exists. The shim has no way to reach the network, the DOM or any other
// capability: it only reads and writes JS objects owned by this worker.

import { GuestExit } from './ring.js';

export const E = {
  SUCCESS: 0, ACCES: 2, BADF: 8, EXIST: 20, FAULT: 21, FBIG: 22, INVAL: 28, IO: 29, ISDIR: 31, MFILE: 33,
  NAMETOOLONG: 37, NOENT: 44, NOMEM: 48, NOSPC: 51, NOSYS: 52, NOTDIR: 54, NOTEMPTY: 55, NOTSUP: 58,
  OVERFLOW: 61, PERM: 63, ROFS: 69, SPIPE: 70, XDEV: 75, NOTCAPABLE: 76,
};
const FT = { UNKNOWN: 0, CHAR: 2, DIR: 3, REG: 4 };
const OFLAG = { CREAT: 1, DIRECTORY: 2, EXCL: 4, TRUNC: 8 };
const RIGHT_FD_READ = 2n;
const RIGHT_FD_WRITE = 64n;
const MAX_WRITABLE_BYTES = 1024 * 1024 * 1024; // /out + /tmp + /ckpt together (browser memory)
const MAX_LINE = 8 * 1024;
const MAX_OUTPUT_BYTES = 32 * 1024 * 1024;
const MAX_OUTPUT_LINES = 200000;

let nextIno = 1;

class Node {
  constructor(kind, parent, ro) {
    this.kind = kind; // 'file' | 'dir'
    this.ino = nextIno++;
    this.parent = parent;
    this.ro = ro;
    this.mtime = Date.now();
    this.data = null;
    this.size = 0;
    this.children = kind === 'dir' ? new Map() : null;
  }
}

/** In-memory filesystem. */
export class MemFS {
  constructor() {
    this.used = 0; // bytes held by writable files
    this.mounts = []; // [{name, root}]
  }

  mountDir(name, ro) {
    const root = new Node('dir', null, ro);
    this.mounts.push({ name, root });
    return root;
  }

  /** Add a read-only file (data is not copied). */
  addFile(root, path, data) {
    const parts = path.split('/');
    let cur = root;
    for (let i = 0; i < parts.length - 1; i++) {
      let nx = cur.children.get(parts[i]);
      if (!nx) {
        nx = new Node('dir', cur, true);
        cur.children.set(parts[i], nx);
      }
      cur = nx;
    }
    const f = new Node('file', cur, true);
    f.data = data;
    f.size = data.length;
    cur.children.set(parts[parts.length - 1], f);
  }

  /** Resolve `path` below dir node `dir` (no symlinks). */
  resolve(dir, path) {
    if (path === '') return { errno: E.NOENT };
    if (path.includes('\0')) return { errno: E.INVAL };
    if (path.startsWith('/')) return { errno: E.NOTCAPABLE };
    const trailing = path.endsWith('/');
    const parts = path.split('/').filter((c) => c !== '' && c !== '.');
    let cur = dir;
    if (parts.length === 0) return { parent: cur.parent, name: null, node: cur, trailing };
    for (let i = 0; i < parts.length; i++) {
      const c = parts[i];
      const last = i === parts.length - 1;
      if (c.length > 255) return { errno: E.NAMETOOLONG };
      if (c === '..') {
        if (!cur.parent) return { errno: E.NOTCAPABLE };
        cur = cur.parent;
        if (last) return { parent: cur.parent, name: null, node: cur, trailing };
        continue;
      }
      if (last) return { parent: cur, name: c, node: cur.children.get(c), trailing };
      const nx = cur.children.get(c);
      if (!nx) return { errno: E.NOENT };
      if (nx.kind !== 'dir') return { errno: E.NOTDIR };
      cur = nx;
    }
    return { errno: E.INVAL };
  }

  ensureCap(node, n) {
    if (node.data && node.data.length >= n) return;
    const old = node.data ? node.data.length : 0;
    const cap = Math.max(n, Math.min(old * 2, old + 64 * 1024 * 1024), 4096);
    const nd = new Uint8Array(cap);
    if (node.data) nd.set(node.data.subarray(0, node.size));
    node.data = nd;
  }

  writeAt(node, pos, src) {
    const end = pos + src.length;
    if (end > node.size) {
      if (this.used + (end - node.size) > MAX_WRITABLE_BYTES) return E.NOSPC;
      this.used += end - node.size;
      this.ensureCap(node, end);
      node.size = end;
    }
    node.data.set(src, pos);
    node.mtime = Date.now();
    return E.SUCCESS;
  }

  truncate(node, size) {
    if (size > node.size) {
      if (this.used + (size - node.size) > MAX_WRITABLE_BYTES) return E.NOSPC;
      this.ensureCap(node, size);
      this.used += size - node.size;
    } else if (node.data) {
      node.data.fill(0, size, node.size);
      this.used -= node.size - size;
    }
    node.size = size;
    node.mtime = Date.now();
    return E.SUCCESS;
  }

  /** Free the bytes of a removed file. */
  release(node) {
    if (node.kind === 'file' && !node.ro) {
      this.used -= node.size;
      node.data = null;
      node.size = 0;
    }
  }

  /** All regular files below a mount root, sorted: [{path, node}]. */
  files(root) {
    const out = [];
    const walk = (d, prefix) => {
      for (const [name, n] of [...d.children].sort((a, b) => (a[0] < b[0] ? -1 : 1))) {
        if (n.kind === 'dir') walk(n, `${prefix}${name}/`);
        else out.push({ path: prefix + name, node: n });
      }
    };
    walk(root, '');
    return out;
  }
}

/**
 * Build the WASI preview1 import object.
 * @param {{
 *   fs: MemFS, args: string[], env: string[], getMemory: ()=>WebAssembly.Memory,
 *   onLine: (stream:'stdout'|'stderr', text:string, partial:boolean)=>void,
 *   sleepNs: (ns:number)=>void, onActivity?: ()=>void
 * }} cfg
 */
export function makeWasi(cfg) {
  const { fs, getMemory } = cfg;
  const encoder = new TextEncoder();
  const decoder = new TextDecoder('utf-8');
  let lastBuf = null;
  let u8 = null;
  let dv = null;
  const view = () => {
    const buf = getMemory().buffer;
    if (buf !== lastBuf) {
      lastBuf = buf;
      u8 = new Uint8Array(buf);
      dv = new DataView(buf);
    }
  };

  // fd table
  const fds = new Map();
  fds.set(0, { type: 'stdin' });
  fds.set(1, { type: 'stdout', stream: 'stdout' });
  fds.set(2, { type: 'stderr', stream: 'stderr' });
  const preopens = [];
  for (const m of fs.mounts) {
    const fd = 3 + preopens.length;
    fds.set(fd, { type: 'dir', node: m.root, preopen: m.name, read: true, write: false });
    preopens.push(fd);
  }
  let nextFd = 3 + preopens.length;
  const allocFd = (ent) => {
    while (fds.has(nextFd)) nextFd++;
    if (nextFd > 65535) return -1;
    fds.set(nextFd, ent);
    return nextFd++;
  };

  // stdout/stderr line buffering
  const lineBuf = { stdout: [], stderr: [] };
  const lineLen = { stdout: 0, stderr: 0 };
  let outBytes = 0;
  let outLines = 0;
  let outCapped = false;
  const emit = (stream, text, partial) => {
    if (outCapped) return;
    outLines++;
    outBytes += text.length;
    if (outBytes > MAX_OUTPUT_BYTES || outLines > MAX_OUTPUT_LINES) {
      outCapped = true;
      cfg.onLine('stderr', `[preview] guest output exceeded the preview cap (${MAX_OUTPUT_BYTES >> 20} MiB / ${MAX_OUTPUT_LINES} lines); further output is dropped`, false);
      return;
    }
    cfg.onLine(stream, text, partial);
  };
  const flushLine = (stream, partial) => {
    const parts = lineBuf[stream];
    if (!parts.length && partial) return;
    let n = 0;
    for (const p of parts) n += p.length;
    const joined = new Uint8Array(n);
    let o = 0;
    for (const p of parts) {
      joined.set(p, o);
      o += p.length;
    }
    lineBuf[stream] = [];
    lineLen[stream] = 0;
    emit(stream, decoder.decode(joined), partial);
  };
  const writeStd = (stream, bytes) => {
    let start = 0;
    for (let i = 0; i < bytes.length; i++) {
      if (bytes[i] === 0x0a) {
        let seg = bytes.subarray(start, i);
        if (seg.length && seg[seg.length - 1] === 0x0d) seg = seg.subarray(0, seg.length - 1);
        lineBuf[stream].push(seg.slice());
        lineLen[stream] += seg.length;
        flushLine(stream, false);
        start = i + 1;
      }
    }
    if (start < bytes.length) {
      const rest = bytes.subarray(start).slice();
      lineBuf[stream].push(rest);
      lineLen[stream] += rest.length;
      while (lineLen[stream] > MAX_LINE) {
        // over-long line: emit in chunks (the log pane stays bounded)
        const all = lineBuf[stream];
        let n = 0;
        for (const p of all) n += p.length;
        const joined = new Uint8Array(n);
        let o = 0;
        for (const p of all) {
          joined.set(p, o);
          o += p.length;
        }
        lineBuf[stream] = [joined.subarray(MAX_LINE).slice()];
        lineLen[stream] = joined.length - MAX_LINE;
        emit(stream, decoder.decode(joined.subarray(0, MAX_LINE)), true);
      }
    }
  };
  const flushOutput = () => {
    flushLine('stdout', true);
    flushLine('stderr', true);
  };

  // helpers over guest memory
  const str = (ptr, len) => decoder.decode(u8.subarray(ptr, ptr + len));
  const time = {
    realNs: () => BigInt(Math.round((performance.timeOrigin + performance.now()) * 1e3)) * 1000n,
    monoNs: () => BigInt(Math.round(performance.now() * 1e3)) * 1000n,
  };
  const filetype = (ent) => (ent.type === 'stdin' || ent.type === 'stdout' || ent.type === 'stderr' ? FT.CHAR : ent.node.kind === 'dir' ? FT.DIR : FT.REG);

  const writeFilestat = (ptr, node) => {
    dv.setBigUint64(ptr, 0n, true);
    dv.setBigUint64(ptr + 8, BigInt(node.ino), true);
    u8.fill(0, ptr + 16, ptr + 24);
    dv.setUint8(ptr + 16, node.kind === 'dir' ? FT.DIR : FT.REG);
    dv.setBigUint64(ptr + 24, 1n, true);
    dv.setBigUint64(ptr + 32, BigInt(node.kind === 'dir' ? 4096 : node.size), true);
    const t = BigInt(Math.round(node.mtime)) * 1000000n;
    dv.setBigUint64(ptr + 40, t, true);
    dv.setBigUint64(ptr + 48, t, true);
    dv.setBigUint64(ptr + 56, t, true);
  };

  const iovTotal = (iovs, n) => {
    let t = 0;
    for (let i = 0; i < n; i++) t += dv.getUint32(iovs + i * 8 + 4, true);
    return t;
  };

  const readInto = (node, pos, iovs, n) => {
    let done = 0;
    for (let i = 0; i < n; i++) {
      const p = dv.getUint32(iovs + i * 8, true);
      const l = dv.getUint32(iovs + i * 8 + 4, true);
      const avail = Math.max(0, node.size - pos - done);
      const c = Math.min(l, avail);
      if (c > 0) u8.set(node.data.subarray(pos + done, pos + done + c), p);
      done += c;
      if (c < l) break;
    }
    return done;
  };

  const writeFrom = (node, pos, iovs, n) => {
    let off = pos;
    for (let i = 0; i < n; i++) {
      const p = dv.getUint32(iovs + i * 8, true);
      const l = dv.getUint32(iovs + i * 8 + 4, true);
      if (l === 0) continue;
      const e = fs.writeAt(node, off, u8.subarray(p, p + l));
      if (e) return { errno: e, written: off - pos };
      off += l;
    }
    return { errno: 0, written: off - pos };
  };

  const dirEnt = (fd) => {
    const e = fds.get(fd);
    return e && e.type === 'dir' ? e : null;
  };

  const wasi = {
    args_sizes_get(argcPtr, bufSizePtr) {
      view();
      let n = 0;
      for (const a of cfg.args) n += encoder.encode(a).length + 1;
      dv.setUint32(argcPtr, cfg.args.length, true);
      dv.setUint32(bufSizePtr, n, true);
      return 0;
    },
    args_get(argvPtr, bufPtr) {
      view();
      for (const a of cfg.args) {
        dv.setUint32(argvPtr, bufPtr, true);
        argvPtr += 4;
        const b = encoder.encode(a);
        u8.set(b, bufPtr);
        u8[bufPtr + b.length] = 0;
        bufPtr += b.length + 1;
      }
      return 0;
    },
    environ_sizes_get(cntPtr, sizePtr) {
      view();
      let n = 0;
      for (const a of cfg.env) n += encoder.encode(a).length + 1;
      dv.setUint32(cntPtr, cfg.env.length, true);
      dv.setUint32(sizePtr, n, true);
      return 0;
    },
    environ_get(envPtr, bufPtr) {
      view();
      for (const a of cfg.env) {
        dv.setUint32(envPtr, bufPtr, true);
        envPtr += 4;
        const b = encoder.encode(a);
        u8.set(b, bufPtr);
        u8[bufPtr + b.length] = 0;
        bufPtr += b.length + 1;
      }
      return 0;
    },
    clock_res_get(id, resPtr) {
      view();
      if (id > 3) return E.INVAL;
      dv.setBigUint64(resPtr, id === 0 ? 1000n : 1000n, true);
      return 0;
    },
    clock_time_get(id, _precision, timePtr) {
      view();
      let t;
      if (id === 0) t = time.realNs();
      else if (id === 1 || id === 2 || id === 3) t = time.monoNs();
      else return E.INVAL;
      dv.setBigUint64(timePtr, t, true);
      return 0;
    },
    random_get(ptr, len) {
      view();
      for (let o = 0; o < len; o += 65536) crypto.getRandomValues(u8.subarray(ptr + o, ptr + Math.min(len, o + 65536)));
      return 0;
    },
    sched_yield() {
      return 0;
    },
    proc_exit(code) {
      throw new GuestExit('exit', code);
    },
    proc_raise() {
      return E.NOSYS;
    },
    poll_oneoff(inPtr, outPtr, nsubs, neventsPtr) {
      view();
      if (nsubs === 0) return E.INVAL;
      let sleepNs = null;
      const events = [];
      const now = { 0: time.realNs(), 1: time.monoNs() };
      for (let i = 0; i < nsubs; i++) {
        const s = inPtr + i * 48;
        const userdata = dv.getBigUint64(s, true);
        const tag = dv.getUint8(s + 8);
        if (tag === 0) {
          const clk = dv.getUint32(s + 16, true);
          const timeout = dv.getBigUint64(s + 24, true);
          const flags = dv.getUint16(s + 40, true);
          let ns;
          if (flags & 1) ns = timeout - (now[clk === 0 ? 0 : 1] ?? now[1]);
          else ns = timeout;
          if (ns < 0n) ns = 0n;
          const nsn = Number(ns);
          if (sleepNs === null || nsn < sleepNs.ns) sleepNs = { ns: nsn, userdata };
        } else if (tag === 1 || tag === 2) {
          const fd = dv.getUint32(s + 16, true);
          events.push({ userdata, error: fds.has(fd) ? 0 : E.BADF, type: tag, nbytes: 0n });
        } else {
          return E.INVAL;
        }
      }
      if (events.length === 0 && sleepNs) {
        cfg.sleepNs(sleepNs.ns);
        events.push({ userdata: sleepNs.userdata, error: 0, type: 0, nbytes: 0n });
      }
      for (let i = 0; i < events.length; i++) {
        const o = outPtr + i * 32;
        const ev = events[i];
        dv.setBigUint64(o, ev.userdata, true);
        dv.setUint16(o + 8, ev.error, true);
        dv.setUint8(o + 10, ev.type);
        dv.setBigUint64(o + 16, ev.nbytes, true);
        dv.setUint16(o + 24, 0, true);
      }
      dv.setUint32(neventsPtr, events.length, true);
      return 0;
    },

    // ---- file descriptors ----
    fd_prestat_get(fd, ptr) {
      view();
      const e = fds.get(fd);
      if (!e || e.type !== 'dir' || !e.preopen) return E.BADF;
      dv.setUint8(ptr, 0);
      u8.fill(0, ptr + 1, ptr + 4);
      dv.setUint32(ptr + 4, encoder.encode(e.preopen).length, true);
      return 0;
    },
    fd_prestat_dir_name(fd, ptr, len) {
      view();
      const e = fds.get(fd);
      if (!e || e.type !== 'dir' || !e.preopen) return E.BADF;
      const b = encoder.encode(e.preopen);
      u8.set(b.subarray(0, Math.min(len, b.length)), ptr);
      return 0;
    },
    fd_close(fd) {
      if (fd <= 2) return 0;
      const e = fds.get(fd);
      if (!e) return E.BADF;
      fds.delete(fd);
      if (fd < nextFd) nextFd = fd;
      return 0;
    },
    fd_renumber(from, to) {
      const e = fds.get(from);
      if (!e || !fds.has(to)) return E.BADF;
      fds.set(to, e);
      fds.delete(from);
      return 0;
    },
    fd_fdstat_get(fd, ptr) {
      view();
      const e = fds.get(fd);
      if (!e) return E.BADF;
      u8.fill(0, ptr, ptr + 24);
      dv.setUint8(ptr, filetype(e));
      dv.setUint16(ptr + 2, e.append ? 1 : 0, true);
      dv.setBigUint64(ptr + 8, 0xffffffffffffffffn, true);
      dv.setBigUint64(ptr + 16, 0xffffffffffffffffn, true);
      return 0;
    },
    fd_fdstat_set_flags(fd, flags) {
      const e = fds.get(fd);
      if (!e) return E.BADF;
      e.append = (flags & 1) !== 0;
      return 0;
    },
    fd_fdstat_set_rights(fd) {
      return fds.has(fd) ? 0 : E.BADF;
    },
    fd_filestat_get(fd, ptr) {
      view();
      const e = fds.get(fd);
      if (!e) return E.BADF;
      if (e.type === 'stdin' || e.type === 'stdout' || e.type === 'stderr') {
        u8.fill(0, ptr, ptr + 64);
        dv.setUint8(ptr + 16, FT.CHAR);
        dv.setBigUint64(ptr + 24, 1n, true);
        return 0;
      }
      writeFilestat(ptr, e.node);
      return 0;
    },
    fd_filestat_set_size(fd, size) {
      const e = fds.get(fd);
      if (!e || !e.node) return E.BADF;
      if (e.node.kind === 'dir') return E.ISDIR;
      if (e.node.ro || !e.write) return E.BADF;
      if (size > 2 ** 53) return E.FBIG;
      return fs.truncate(e.node, Number(size));
    },
    fd_filestat_set_times(fd) {
      return fds.has(fd) ? 0 : E.BADF;
    },
    fd_advise(fd) {
      return fds.has(fd) ? 0 : E.BADF;
    },
    fd_allocate(fd, off, len) {
      const e = fds.get(fd);
      if (!e || !e.node) return E.BADF;
      if (e.node.ro || !e.write) return E.BADF;
      const end = Number(off + len);
      return end > e.node.size ? fs.truncate(e.node, end) : 0;
    },
    fd_datasync(fd) {
      return fds.has(fd) ? 0 : E.BADF;
    },
    fd_sync(fd) {
      return fds.has(fd) ? 0 : E.BADF;
    },
    fd_read(fd, iovs, n, nreadPtr) {
      view();
      const e = fds.get(fd);
      if (!e) return E.BADF;
      if (e.type === 'stdin') {
        dv.setUint32(nreadPtr, 0, true);
        return 0;
      }
      if (e.type === 'stdout' || e.type === 'stderr') return E.BADF;
      if (e.node.kind === 'dir') return E.ISDIR;
      if (!e.read) return E.BADF;
      const got = readInto(e.node, e.pos, iovs, n);
      e.pos += got;
      dv.setUint32(nreadPtr, got, true);
      return 0;
    },
    fd_pread(fd, iovs, n, offset, nreadPtr) {
      view();
      const e = fds.get(fd);
      if (!e) return E.BADF;
      if (e.type !== 'file') return e.type === 'dir' ? E.ISDIR : E.SPIPE;
      if (!e.read) return E.BADF;
      const got = readInto(e.node, Number(offset), iovs, n);
      dv.setUint32(nreadPtr, got, true);
      return 0;
    },
    fd_write(fd, iovs, n, nwrittenPtr) {
      view();
      const e = fds.get(fd);
      if (!e) return E.BADF;
      if (e.type === 'stdout' || e.type === 'stderr') {
        let total = 0;
        for (let i = 0; i < n; i++) {
          const p = dv.getUint32(iovs + i * 8, true);
          const l = dv.getUint32(iovs + i * 8 + 4, true);
          writeStd(e.stream, u8.subarray(p, p + l));
          total += l;
        }
        dv.setUint32(nwrittenPtr, total, true);
        if (cfg.onActivity) cfg.onActivity();
        return 0;
      }
      if (e.type === 'stdin') return E.BADF;
      if (e.node.kind === 'dir') return E.ISDIR;
      if (e.node.ro) return E.ROFS;
      if (!e.write) return E.BADF;
      if (e.append) e.pos = e.node.size;
      const r = writeFrom(e.node, e.pos, iovs, n);
      e.pos += r.written;
      dv.setUint32(nwrittenPtr, r.written, true);
      return r.errno;
    },
    fd_pwrite(fd, iovs, n, offset, nwrittenPtr) {
      view();
      const e = fds.get(fd);
      if (!e) return E.BADF;
      if (e.type !== 'file') return e.type === 'dir' ? E.ISDIR : E.SPIPE;
      if (e.node.ro) return E.ROFS;
      if (!e.write) return E.BADF;
      const r = writeFrom(e.node, Number(offset), iovs, n);
      dv.setUint32(nwrittenPtr, r.written, true);
      return r.errno;
    },
    fd_seek(fd, offset, whence, newPtr) {
      view();
      const e = fds.get(fd);
      if (!e) return E.BADF;
      if (e.type !== 'file') return e.type === 'dir' ? E.ISDIR : E.SPIPE;
      let base;
      if (whence === 0) base = 0;
      else if (whence === 1) base = e.pos;
      else if (whence === 2) base = e.node.size;
      else return E.INVAL;
      const np = base + Number(offset);
      if (np < 0) return E.INVAL;
      e.pos = np;
      dv.setBigUint64(newPtr, BigInt(np), true);
      return 0;
    },
    fd_tell(fd, ptr) {
      view();
      const e = fds.get(fd);
      if (!e) return E.BADF;
      if (e.type !== 'file') return E.SPIPE;
      dv.setBigUint64(ptr, BigInt(e.pos), true);
      return 0;
    },
    fd_readdir(fd, buf, bufLen, cookie, usedPtr) {
      view();
      const e = dirEnt(fd);
      if (!e) return fds.has(fd) ? E.NOTDIR : E.BADF;
      const dir = e.node;
      const entries = [
        { name: '.', node: dir },
        { name: '..', node: dir.parent || dir },
        ...[...dir.children].sort((a, b) => (a[0] < b[0] ? -1 : 1)).map(([name, node]) => ({ name, node })),
      ];
      let used = 0;
      for (let i = Number(cookie); i < entries.length && used < bufLen; i++) {
        const nb = encoder.encode(entries[i].name);
        const rec = new Uint8Array(24 + nb.length);
        const rdv = new DataView(rec.buffer);
        rdv.setBigUint64(0, BigInt(i + 1), true);
        rdv.setBigUint64(8, BigInt(entries[i].node.ino), true);
        rdv.setUint32(16, nb.length, true);
        rdv.setUint8(20, entries[i].node.kind === 'dir' ? FT.DIR : FT.REG);
        rec.set(nb, 24);
        const c = Math.min(rec.length, bufLen - used);
        u8.set(rec.subarray(0, c), buf + used);
        used += c;
        if (c < rec.length) break;
      }
      dv.setUint32(usedPtr, used, true);
      return 0;
    },

    // ---- paths ----
    path_open(dirfd, _dirflags, pathPtr, pathLen, oflags, rightsBase, _rightsInh, fdflags, outPtr) {
      view();
      const d = dirEnt(dirfd);
      if (!d) return fds.has(dirfd) ? E.NOTDIR : E.BADF;
      const r = fs.resolve(d.node, str(pathPtr, pathLen));
      if (r.errno) return r.errno;
      const wantWrite = (rightsBase & RIGHT_FD_WRITE) !== 0n;
      const wantRead = (rightsBase & RIGHT_FD_READ) !== 0n || rightsBase === 0n;
      let node = r.node;
      if (node) {
        if (oflags & OFLAG.CREAT && oflags & OFLAG.EXCL) return E.EXIST;
        if (oflags & OFLAG.DIRECTORY && node.kind !== 'dir') return E.NOTDIR;
        if (r.trailing && node.kind !== 'dir') return E.NOTDIR;
        if (node.kind === 'dir' && (wantWrite || oflags & OFLAG.TRUNC)) return E.ISDIR;
        if (node.kind === 'file' && node.ro && (wantWrite || oflags & OFLAG.TRUNC)) return E.ROFS;
        if (node.kind === 'file' && oflags & OFLAG.TRUNC) {
          const e = fs.truncate(node, 0);
          if (e) return e;
        }
      } else {
        if (!(oflags & OFLAG.CREAT) || oflags & OFLAG.DIRECTORY) return E.NOENT;
        if (r.name === null) return E.INVAL;
        if (r.parent.ro) return E.ROFS;
        if (r.trailing) return E.NOTDIR;
        node = new Node('file', r.parent, false);
        node.data = new Uint8Array(0);
        r.parent.children.set(r.name, node);
        r.parent.mtime = Date.now();
      }
      const ent =
        node.kind === 'dir'
          ? { type: 'dir', node, read: true, write: false }
          : { type: 'file', node, pos: 0, read: wantRead, write: wantWrite && !node.ro, append: (fdflags & 1) !== 0 };
      const fd = allocFd(ent);
      if (fd < 0) return E.MFILE;
      dv.setUint32(outPtr, fd, true);
      return 0;
    },
    path_filestat_get(dirfd, _flags, pathPtr, pathLen, outPtr) {
      view();
      const d = dirEnt(dirfd);
      if (!d) return fds.has(dirfd) ? E.NOTDIR : E.BADF;
      const r = fs.resolve(d.node, str(pathPtr, pathLen));
      if (r.errno) return r.errno;
      if (!r.node) return E.NOENT;
      if (r.trailing && r.node.kind !== 'dir') return E.NOTDIR;
      writeFilestat(outPtr, r.node);
      return 0;
    },
    path_filestat_set_times(dirfd) {
      return dirEnt(dirfd) ? 0 : E.BADF;
    },
    path_create_directory(dirfd, pathPtr, pathLen) {
      view();
      const d = dirEnt(dirfd);
      if (!d) return fds.has(dirfd) ? E.NOTDIR : E.BADF;
      const r = fs.resolve(d.node, str(pathPtr, pathLen));
      if (r.errno) return r.errno;
      if (r.node || r.name === null) return E.EXIST;
      if (r.parent.ro) return E.ROFS;
      r.parent.children.set(r.name, new Node('dir', r.parent, false));
      return 0;
    },
    path_remove_directory(dirfd, pathPtr, pathLen) {
      view();
      const d = dirEnt(dirfd);
      if (!d) return fds.has(dirfd) ? E.NOTDIR : E.BADF;
      const r = fs.resolve(d.node, str(pathPtr, pathLen));
      if (r.errno) return r.errno;
      if (!r.node) return E.NOENT;
      if (r.name === null) return E.INVAL; // a mount root
      if (r.node.kind !== 'dir') return E.NOTDIR;
      if (r.parent.ro) return E.ROFS;
      if (r.node.children.size) return E.NOTEMPTY;
      r.parent.children.delete(r.name);
      return 0;
    },
    path_unlink_file(dirfd, pathPtr, pathLen) {
      view();
      const d = dirEnt(dirfd);
      if (!d) return fds.has(dirfd) ? E.NOTDIR : E.BADF;
      const r = fs.resolve(d.node, str(pathPtr, pathLen));
      if (r.errno) return r.errno;
      if (!r.node) return E.NOENT;
      if (r.name === null || r.node.kind === 'dir') return E.ISDIR;
      if (r.parent.ro) return E.ROFS;
      r.parent.children.delete(r.name);
      fs.release(r.node);
      return 0;
    },
    path_rename(oldfd, oldPtr, oldLen, newfd, newPtr, newLen) {
      view();
      const od = dirEnt(oldfd);
      const nd = dirEnt(newfd);
      if (!od || !nd) return E.BADF;
      const a = fs.resolve(od.node, str(oldPtr, oldLen));
      if (a.errno) return a.errno;
      if (!a.node || a.name === null) return a.node ? E.INVAL : E.NOENT;
      const b = fs.resolve(nd.node, str(newPtr, newLen));
      if (b.errno) return b.errno;
      if (b.name === null) return E.INVAL;
      if (a.parent.ro || b.parent.ro) return E.ROFS;
      // same mount only
      const rootOf = (n) => {
        while (n.parent) n = n.parent;
        return n;
      };
      if (rootOf(a.parent) !== rootOf(b.parent)) return E.XDEV;
      if (b.node) {
        if (b.node.kind === 'dir' && (a.node.kind !== 'dir' || b.node.children.size)) return b.node.kind === 'dir' && b.node.children.size ? E.NOTEMPTY : E.ISDIR;
        if (b.node.kind === 'file' && a.node.kind === 'dir') return E.NOTDIR;
        if (b.node === a.node) return 0;
        fs.release(b.node);
      }
      for (let p = b.parent; p; p = p.parent) if (p === a.node) return E.INVAL; // dir into itself
      a.parent.children.delete(a.name);
      b.parent.children.set(b.name, a.node);
      a.node.parent = b.parent;
      return 0;
    },
    path_link() {
      return E.NOTSUP;
    },
    path_symlink() {
      return E.NOTSUP;
    },
    path_readlink() {
      return E.INVAL;
    },

    // ---- sockets: not available ----
    sock_accept: () => E.NOSYS,
    sock_recv: () => E.NOSYS,
    sock_send: () => E.NOSYS,
    sock_shutdown: () => E.NOSYS,
  };
  return { wasi, flushOutput, fds };
}
