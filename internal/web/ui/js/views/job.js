import { h, clear } from "../dom.js";
import { getJSON } from "../api.js";
import { live } from "../live.js";
import { jobBadge } from "../glyphs.js";
import { href } from "../router.js";
import { timeEl } from "../timeel.js";
import { bytes, duration, num } from "../format.js";
import { progress } from "../capbar.js";
import { createLogViewer } from "../logviewer.js";
import { mountPreview } from "../previewpanel.js";
import { announce } from "../announce.js";

const METRIC_LABEL = { gpu_seconds: ["GPU time", duration], dispatches: ["GPU dispatches", num], bytes_uploaded: ["Uploaded to GPU", bytes], bytes_downloaded: ["Read back from GPU", bytes], peak_memory_bytes: ["Peak memory", bytes] };

// attempts[].worker is the worker NAME (string) with worker_id beside it (WEB.md); an {id,name} object is accepted too.
const attemptWorker = (a) => {
  const name = typeof a.worker === "string" ? a.worker : a.worker?.name;
  const id = a.worker_id ?? a.worker?.id;
  return name ? (id ? h("a", { href: href.worker(id) }, name) : name) : "n/a";
};
export function mountJob(main, setup, id) {
  setup({ title: "Job", skips: [["log", "Skip to log"], ["preview", "Skip to preview"]] });
  const cleanups = [];
  const crumbs = h("p", { class: "crumbs" }, h("a", { href: "#/" }, "Dashboard"), " / ", h("a", { href: "#/jobs" }, "Queue"), " / Job");
  const h1 = h("h1", { tabindex: "-1", id: "page-title" }, "Job");
  const head = h("div", { class: "job-head" });
  const summary = h("div", { class: "grid-2" });
  const metrics = h("div", {}), attempts = h("div", {}), events = h("div", {});
  const logSec = h("section", { id: "log", "aria-labelledby": "log-h" }, h("h2", { id: "log-h", tabindex: "-1" }, "Log"));
  const prevSec = h("div", {});
  main.append(crumbs, head, summary, metrics, attempts, events, logSec, prevSec);
  head.append(h1);
  let d = null, viewer = null, previewCleanup = null;

  const kv = (rows) => h("dl", { class: "kv" }, rows.flatMap(([k, v]) => (v === undefined ? [] : [h("dt", {}, k), h("dd", {}, v)])));

  function paintTop() {
    const j = d.job;
    setup({ title: `Job ${j.name}`, skips: [["log", "Skip to log"], ["preview", "Skip to preview"]] });
    h1.textContent = j.name;
    clear(head); head.append(h1, jobBadge(j.status)); if (j.phase && j.phase !== "done" && j.phase !== j.status) head.append(h("span", { class: "phase-note" }, `phase: ${j.phase}`));
    head.setAttribute("data-status", j.status);
    clear(summary).append(
      h("div", { class: "panel" }, h("h2", {}, "Summary"), kv([
        ["Job id", h("span", { class: "mono" }, j.id)], ["Package", j.package], ["Type", j.type.toUpperCase()],
        ["Worker", j.worker ? h("a", { href: href.worker(j.worker.id) }, j.worker.name) : "not assigned"],
        ["Attempt", String(j.attempt)], ["Priority", String(j.priority)],
        ["Queue position", j.queue_position != null ? `#${j.queue_position}` : undefined],
        ["Queue reason", j.queue_reason || undefined],
        ["Progress", j.status === "running" || j.status === "paused" ? progress(j.progress, j.eta?.remaining_s != null ? duration(j.eta.remaining_s) + " left" : null) : undefined],
        ["Submitted", timeEl(j.submitted_at)], ["Started", timeEl(j.started_at)], ["Ended", timeEl(j.ended_at)],
        ["Queue wait", duration(j.queue_wait_s)], ["Duration", duration(j.duration_s)],
        ["Exit code", j.exit_code != null ? String(j.exit_code) : "n/a"], ["Reason", j.reason || "n/a"],
        ["Slots", `${j.cpu_slots} cpu${j.gpu ? " + GPU" : ""}`], ["Input", bytes(j.input_bytes)], ["Output", j.output_bytes == null ? "n/a" : bytes(j.output_bytes)],
        ["Checkpoints", String(j.checkpoints)], ["Migrations", String(j.migrations)],
      ]), j.error ? h("div", { class: "err-box", role: "note" }, h("strong", {}, "Error: "), j.error) : null),
      h("div", { class: "panel" }, h("h2", {}, "Spec"), kv([
        ["Arguments", d.spec?.args?.length ? h("code", {}, d.spec.args.join(" ")) : "none"],
        ["Parameters", h("code", {}, JSON.stringify(d.spec?.params ?? {}))],
        ["Limits", h("code", {}, JSON.stringify(d.spec?.limits ?? {}))],
        ["Requirements", h("code", {}, JSON.stringify(d.spec?.requirements ?? {}))],
      ]), h("h3", {}, "Inputs"), d.spec?.inputs?.length ? h("ul", {}, d.spec.inputs.map((i) => h("li", {}, h("code", {}, i.path), ` ${bytes(i.size)} (${i.source})`))) : h("p", {}, "No inputs.")));
    clear(metrics).append(h("h2", {}, "Metrics"), kv(Object.entries(d.metrics || {}).map(([k, v]) => { const m = METRIC_LABEL[k]; return [m ? m[0] : k.replaceAll("_", " "), m && typeof v === "number" ? m[1](v) : v == null ? "n/a" : typeof v === "object" ? JSON.stringify(v) : String(v)]; })));
    clear(attempts).append(h("h2", {}, "Attempts"));
    if (!d.attempts?.length) attempts.append(h("p", {}, "No attempts yet."));
    else attempts.append(h("div", { class: "table-wrap", tabindex: "0", role: "region", "aria-label": "Attempts (scrollable table)" }, h("table", {},
      h("caption", {}, "Attempts of this job"),
      h("thead", {}, h("tr", {}, ["Attempt", "Worker", "Started", "Ended", "Resumed from checkpoint", "Exit code", "Reason"].map((c) => h("th", { scope: "col" }, c)))),
      h("tbody", {}, d.attempts.map((a) => h("tr", {}, h("th", { scope: "row" }, String(a.attempt)), h("td", {}, attemptWorker(a)),
        h("td", {}, timeEl(a.started_at)), h("td", {}, timeEl(a.ended_at)), h("td", {}, a.resumed_from_checkpoint != null && a.resumed_from_checkpoint !== false ? (a.resumed_from_checkpoint === true ? "yes" : `yes (checkpoint ${a.resumed_from_checkpoint})`) : "no"), h("td", {}, a.exit_code != null ? String(a.exit_code) : "n/a"), h("td", {}, a.reason || "n/a")))))));
    clear(events).append(h("h2", {}, "Events"));
    if (!d.events?.length) events.append(h("p", {}, "No events."));
    else events.append(h("div", { class: "table-wrap", tabindex: "0", role: "region", "aria-label": "Events (scrollable table)" }, h("table", {},
      h("caption", {}, "Job event stream"), h("thead", {}, h("tr", {}, ["Time", "Type", "Event"].map((c) => h("th", { scope: "col" }, c)))),
      h("tbody", {}, d.events.map((e) => h("tr", {}, h("td", { class: "nowrap" }, timeEl(e.ts)), h("td", {}, e.type), h("td", {}, e.text)))))));
  }

  async function load(first) {
    try {
      d = await getJSON(`/jobs/${encodeURIComponent(id)}`);
      paintTop();
      if (first) {
        const running = d.job.status === "running";
        viewer = createLogViewer({ jobId: id, label: "Job log", live: running, follow: running });
        logSec.append(viewer.el);
        previewCleanup = mountPreview(prevSec, d.job, d.preview);
      }
    } catch (e) { clear(main).append(h("p", { class: "crumbs" }, h("a", { href: "#/" }, "Dashboard")), h("h1", { tabindex: "-1", id: "page-title" }, "Job not found"), h("div", { class: "error-note", role: "alert" }, e.message)); }
  }
  load(true);
  cleanups.push(live.on("job", (e) => {
    const r = e.detail; if (!d || r.id !== id) return;
    const changed = r.status !== d.job.status;
    d.job = { ...d.job, ...r };
    if (changed) { announce(`Job ${r.name} is now ${r.status.toUpperCase()}`); load(false); } else if (!summary.contains(document.activeElement)) paintTop();
  }));
  cleanups.push(live.on("resume", () => load(false)));
  return () => { cleanups.forEach((f) => f()); viewer?.destroy(); previewCleanup?.(); };
}
