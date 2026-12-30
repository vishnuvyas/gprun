// Preview panel UI. The engine (stream C) lives in ../preview/player.js and is loaded dynamically so this UI works
// whether or not it is installed. Interface: new PreviewPlayer({jobId, apiBase, onStatus, onProgress, onLog, onOutputs}).
import { h } from "./dom.js";
import { API } from "./api.js";
import { createLogViewer } from "./logviewer.js";
import { clock, bytes } from "./format.js";
import { announce } from "./announce.js";

const LABEL = { idle: "IDLE", loading: "LOADING", running: "RUNNING", stopping: "STOPPING", stopped: "STOPPED", finished: "FINISHED", failed: "FAILED" };

export function mountPreview(container, job, previewInfo) {
  const sec = h("section", { class: "preview", "aria-labelledby": "preview-h", id: "preview" }, h("h2", { id: "preview-h", tabindex: "-1" }, "Preview in your browser"));
  container.append(sec);
  sec.append(h("div", { class: "notice", role: "note" }, h("strong", { class: "tag" }, "NOTICE"), h("strong", {}, "This runs on YOUR machine."), " The job's package is downloaded and executed in this browser tab using WebGPU. Nothing is uploaded and the real job on the server is not affected."));
  const body = h("div", {});
  sec.append(body);
  if (previewInfo && previewInfo.available === false) {
    body.append(h("p", { class: "empty-note" }, `Preview is not available for this job: ${previewInfo.reason || "no reason given"}.`));
    return () => {};
  }
  let player = null, destroyed = false, timer = null, started = 0, state = "idle", viewer = null;
  const stateEl = h("span", { class: "preview-state", id: "preview-state" }, LABEL.idle);
  const textEl = h("span", { id: "preview-text" }, "Ready.");
  const elapsed = h("span", { id: "preview-elapsed" }, "00:00");
  const prog = h("span", { id: "preview-progress" }, "progress: not started");
  const playBtn = h("button", { type: "button", class: "primary big", id: "preview-play" }, "Play");
  const stopBtn = h("button", { type: "button", class: "big", id: "preview-stop" }, "Stop");
  const why = h("p", { id: "preview-why", class: "empty-note", hidden: true });
  const outs = h("div", { class: "outputs", id: "preview-outputs" }, h("h3", {}, "Outputs"), h("p", {}, "No outputs yet."));
  const logBox = h("div", { id: "preview-log" });
  body.append(why,
    h("div", { class: "preview-controls" }, playBtn, stopBtn),
    h("p", { "aria-live": "off" }, "State: ", stateEl, ". ", textEl),
    h("p", {}, "Elapsed ", elapsed, " · ", prog),
    h("h3", {}, "Preview log"), logBox, outs);
  playBtn.disabled = stopBtn.disabled = true;

  function setState(s, text) {
    const prev = state; state = s;
    stateEl.textContent = LABEL[s] || s.toUpperCase();
    if (text) textEl.textContent = text;
    const active = s === "loading" || s === "running";
    const hadFocus = document.activeElement;
    playBtn.disabled = active || s === "stopping" || !canPlay;
    stopBtn.disabled = !active;
    playBtn.setAttribute("aria-label", "Play preview");
    if (hadFocus === playBtn && playBtn.disabled && !stopBtn.disabled) stopBtn.focus();
    else if (hadFocus === stopBtn && stopBtn.disabled && !playBtn.disabled) playBtn.focus();
    else if ((hadFocus === stopBtn || hadFocus === playBtn) && playBtn.disabled && stopBtn.disabled) { stateEl.setAttribute("tabindex", "-1"); stateEl.focus(); }
    if (s === "running" && prev !== "running") { started = started || Date.now(); clearInterval(timer); timer = setInterval(tick, 500); }
    if (["stopped", "finished", "failed"].includes(s)) {
      clearInterval(timer); tick();
      const a = document.activeElement;
      if (!playBtn.disabled && (a === stateEl || a === document.body || a === stopBtn)) playBtn.focus();
    }
    if (s !== prev) announce(`Preview ${LABEL[s] || s}${text ? ": " + text : ""}`);
  }
  const tick = () => { if (started) elapsed.textContent = clock((Date.now() - started) / 1000); };
  let canPlay = false;

  (async () => {
    let mod;
    try { mod = await import("../preview/player.js"); }
    catch { why.hidden = false; why.textContent = "The preview runtime is not installed in this build of the dashboard, so the preview cannot run. The job itself is unaffected."; textEl.textContent = "Preview runtime not installed."; return; }
    if (destroyed) return;
    const { PreviewPlayer } = mod;
    try {
      player = new PreviewPlayer({
        jobId: job.id, apiBase: API,
        onStatus: (s, t) => setState(s, t),
        onProgress: (f) => { prog.textContent = f == null ? "progress: unknown (no heartbeat yet)" : `progress: ${Math.round(f * 100)} %`; },
        onLog: (line) => { viewer ||= makeViewer(); viewer.append([line]); },
        onOutputs: (list) => renderOutputs(list),
      });
    } catch (e) { why.hidden = false; why.textContent = `The preview runtime failed to start: ${e.message}`; return; }
    const cap = player.capabilities();
    canPlay = Boolean(cap && cap.ok);
    if (!canPlay) { why.hidden = false; why.textContent = `Preview is not supported in this browser: ${cap?.reason || "unknown reason"}.`; textEl.textContent = "Unsupported."; }
    setState("idle", canPlay ? "Press Play to run it here." : textEl.textContent);
  })();

  function makeViewer() { const v = createLogViewer({ label: "Preview log", live: true, follow: true }); logBox.replaceChildren(v.el); return v; }
  function renderOutputs(list) {
    outs.replaceChildren(h("h3", {}, "Outputs"));
    if (!list || !list.length) { outs.append(h("p", {}, "No outputs.")); return; }
    outs.append(h("ul", {}, list.map((o) => h("li", {}, h("a", { href: o.downloadUrl, download: o.path.split("/").pop() }, `Download ${o.path}`), ` (${bytes(o.size)})`))));
  }
  playBtn.addEventListener("click", async () => {
    started = 0; elapsed.textContent = "00:00"; prog.textContent = "progress: starting";
    viewer?.destroy(); viewer = null; logBox.replaceChildren(); outs.replaceChildren(h("h3", {}, "Outputs"), h("p", {}, "No outputs yet."));
    try { await player.play(); } catch (e) { setState("failed", e.message); }
  });
  stopBtn.addEventListener("click", async () => { try { await player.stop(); } catch (e) { setState("failed", e.message); } });
  return () => { destroyed = true; clearInterval(timer); viewer?.destroy(); try { player?.destroy(); } catch { /* ignore */ } };
}
