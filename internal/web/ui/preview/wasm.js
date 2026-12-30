// wasm.js: minimal WebAssembly binary helpers (no dependencies): list a module's imports and cap its
// linear memory. A module that defines its own memory (Go wasip1, Rust wasm32-wasip1) cannot be limited
// from outside, so the memory section's maximum is rewritten to min(declared max, manifest
// max_memory_pages). This is the browser equivalent of wazero's WithMemoryLimitPages.

function leb(b, i) {
  let result = 0;
  let shift = 0;
  for (;;) {
    const byte = b[i++];
    if (byte === undefined) throw new Error('wasm: truncated LEB128');
    result += (byte & 0x7f) * 2 ** shift; // not bit ops: values may exceed 2^31
    if (!(byte & 0x80)) return [result, i];
    shift += 7;
    if (shift > 63) throw new Error('wasm: LEB128 too long');
  }
}

function encLeb(n) {
  const out = [];
  do {
    let byte = n % 128;
    n = Math.floor(n / 128);
    if (n > 0) byte |= 0x80;
    out.push(byte);
  } while (n > 0);
  return out;
}

function sections(b) {
  if (b.length < 8 || b[0] !== 0 || b[1] !== 0x61 || b[2] !== 0x73 || b[3] !== 0x6d) throw new Error('not a WebAssembly binary (bad magic)');
  const out = [];
  let i = 8;
  while (i < b.length) {
    const id = b[i];
    const [size, p] = leb(b, i + 1);
    if (p + size > b.length) throw new Error('wasm: section extends past the end of the file');
    out.push({ id, hdr: i, start: p, end: p + size });
    i = p + size;
  }
  return out;
}

function readName(b, i) {
  const [n, p] = leb(b, i);
  return [new TextDecoder().decode(b.subarray(p, p + n)), p + n];
}

function readLimits(b, i) {
  const flags = b[i++];
  let min;
  let max = null;
  [min, i] = leb(b, i);
  if (flags & 1) [max, i] = leb(b, i);
  return { flags, min, max, next: i, shared: !!(flags & 2), mem64: !!(flags & 4) };
}

/** @returns {{module:string,name:string,kind:'func'|'table'|'memory'|'global'|'tag', memory?:object}[]} */
export function wasmImports(bytes) {
  const b = bytes instanceof Uint8Array ? bytes : new Uint8Array(bytes);
  const sec = sections(b).find((s) => s.id === 2);
  if (!sec) return [];
  let [n, i] = leb(b, sec.start);
  const out = [];
  const kinds = ['func', 'table', 'memory', 'global', 'tag'];
  for (let k = 0; k < n; k++) {
    let mod;
    let name;
    [mod, i] = readName(b, i);
    [name, i] = readName(b, i);
    const kind = b[i++];
    const rec = { module: mod, name, kind: kinds[kind] || `kind${kind}` };
    if (kind === 0) {
      [, i] = leb(b, i);
    } else if (kind === 1) {
      i++; // reftype
      i = readLimits(b, i).next;
    } else if (kind === 2) {
      const l = readLimits(b, i);
      rec.memory = { min: l.min, max: l.max, shared: l.shared, mem64: l.mem64 };
      i = l.next;
    } else if (kind === 3) {
      i += 2;
    } else if (kind === 4) {
      i++;
      [, i] = leb(b, i);
    } else {
      throw new Error(`wasm: unknown import kind ${kind}`);
    }
    out.push(rec);
  }
  return out;
}

/**
 * Return a copy of the module whose defined memory has maximum <= maxPages (and report the declared
 * numbers). Throws a readable error when the module's initial memory already exceeds the cap.
 * @returns {{bytes:Uint8Array, memory:null|{min:number,declaredMax:number|null,max:number}}}
 */
export function capMemory(bytes, maxPages) {
  const b = bytes instanceof Uint8Array ? bytes : new Uint8Array(bytes);
  const sec = sections(b).find((s) => s.id === 5);
  if (!sec) return { bytes: b, memory: null };
  let [n, i] = leb(b, sec.start);
  const parts = [];
  let info = null;
  for (let k = 0; k < n; k++) {
    const l = readLimits(b, i);
    i = l.next;
    if (l.mem64 || l.shared) {
      // Go and Rust wasip1 guests use neither; the gpu ABI needs plain 32-bit memory.
      throw new Error('wasm: shared or 64-bit memories are not supported by the preview runtime');
    }
    if (l.min > maxPages) {
      throw new Error(`the module needs ${l.min} initial memory pages (${(l.min * 64) / 1024} MiB) but max_memory_pages is ${maxPages}`);
    }
    const max = l.max === null ? maxPages : Math.min(l.max, maxPages);
    if (k === 0) info = { min: l.min, declaredMax: l.max, max };
    parts.push(Uint8Array.from([0x01, ...encLeb(l.min), ...encLeb(max)]));
  }
  const payload = [...encLeb(n)];
  for (const p of parts) for (const x of p) payload.push(x);
  const head = b.subarray(0, sec.hdr);
  const tail = b.subarray(sec.end);
  const sizeBytes = encLeb(payload.length);
  const out = new Uint8Array(head.length + 1 + sizeBytes.length + payload.length + tail.length);
  let o = 0;
  out.set(head, o);
  o += head.length;
  out[o++] = 5;
  out.set(sizeBytes, o);
  o += sizeBytes.length;
  out.set(payload, o);
  o += payload.length;
  out.set(tail, o);
  return { bytes: out, memory: info };
}
