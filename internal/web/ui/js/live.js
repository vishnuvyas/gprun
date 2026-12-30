// Live updates: SSE (/api/v1/stream) with polling fallback, a manual pause, and an automatic pause while the user
// interacts with a table row or the log. Emits: summary, worker, job (objects), poll (periodic tick for table
// views to refetch), resume, status (text for the header). While paused NOTHING is dispatched; on resume views refetch.
import { API, getJSON } from "./api.js";

class Live extends EventTarget {
  constructor() {
    super();
    this.manual = false;
    this.autoReasons = new Set();
    this.es = null;
    this.mode = "connecting"; // connecting | sse | polling | down
    this.errors = 0;
    this.pollTimer = null;
    this.started = false;
    this.pollMs = 5000;
  }
  get paused() { return this.manual || this.autoReasons.size > 0; }
  on(type, fn) { this.addEventListener(type, fn); return () => this.removeEventListener(type, fn); }
  emit(type, detail) { this.dispatchEvent(new CustomEvent(type, { detail })); }

  statusText() {
    const mode = { sse: "connected", polling: "polling every 5 s", connecting: "connecting", down: "disconnected, retrying" }[this.mode];
    if (this.manual) return "Live updates PAUSED by you";
    if (this.autoReasons.size) return `Live updates PAUSED while you ${[...this.autoReasons][0]}`;
    return `Live updates ON, ${mode}`;
  }
  publishStatus() { this.emit("status", { paused: this.paused, manual: this.manual, auto: this.autoReasons.size > 0, text: this.statusText() }); }

  setManual(v) { const was = this.paused; this.manual = v; this.afterPauseChange(was); }
  toggleManual() { if (this.paused) { this.manual = false; const was = true; this.autoReasons.clear(); this.afterPauseChange(was); } else this.setManual(true); }
  setAuto(reason, on) {
    const was = this.paused;
    if (on) this.autoReasons.add(reason); else this.autoReasons.delete(reason);
    this.afterPauseChange(was);
  }
  afterPauseChange(was) {
    this.publishStatus();
    if (was && !this.paused) this.emit("resume");
  }

  start() {
    if (this.started) return;
    this.started = true;
    this.connect();
    this.pollTimer = setInterval(() => { if (!this.paused && this.mode !== "sse") this.pollOnce(); else if (!this.paused) this.emit("poll"); }, this.pollMs);
  }

  connect() {
    if (typeof EventSource === "undefined") { this.setMode("polling"); return; }
    try { this.es = new EventSource(`${API}/stream`); } catch { this.setMode("polling"); return; }
    this.es.onopen = () => { this.errors = 0; this.setMode("sse"); };
    this.es.onerror = () => {
      this.errors++;
      if (this.errors >= 3) { // give up on SSE; poll instead, and keep trying SSE every 60 s
        try { this.es.close(); } catch { /* ignore */ }
        this.es = null;
        this.setMode("polling");
        setTimeout(() => { if (this.mode === "polling") { this.errors = 0; this.connect(); } }, 60000);
      } else this.setMode("down");
    };
    for (const type of ["summary", "worker", "job"]) {
      this.es.addEventListener(type, (ev) => {
        if (this.paused) return;
        let data; try { data = JSON.parse(ev.data); } catch { return; }
        this.emit(type, data);
      });
    }
  }

  setMode(m) { if (this.mode !== m) { this.mode = m; this.publishStatus(); } }

  async pollOnce() {
    try {
      const [summary, workers] = await Promise.all([getJSON("/summary", null, { noRedirect: true }), getJSON("/workers", null, { noRedirect: true })]);
      if (this.paused) return;
      this.emit("summary", summary);
      for (const w of workers.items || []) this.emit("worker", w);
      this.emit("poll");
      this.setMode("polling");
    } catch { this.setMode("down"); }
  }
}

export const live = new Live();
