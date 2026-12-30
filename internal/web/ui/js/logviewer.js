// Log viewer: virtualised rows (fixed height, or measured heights in wrap mode), sparse chunk cache for huge logs,
// grep-like search (plain / case / regex, match count, next / previous, only-matching with context), stream filter,
// follow-tail that never fights the user's scrolling, live tail, copy and download. Text only, never markup.
import { h, uid, debounce } from "./dom.js";
import { API, getJSON, qs } from "./api.js";
import { cleanLogText, num } from "./format.js";
import { live } from "./live.js";
import { announce } from "./announce.js";

const CHUNK = 500, SMALL = 20000, PAGE = 5000, OVERSCAN = 8, MAX_RENDER_CHARS = 20000, COPY_MAX = 20000;
const STREAMS = ["stdout", "stderr", "log", "event"];
const pref = (k, d) => { try { const v = localStorage.getItem("gpurun.log." + k); return v === null ? d : v === "1"; } catch { return d; } };
const setPref = (k, v) => { try { localStorage.setItem("gpurun.log." + k, v ? "1" : "0"); } catch { /* ignore */ } };
const escapeRe = (s) => s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");

class Heights { // Fenwick tree of row heights (wrap mode); unmeasured rows use an adaptive default estimate
  constructor(n, d) { this.d = d; this.n = 0; this.hs = new Float64Array(0); this.meas = new Uint8Array(0); this.resize(n); }
  resize(n, keep = true) {
    const oh = keep ? this.hs : null, om = keep ? this.meas : null;
    this.n = n; this.hs = new Float64Array(n).fill(this.d); this.meas = new Uint8Array(n);
    if (oh) { const m = Math.min(oh.length, n); this.hs.set(oh.subarray(0, m)); this.meas.set(om.subarray(0, m)); }
    this.rebuild();
  }
  rebuild() {
    const n = this.n; this.fw = new Float64Array(n + 1);
    for (let i = 0; i < n; i++) { this.fw[i + 1] += this.hs[i]; const j = (i + 1) + ((i + 1) & -(i + 1)); if (j <= n) this.fw[j] += this.fw[i + 1]; }
  }
  setDefault(d) { this.d = d; for (let i = 0; i < this.n; i++) if (!this.meas[i]) this.hs[i] = d; this.rebuild(); }
  set(i, v) { this.meas[i] = 1; const dlt = v - this.hs[i]; if (!dlt) return false; this.hs[i] = v; for (let j = i + 1; j <= this.n; j += j & -j) this.fw[j] += dlt; return true; }
  prefix(i) { let s = 0; for (let j = i; j > 0; j -= j & -j) s += this.fw[j]; return s; }
  total() { return this.prefix(this.n); }
  find(y) { // index of the row containing offset y
    let pos = 0, rem = y; let bit = 1; while (bit * 2 <= this.n) bit *= 2;
    for (; bit; bit >>= 1) { const nx = pos + bit; if (nx <= this.n && this.fw[nx] <= rem) { pos = nx; rem -= this.fw[nx]; } }
    return Math.min(pos, Math.max(0, this.n - 1));
  }
}

