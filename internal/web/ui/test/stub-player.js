// STUB preview engine for UI tests only (not part of the shipped bundle). Mimics the interface stream C ships in
// ui/preview/player.js. Behaviour is selected with the page query string: ?stub=ok (default) | unsupported | fail.
const mode = new URLSearchParams(location.search).get("stub") || "ok";

export class PreviewPlayer {
  constructor(o) { this.o = o; this.state = "idle"; this.timer = null; this.seq = 0; }
  capabilities() { return mode === "unsupported" ? { ok: false, reason: "WebGPU is not available (navigator.gpu is undefined) and SharedArrayBuffer is not enabled" } : { ok: true, reason: null }; }
  set(s, t) { this.state = s; this.o.onStatus(s, t); }
  log(stream, level, text) { this.o.onLog({ seq: this.seq++, ts: new Date().toISOString(), stream, level, text }); }
  async play() {
    this.set("loading", "Fetching package and inputs");
    this.o.onProgress(null);
    await new Promise((r) => setTimeout(r, 400));
    if (this.state !== "loading") return;
    this.set("running", "Guest is running");
    let step = 0; const total = 40;
    this.log("event", "info", "preview started (stub engine)");
    this.timer = setInterval(() => {
      step++; this.o.onProgress(step / total);
      this.log(step % 7 === 0 ? "stderr" : "stdout", step % 7 === 0 ? "warn" : "info", `heartbeat step=${step} total=${total} <img src=x onerror=alert(1)>`);
      if (mode === "fail" && step === 12) { clearInterval(this.timer); this.log("stderr", "error", "gpu error: device lost"); this.set("failed", "GPU device lost"); }
      else if (step >= total) { clearInterval(this.timer); this.set("finished", "Guest exited 0"); this.o.onOutputs([{ path: "/out/result.bin", size: 1048576, downloadUrl: "data:application/octet-stream;base64,AAEC" }, { path: "/out/summary.json", size: 312, downloadUrl: "data:application/json;base64,e30=" }]); }
    }, 250);
  }
  async stop() {
    if (!["loading", "running"].includes(this.state)) return;
    this.set("stopping", "Stopping");
    clearInterval(this.timer);
    await new Promise((r) => setTimeout(r, 300));
    this.log("event", "info", "stopped by user");
    this.set("stopped", "Stopped by you");
  }
  destroy() { clearInterval(this.timer); }
}
