// tar.js: a small ustar/pax/GNU-tolerant tar reader and the gpurun package manifest parser
// (mirrors internal/pkg: validation rules, limit defaults). Files are returned as views into the
// original buffer (no copies).

const dec = new TextDecoder();

export const DEFAULTS = {
  MAX_MEMORY_PAGES: 16384,
  HEARTBEAT_TIMEOUT_SECONDS: 300,
  MAX_PAGES_CAP: 65536,
};

function cstr(b, off, len) {
  let end = off;
  const stop = off + len;
  while (end < stop && b[end] !== 0) end++;
  return dec.decode(b.subarray(off, end));
}

function parseNum(b, off, len) {
  if (b[off] & 0x80) {
    // GNU base-256
    let v = b[off] & 0x7f;
    for (let i = 1; i < len; i++) v = v * 256 + b[off + i];
    return v;
  }
  const s = cstr(b, off, len).trim();
  if (s === '') return 0;
  const v = parseInt(s, 8);
  if (Number.isNaN(v)) throw new Error(`tar: bad number field "${s}"`);
  return v;
}

function parsePax(data) {
  const out = {};
  let i = 0;
  while (i < data.length) {
    let sp = i;
    while (sp < data.length && data[sp] !== 0x20) sp++;
    const len = parseInt(dec.decode(data.subarray(i, sp)), 10);
    if (!(len > 0) || i + len > data.length) throw new Error('tar: malformed pax header');
    const rec = dec.decode(data.subarray(sp + 1, i + len - 1)); // strip trailing \n
    const eq = rec.indexOf('=');
    if (eq > 0) out[rec.slice(0, eq)] = rec.slice(eq + 1);
    i += len;
  }
  return out;
}

function validName(p) {
  if (p === '' || p === '.' || p.startsWith('/') || p.includes('\\') || p.includes('\0')) return false;
  return p.split('/').every((s) => s !== '' && s !== '.' && s !== '..');
}

/**
 * @param {ArrayBuffer|Uint8Array} input
 * @param {{maxTotal?:number}} [opts]
 * @returns {Map<string,Uint8Array>} regular files by clean path
 */
export function readTar(input, opts = {}) {
  const b = input instanceof Uint8Array ? input : new Uint8Array(input);
  const maxTotal = opts.maxTotal || 2 * 1024 * 1024 * 1024;
  const files = new Map();
  let pos = 0;
  let total = 0;
  let pax = {};
  let gnuName = null;
  while (pos + 512 <= b.length) {
    const h = b.subarray(pos, pos + 512);
    if (h.every((x) => x === 0)) break; // end-of-archive marker
    // checksum
    let sum = 0;
    for (let i = 0; i < 512; i++) sum += i >= 148 && i < 156 ? 0x20 : h[i];
    const want = parseNum(h, 148, 8);
    if (sum !== want) throw new Error(`tar: bad header checksum at offset ${pos} (not a tar file?)`);
    let name = cstr(h, 0, 100);
    const magic = cstr(h, 257, 6);
    if (magic.startsWith('ustar')) {
      const prefix = cstr(h, 345, 155);
      if (prefix) name = `${prefix}/${name}`;
    }
    let size = parseNum(h, 124, 12);
    const type = String.fromCharCode(h[156] || 0x30);
    pos += 512;
    if (type === 'x' || type === 'g' || type === 'L' || type === 'K') {
      if (pos + size > b.length) throw new Error('tar: truncated header record');
      const data = b.subarray(pos, pos + size);
      pos += Math.ceil(size / 512) * 512;
      if (type === 'x') pax = { ...pax, ...parsePax(data) };
      else if (type === 'L') gnuName = cstr(data, 0, data.length);
      continue; // 'g' (global) and 'K' (long link target) are not needed
    }
    if (pax.path !== undefined) name = pax.path;
    else if (gnuName !== null) name = gnuName;
    if (pax.size !== undefined) size = parseInt(pax.size, 10);
    pax = {};
    gnuName = null;
    if (name.startsWith('/')) throw new Error(`tar entry "${name}": absolute path not allowed`);
    if (name.includes('\\') || name.includes('\0')) throw new Error(`tar entry "${name}": invalid characters in path`);
    const isDir = type === '5';
    const stripped = name.replace(/\/+$/, '');
    const clean = stripped.split('/').filter((s) => s !== '.').join('/');
    if (clean === '' && isDir) continue;
    for (const seg of stripped.split('/')) if (seg === '..') throw new Error(`tar entry "${name}": path traversal not allowed`);
    if (!validName(clean)) throw new Error(`tar entry "${name}": invalid path`);
    if (isDir) continue;
    if (type === '1' || type === '2') throw new Error(`tar entry "${name}": links not allowed`);
    if (type !== '0' && type !== '7') throw new Error(`tar entry "${name}": non-regular file (type "${type}") not allowed`);
    total += size;
    if (size < 0 || total > maxTotal) throw new Error(`package exceeds ${maxTotal} bytes`);
    if (pos + size > b.length) throw new Error(`tar entry "${name}": truncated (file is shorter than its header says)`);
    if (files.has(clean)) throw new Error(`tar entry "${name}": duplicate`);
    files.set(clean, b.subarray(pos, pos + size));
    pos += Math.ceil(size / 512) * 512;
  }
  for (const p of files.keys()) {
    const parts = p.split('/');
    for (let i = 1; i < parts.length; i++) {
      const d = parts.slice(0, i).join('/');
      if (files.has(d)) throw new Error(`tar entry "${p}" conflicts with file "${d}"`);
    }
  }
  return files;
}

/** Parse manifest.json like internal/pkg.ParseManifest (applies the same defaults). */
export function parseManifest(bytes) {
  let m;
  try {
    m = JSON.parse(dec.decode(bytes));
  } catch (e) {
    throw new Error(`invalid manifest.json: ${e.message}`);
  }
  if (!m || typeof m !== 'object') throw new Error('invalid manifest.json: not an object');
  if (!m.name) throw new Error('manifest: name is required');
  if (!m.entry) throw new Error('manifest: entry is required');
  const lim = { ...(m.limits || {}) };
  for (const k of ['max_memory_pages', 'timeout_seconds', 'heartbeat_timeout_seconds', 'max_checkpoint_bytes']) {
    if (lim[k] === undefined || lim[k] === null) lim[k] = 0;
    if (typeof lim[k] !== 'number' || lim[k] < 0) throw new Error('manifest: limits must not be negative');
  }
  if (lim.max_memory_pages === 0) lim.max_memory_pages = DEFAULTS.MAX_MEMORY_PAGES;
  if (lim.max_memory_pages > DEFAULTS.MAX_PAGES_CAP) throw new Error(`manifest: max_memory_pages ${lim.max_memory_pages} exceeds ${DEFAULTS.MAX_PAGES_CAP}`);
  if (lim.heartbeat_timeout_seconds === 0) lim.heartbeat_timeout_seconds = DEFAULTS.HEARTBEAT_TIMEOUT_SECONDS;
  const entry = m.entry
    .split('/')
    .filter((s) => s !== '.')
    .join('/');
  if (!validName(entry)) throw new Error(`manifest: invalid entry path "${m.entry}"`);
  return {
    name: String(m.name),
    version: String(m.version || ''),
    entry,
    args: Array.isArray(m.args) ? m.args.map(String) : [],
    limits: lim,
    checkpoint: m.checkpoint || { supported: false },
  };
}