export function createLogViewer(opts) {
  const id = uid("log");
  const narrow = window.matchMedia && window.matchMedia("(max-width: 40rem)").matches;
  const S = {
    total: 0, cache: new Map(), loading: new Set(), local: !opts.jobId, full: false,
    view: null, wrap: pref("wrap", narrow), ts: pref("ts", !narrow), follow: Boolean(opts.follow), live: Boolean(opts.live),
    q: "", cs: false, rx: false, streams: { stdout: true, stderr: true, log: true, event: true }, only: false, ctx: 2,
    matches: [], matchSet: new Set(), cur: -1, searching: false, err: "", gen: 0, matcher: null,
    pending: [], holdSearch: false, holdSel: false, ver: 0, rh: 20, estH: 0, expectTop: 0, newBelow: 0, es: null, destroyed: false, lastKey: "",
  };
  let hi = null;

  // ---- DOM
  const q = h("input", { type: "search", id: `${id}-q`, class: "log-search", autocomplete: "off", spellcheck: "false", "data-search": "1", enterkeyhint: "search" });
  const prevBtn = h("button", { type: "button", class: "nav-btn" }, "Previous match");
  const nextBtn = h("button", { type: "button", class: "nav-btn" }, "Next match");
  const countEl = h("span", { class: "log-count", id: `${id}-count` }, "");
  const cb = (label, on, onchange, extra = {}) => { const i = h("input", { type: "checkbox", checked: on, ...extra }); i.addEventListener("change", () => onchange(i.checked)); return [h("label", { class: "check" }, i, label), i]; };
  const [caseL] = cb("Match case", false, (v) => { S.cs = v; search(); });
  const [rxL] = cb("Regular expression", false, (v) => { S.rx = v; search(); });
  const [onlyL] = cb("Show only matching lines", false, (v) => { S.only = v; ctxIn.disabled = !v; search(); });
  const ctxIn = h("input", { type: "number", min: "0", max: "50", value: "2", id: `${id}-ctx`, disabled: true, class: "ctx-in" });
  ctxIn.addEventListener("change", () => { S.ctx = Math.max(0, Math.min(50, Number(ctxIn.value) || 0)); search(); });
  const streamLs = STREAMS.map((s) => cb(s, true, (v) => { S.streams[s] = v; search(); })[0]);
  const mkToggle = (label, on, fn) => { const b = h("button", { type: "button", "aria-pressed": String(on) }, label); b.addEventListener("click", () => { const v = b.getAttribute("aria-pressed") !== "true"; b.setAttribute("aria-pressed", String(v)); fn(v); }); return b; };
  const tsBtn = mkToggle("Timestamps", S.ts, (v) => { S.ts = v; setPref("ts", v); scroller.classList.toggle("no-ts", !v); S.ver++; resetHeights(); render(); });
  const wrapBtn = mkToggle("Wrap lines", S.wrap, (v) => { S.wrap = v; setPref("wrap", v); scroller.classList.toggle("wrap", v); scroller.scrollLeft = 0; resetHeights(); S.ver++; render(); });
  const followBtn = mkToggle("Follow tail", S.follow, (v) => setFollow(v, true));
  const copyBtn = h("button", { type: "button" }, "Copy visible lines");
  const dlBtn = h("button", { type: "button" }, "Download log");
  const statusEl = h("div", { class: "log-status", id: `${id}-status` }, "Loading log…");
  const scroller = h("div", { class: `log-scroller${S.wrap ? " wrap" : ""}${S.ts ? "" : " no-ts"}`, tabindex: "0", role: "region", "aria-label": `${opts.label || "Log"} lines (scrollable, virtualised)`, "aria-describedby": `${id}-status` });
  const spacer = h("div", { class: "log-spacer", "aria-hidden": "true" });
  const rowsEl = h("div", { class: "log-rows" });
  scroller.append(spacer, rowsEl);
  const note = h("p", { class: "log-note" }, "Large logs are loaded in pieces as you scroll; long logs are searched on the server. Lines never render as markup. ANSI colour codes are removed.");
  const optsDet = h("details", { class: "log-opts", open: window.innerWidth > 700 }, h("summary", {}, "Search options, streams and display"),
    h("div", { class: "log-toolbar" },
      h("div", { class: "group" }, caseL, rxL, onlyL, h("label", { class: "check", for: `${id}-ctx` }, "Context lines"), ctxIn),
      h("fieldset", {}, h("legend", {}, "Streams"), streamLs),
      h("div", { class: "group" }, tsBtn, wrapBtn, followBtn, copyBtn, dlBtn)));
  const searchRow = h("div", { class: "log-toolbar log-searchrow", role: "search", "aria-label": `Search ${opts.label || "log"}` },
    h("div", { class: "field grow" }, h("label", { for: `${id}-q` }, "Search this log"), q),
    h("div", { class: "group" }, prevBtn, nextBtn), countEl);
  const el = h("div", { class: "log-viewer", id: opts.id }, searchRow, optsDet, statusEl, scroller, note);

  // ---- data
  const viewLen = () => (S.view ? S.view.seqs.length : S.total);
  const seqAt = (i) => (S.view ? S.view.seqs[i] : i);
  function viewIndexOf(seq) {
    if (!S.view) return seq < S.total ? seq : -1;
    const a = S.view.seqs; let lo = 0, hi2 = a.length - 1;
    while (lo <= hi2) { const m = (lo + hi2) >> 1; if (a[m] === seq) return m; if (a[m] < seq) lo = m + 1; else hi2 = m - 1; }
    return -1;
  }
  function ingest(l) {
    const t = cleanLogText(l.text);
    const rec = { seq: l.seq, ts: l.ts, stream: l.stream, level: l.level, text: t };
    S.cache.set(l.seq, rec);
    return rec;
  }
  function resetHeights() { hi = S.wrap ? new Heights(viewLen(), S.estH || S.rh) : null; }
  const allStreams = () => STREAMS.every((s) => S.streams[s]);
  const activeStreams = () => STREAMS.filter((s) => S.streams[s]);
  function lineMatches(rec) { const m = S.matcher; if (!m) return true; m.lastIndex = 0; return m.test(rec.text); }
  function buildMatcher() {
    S.err = "";
    if (!S.q) return null;
    try { return new RegExp(S.rx ? S.q : escapeRe(S.q), S.cs ? "g" : "gi"); } catch (e) { S.err = e.message; return null; }
  }

  async function fetchRange(from, limit) {
    const r = await getJSON(`/jobs/${encodeURIComponent(opts.jobId)}/log`, { from, limit });
    for (const l of r.lines) ingest(l);
    if (r.total_lines != null && r.total_lines > S.total) setTotal(r.total_lines);
    return r;
  }
  function setTotal(n) {
    S.total = n;
    scroller.style.setProperty("--ln-digits", String(Math.max(4, String(n).length)));
    if (!S.view) hi?.resize(n);
  }
  async function loadChunk(c) {
    if (S.local || S.loading.has(c) || S.destroyed) return;
    S.loading.add(c);
    try { await fetchRange(c * CHUNK, CHUNK); S.ver++; render(); } catch (e) { statusEl.textContent = `Could not load part of the log: ${e.message}`; } finally { S.loading.delete(c); }
  }
  function ensure(first, last) {
    if (S.local) return;
    const need = new Set();
    for (let i = first; i <= last; i++) { const s = seqAt(i); if (s != null && !S.cache.has(s)) need.add(Math.floor(s / CHUNK)); }
    for (const c of need) loadChunk(c);
  }
  async function loadAllSmall() {
    let from = 0;
    while (!S.destroyed && from < S.total) {
      if (S.cache.has(from) && S.cache.has(Math.min(from + PAGE, S.total) - 1)) { from += PAGE; continue; }
      const r = await fetchRange(from, PAGE); from = r.next_seq ?? from + PAGE;
      if (!r.lines.length) break;
    }
    S.full = true; S.ver++; render();
    if (S.q || !allStreams()) search();
  }

  // ---- search / filter
  const search = debounce(recompute, 120);
  async function recompute() {
    const gen = ++S.gen; S.dirty = false;
    S.matcher = buildMatcher();
    const streamsOn = !allStreams();
    S.searching = false;
    if (S.q && !S.matcher) { S.matches = []; S.matchSet = new Set(); S.cur = -1; S.view = null; resetHeights(); S.ver++; render(); updateUI(); return; }
    if (!S.q && !streamsOn) { S.matches = []; S.matchSet = new Set(); S.cur = -1; S.view = null; resetHeights(); S.ver++; render(); updateUI(); return; }
    const t0 = performance.now();
    const topSeq = seqAt(Math.min(viewLen() - 1, Math.max(0, topIndex())));
    let matchSeqs = [], listSeqs = null;
    const server = !S.local && !S.full;
    const streamOk = (r) => S.streams[r.stream] !== false;
    if (!server) {
      matchSeqs = []; const all = [];
      for (let s = 0; s < S.total; s++) {
        const r = S.cache.get(s); if (!r || !streamOk(r)) continue;
        if (streamsOn) all.push(s);
        if (S.q && lineMatches(r)) matchSeqs.push(s);
      }
      if (S.q && S.only) listSeqs = withContext(matchSeqs);
      else if (streamsOn) listSeqs = all;
    } else {
      S.searching = true; updateUI();
      const streams = streamsOn ? activeStreams() : [];
      if (S.q) {
        const r = await serverSeqs({ q: S.q, rx: S.rx, streams }, gen, (n) => { countEl.textContent = `Searching… ${num(n)} so far`; });
        if (r === null) return; matchSeqs = r;
      }
      if (S.q && S.only) listSeqs = withContext(matchSeqs);
      else if (streamsOn) { const r = await serverSeqs({ q: "", rx: false, streams }, gen, () => {}); if (r === null) return; listSeqs = r; }
    }
    if (gen !== S.gen) return;
    S.searching = false;
    S.matches = matchSeqs; S.matchSet = new Set(matchSeqs);
    S.view = listSeqs ? { seqs: listSeqs } : null;
    resetHeights(); S.ver++;
    S.cur = -1;
    if (matchSeqs.length) { let k = matchSeqs.findIndex((s) => s >= topSeq); if (k < 0) k = 0; S.cur = k; gotoMatch(k, false); } else { render(); }
    S.lastSearchMs = performance.now() - t0;
    el.dataset.searchMs = S.lastSearchMs.toFixed(1);
    updateUI();
    if (S.q) announce(matchSeqs.length ? `${num(matchSeqs.length)} matches` : "No matches");
  }
  function withContext(seqs) {
    const out = []; let next = 0; const c = S.ctx;
    for (const s of seqs) { const a = Math.max(next, s - c), b = Math.min(S.total - 1, s + c); for (let x = a; x <= b; x++) out.push(x); next = Math.max(next, b + 1); }
    return out;
  }
  async function serverSeqs({ q: text, rx, streams }, gen, onProgress) {
    const out = []; let from = 0;
    for (;;) {
      const r = await getJSON(`/jobs/${encodeURIComponent(opts.jobId)}/log`, { from, limit: PAGE, q: text || undefined, regex: rx ? 1 : undefined, case: S.cs ? 1 : undefined, stream: streams.length ? streams.join(",") : undefined });
      if (gen !== S.gen || S.destroyed) return null;
      for (const l of r.lines) { const rec = ingest(l); if (!text || rx || lineMatches(rec)) out.push(l.seq); }
      if (r.total_lines > S.total) setTotal(r.total_lines);
      onProgress(out.length);
      if (!r.truncated) break;
      from = r.next_seq;
    }
    return out;
  }
  function updateUI() {
    let t = "";
    if (S.err) t = `Invalid regular expression: ${S.err.replace(/^Invalid regular expression:\s*/, "")}`;
    else if (!S.q) t = "";
    else if (S.searching) t = "Searching…";
    else if (!S.matches.length) t = "No matches";
    else t = S.cur >= 0 ? `Match ${num(S.cur + 1)} of ${num(S.matches.length)}` : `${num(S.matches.length)} matches`;
    countEl.textContent = t;
    prevBtn.disabled = nextBtn.disabled = !S.matches.length;
    updateStatus();
  }
  function updateStatus() {
    const parts = [];
    parts.push(S.view ? `Showing ${num(S.view.seqs.length)} of ${num(S.total)} lines${S.only && S.q ? ` (matching lines with ${S.ctx} context lines)` : " (stream filter)"}.` : `${num(S.total)} lines.`);
    if (S.live) parts.push(S.follow ? "Following the live tail." : S.newBelow ? `${num(S.newBelow)} new lines below. Turn on “Follow tail” or press End to jump.` : "Live tail on, not following.");
    if (S.pending.length) parts.push(`Live tail paused while you ${S.holdSearch ? "search" : S.holdSel ? "select text" : "pause updates"}: ${num(S.pending.length)} lines waiting.`);
    statusEl.textContent = parts.join(" ");
  }
  function gotoMatch(k, doAnnounce = true) {
    if (!S.matches.length) return;
    k = ((k % S.matches.length) + S.matches.length) % S.matches.length;
    S.cur = k;
    const idx = viewIndexOf(S.matches[k]);
    if (idx >= 0) { if (S.follow) setFollow(false, false); scrollToIndex(idx); }
    S.ver++; render();
    if (S.wrap && idx >= 0) { scrollToIndex(idx); S.ver++; render(); scrollToIndex(idx); S.ver++; render(); }
    updateUI();
    if (doAnnounce) announce(`Match ${k + 1} of ${S.matches.length}, line ${S.matches[k] + 1}`);
  }
  prevBtn.addEventListener("click", () => gotoMatch(S.cur - 1));
  nextBtn.addEventListener("click", () => gotoMatch(S.cur + 1));
  q.addEventListener("input", () => { S.q = q.value; S.dirty = true; search(); });
  q.addEventListener("keydown", (e) => { if (e.key === "Enter") { e.preventDefault(); if (S.dirty) { search.cancel(); recompute(); } else if (S.matches.length) gotoMatch(S.cur + (e.shiftKey ? -1 : 1)); } });
  q.addEventListener("focus", () => hold("holdSearch", true));
  q.addEventListener("blur", () => hold("holdSearch", false));

  // ---- scrolling / rendering
  function topIndex() { const st = scroller.scrollTop; return hi ? hi.find(st) : Math.floor(st / S.rh); }
  function scrollToIndex(idx) {
    const vh = scroller.clientHeight;
    const y = hi ? hi.prefix(idx) : idx * S.rh;
    setTop(Math.max(0, y - vh / 2 + S.rh));
  }
  function setTop(y) { scroller.scrollTop = y; S.expectTop = scroller.scrollTop; }
  function scrollToBottom() { scroller.scrollTop = scroller.scrollHeight; S.expectTop = scroller.scrollTop; }
  function setFollow(v, userAction) {
    S.follow = v; followBtn.setAttribute("aria-pressed", String(v));
    if (v) { S.newBelow = 0; scrollToBottom(); S.ver++; render(); }
    updateStatus();
    if (userAction) announce(v ? "Following the tail" : "Stopped following the tail");
  }
  let raf = 0;
  const schedule = () => { if (!raf) raf = requestAnimationFrame(() => { raf = 0; render(); }); };
  let settle = 0;
  scroller.addEventListener("scroll", () => {
    const user = Math.abs(scroller.scrollTop - S.expectTop) > 1;
    if (user && S.live) {
      // Decide once the (possibly animated) user scroll has settled; tolerate lines that arrived during the animation.
      clearTimeout(settle);
      settle = setTimeout(() => {
        const atBottom = scroller.scrollHeight - scroller.scrollTop - scroller.clientHeight < S.rh * 6;
        if (S.follow && !atBottom) setFollow(false, false);
        else if (!S.follow && atBottom) setFollow(true, false);
      }, 120);
      if (S.follow && scroller.scrollHeight - scroller.scrollTop - scroller.clientHeight > S.rh * 6) setFollow(false, false);
    }
    S.expectTop = scroller.scrollTop;
    schedule();
  }, { passive: true });
  scroller.addEventListener("keydown", (e) => { if (e.key === "Escape") scroller.blur(); });

  function textFrag(text, re) {
    const f = document.createDocumentFragment();
    if (text.length > MAX_RENDER_CHARS) text = text.slice(0, MAX_RENDER_CHARS) + ` … [${num(text.length - MAX_RENDER_CHARS)} more characters not shown]`;
    if (!re) { f.append(text); return f; }
    re.lastIndex = 0; let last = 0, m, guard = 0;
    while ((m = re.exec(text)) && guard++ < 500) {
      if (m[0].length === 0) { re.lastIndex++; continue; }
      if (m.index > last) f.append(text.slice(last, m.index));
      f.append(h("mark", {}, m[0])); last = m.index + m[0].length;
    }
    if (last < text.length) f.append(text.slice(last));
    return f;
  }
  const fmtTs = (ts) => (ts || "").replace(/^\d{4}-\d\d-\d\dT/, "").replace("Z", "").replace(/(\.\d{3})\d+/, "$1"); // server times have up to microseconds: show milliseconds

  function buildRow(i) {
    const seq = seqAt(i), rec = S.cache.get(seq);
    const cls = ["log-row"];
    if (rec?.level === "warn") cls.push("lvl-warn"); else if (rec?.level === "error") cls.push("lvl-error");
    if (!rec) cls.push("placeholder");
    const isMatch = S.matchSet.has(seq), isCur = S.cur >= 0 && S.matches[S.cur] === seq;
    if (isMatch) cls.push("is-match"); if (isCur) cls.push("is-cur");
    if (S.view && i > 0 && S.view.seqs[i - 1] !== seq - 1) cls.push("gap");
    const lvl = rec && (rec.level === "warn" ? "WARN" : rec.level === "error" ? "ERROR" : rec.level === "debug" ? "debug" : "");
    const row = h("div", { class: cls.join(" "), "data-seq": String(seq) },
      h("span", { class: "mk", "aria-hidden": "true" }, isCur ? "▶" : isMatch ? "◆" : ""),
      h("span", { class: "ln" }, String(seq + 1)),
      h("span", { class: "ts" }, rec ? fmtTs(rec.ts) : ""),
      h("span", { class: "stream" }, rec ? rec.stream : ""),
      h("span", { class: "lvl" }, lvl || ""),
      h("span", { class: "txt" }, rec ? textFrag(rec.text, S.matcher) : `loading line ${seq + 1}…`));
    return row;
  }

  function render() {
    if (S.destroyed) return;
    const n = viewLen();
    S.rh = parseFloat(getComputedStyle(scroller).lineHeight) || 20;
    if (S.wrap && (!hi || hi.n !== n)) { if (!hi) hi = new Heights(n, S.rh); else hi.resize(n); }
    const vh = scroller.clientHeight;
    spacer.style.height = `${S.wrap && hi ? hi.total() : n * S.rh}px`;
    if (S.follow && S.live && n) { scroller.scrollTop = scroller.scrollHeight; S.expectTop = scroller.scrollTop; }
    const st = scroller.scrollTop;
    let first, last, top;
    if (!S.wrap || !hi) { first = Math.max(0, Math.floor(st / S.rh) - OVERSCAN); last = Math.min(n - 1, Math.ceil((st + vh) / S.rh) + OVERSCAN); top = first * S.rh; }
    else {
      first = Math.max(0, hi.find(st) - OVERSCAN); top = hi.prefix(first); last = first; let y = top;
      while (last < n - 1 && y < st + vh + OVERSCAN * S.rh) { y += hi.hs[last]; last++; }
    }
    const key = `${first}:${last}:${S.ver}:${S.wrap}:${n}`;
    if (key === S.lastKey) return;
    S.lastKey = key;
    ensure(first, last);
    const frag = document.createDocumentFragment();
    for (let i = first; i <= last; i++) frag.append(buildRow(i));
    rowsEl.replaceChildren(frag);
    rowsEl.style.transform = `translateY(${top}px)`;
    if (S.wrap && hi) { // measure and correct heights; keep what the user is looking at in place
      let delta = 0, changed = false; const topIdx = hi.find(st);
      const kids = rowsEl.children; let sum = 0;
      const preTop = hi.prefix(topIdx);
      for (let k = 0; k < kids.length; k++) {
        const i = first + k, hh = kids[k].offsetHeight; const before = hi.hs[i]; sum += hh;
        if (Math.abs(hh - before) > 0.5 && hi.set(i, hh)) { changed = true; if (i < topIdx) delta += hh - before; }
        else hi.meas[i] = 1;
      }
      const avg = kids.length ? sum / kids.length : 0;
      if (avg && Math.abs(avg - hi.d) > 2) { S.estH = avg; hi.setDefault(avg); changed = true; }
      delta = hi.prefix(topIdx) - preTop;
      if (changed) {
        spacer.style.height = `${hi.total()}px`;
        if (delta) { scroller.scrollTop = st + delta; S.expectTop = scroller.scrollTop; }
        rowsEl.style.transform = `translateY(${hi.prefix(first)}px)`;
      }
    }
    el.dataset.rendered = String(rowsEl.children.length);
    el.dataset.total = String(S.total);
  }
  new ResizeObserver(() => { if (S.wrap) resetHeights(); S.ver++; schedule(); }).observe(scroller);

  // ---- live tail
  function hold(kind, on) { S[kind] = on; if (!on && !S.holdSearch && !S.holdSel) flushPending(); updateStatus(); }
  const held = () => S.holdSearch || S.holdSel || live.paused;
  document.addEventListener("selectionchange", onSel);
  function onSel() { const sel = document.getSelection(); const inside = Boolean(sel && !sel.isCollapsed && sel.anchorNode && scroller.contains(sel.anchorNode)); if (inside !== S.holdSel) hold("holdSel", inside); }
  const offResume = live.on("resume", () => flushPending());
  const offStatus = live.on("status", () => updateStatus());

  function pushLine(l) { // from SSE or local append
    if (l.seq < S.total && S.cache.has(l.seq)) return;
    S.pending.push(l);
    if (!held()) flushPending(); else updateStatus();
  }
  function flushPending() {
    if (!S.pending.length || held()) return;
    const items = S.pending; S.pending = [];
    for (const l of items) {
      const rec = ingest(l);
      if (l.seq >= S.total) setTotal(l.seq + 1);
      if (S.matcher && S.streams[rec.stream] !== false && lineMatches(rec)) { S.matches.push(l.seq); S.matchSet.add(l.seq); }
      if (S.view) {
        if (S.q && S.only) { if (S.matchSet.has(l.seq)) S.view = { seqs: withContext(S.matches) }; }
        else if (S.streams[rec.stream] !== false) S.view.seqs.push(l.seq);
      }
    }
    if (S.view) { resetHeights(); }
    if (!S.follow) S.newBelow += items.length;
    S.ver++; render(); updateUI();
  }
  function openStream() {
    if (S.local || !S.live || typeof EventSource === "undefined") return;
    S.es = new EventSource(`${API}/jobs/${encodeURIComponent(opts.jobId)}/log/stream${qs({ from: S.total })}`);
    S.es.addEventListener("line", (ev) => { try { pushLine(JSON.parse(ev.data)); } catch { /* ignore bad frame */ } });
    S.es.addEventListener("end", () => { S.es.close(); S.es = null; S.live = false; S.follow = false; followBtn.setAttribute("aria-pressed", "false"); flushPending(); updateStatus(); });
  }

  // ---- copy / download
  const fmtLine = (r) => `${r.ts} ${r.stream.padEnd(6)} ${r.text}`;
  copyBtn.addEventListener("click", async () => {
    const n = viewLen(); const a = Math.max(0, topIndex()), b = Math.min(n - 1, a + Math.ceil(scroller.clientHeight / S.rh));
    const out = []; for (let i = a; i <= b && out.length < COPY_MAX; i++) { const r = S.cache.get(seqAt(i)); if (r) out.push(fmtLine(r)); }
    try { await navigator.clipboard.writeText(out.join("\n")); statusEl.textContent = `Copied ${num(out.length)} visible lines to the clipboard.`; announce(`Copied ${out.length} lines`); }
    catch { statusEl.textContent = "Copy was blocked by the browser. Select the text and use your copy shortcut."; }
  });
  dlBtn.addEventListener("click", async () => {
    const parts = []; let count = 0;
    try {
      if (S.local) { for (let s = 0; s < S.total; s++) { const r = S.cache.get(s); if (r) { parts.push(fmtLine(r) + "\n"); count++; } } }
      else {
        let from = 0;
        for (;;) {
          statusEl.textContent = `Preparing download… ${num(count)} of ${num(S.total)} lines`;
          const streams = allStreams() ? undefined : activeStreams().join(",");
          const r = await getJSON(`/jobs/${encodeURIComponent(opts.jobId)}/log`, { from, limit: PAGE, stream: streams, q: S.only && S.q ? S.q : undefined, regex: S.only && S.rx ? 1 : undefined, case: S.only && S.cs ? 1 : undefined });
          for (const l of r.lines) { parts.push(fmtLine({ ts: l.ts, stream: l.stream, text: cleanLogText(l.text) }) + "\n"); count++; }
          if (!r.truncated) break; from = r.next_seq;
        }
      }
    } catch (e) { statusEl.textContent = `Download failed: ${e.message}`; return; }
    const blob = new Blob(parts, { type: "text/plain;charset=utf-8" });
    const a = h("a", { href: URL.createObjectURL(blob), download: `${opts.jobId || "preview"}.log` });
    document.body.append(a); a.click(); a.remove(); setTimeout(() => URL.revokeObjectURL(a.href), 5000);
    statusEl.textContent = `Downloaded ${num(count)} lines.`; announce(`Downloaded ${count} lines`);
  });

  // ---- public API
  async function init() {
    S.rh = parseFloat(getComputedStyle(scroller).lineHeight) || 20;
    resetHeights();
    if (S.local) { statusEl.textContent = "No output yet."; render(); return; }
    try {
      const t0 = performance.now();
      const r = await fetchRange(0, CHUNK);
      setTotal(r.total_lines ?? r.lines.length);
      S.ver++; render();
      el.dataset.firstPaintMs = (performance.now() - t0).toFixed(1);
      updateUI();
      if (S.follow && S.live) scrollToBottom();
      if (S.total <= SMALL) loadAllSmall(); else statusEl.textContent = `${num(S.total)} lines. Loading on demand; searching uses the server.`;
      openStream();
    } catch (e) { statusEl.textContent = `Could not load the log: ${e.message}`; }
  }
  init();

  return {
    el,
    append(lines) { for (const l of lines) { if (l.seq == null) l.seq = S.total + S.pending.length; pushLine(l); } },
    focusSearch() { q.focus(); q.select(); },
    next: () => gotoMatch(S.cur + 1), prev: () => gotoMatch(S.cur - 1),
    hasMatches: () => S.matches.length > 0,
    stats: () => ({ total: S.total, rendered: rowsEl.children.length, matches: S.matches.length, cached: S.cache.size }),
    destroy() { S.destroyed = true; S.gen++; S.es?.close(); document.removeEventListener("selectionchange", onSel); offResume(); offStatus(); },
  };
}
