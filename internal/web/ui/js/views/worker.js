import { h, clear } from "../dom.js";
import { getJSON } from "../api.js";
import { live } from "../live.js";
import { workerBody } from "../workercard.js";
import { createJobsTable } from "../table.js";
import { timeEl } from "../timeel.js";
import { announce } from "../announce.js";

export function mountWorker(main, setup, id) {
  setup({ title: "Worker", skips: [["history", "Skip to job history"]] });
  const unsub = [];
  const h1 = h("h1", { tabindex: "-1", id: "page-title" }, "Worker");
  const crumbs = h("p", { class: "crumbs" }, h("a", { href: "#/" }, "Dashboard"), " / Worker");
  const box = h("div", { class: "panel" }, "Loading worker…");
  const events = h("div", {});
  const hist = h("section", { id: "history", "aria-labelledby": "history-h" }, h("h2", { id: "history-h", tabindex: "-1" }, "Job history"));
  main.append(crumbs, h1, box, events, hist);
  let w = null;

  function paint() {
    if (!w) return;
    setup({ title: `Worker ${w.name}`, skips: [["history", "Skip to job history"]] });
    h1.textContent = w.name;
    clear(box).append(...workerBody(w));
    clear(events);
    if (w.recent_events?.length) {
      events.append(h("h2", {}, "Recent worker events"), h("ul", {}, w.recent_events.map((e) => h("li", {}, timeEl(e.ts), " ", e.text))));
    }
  }
  async function load() {
    try { w = await getJSON(`/workers/${encodeURIComponent(id)}`); paint(); }
    catch (e) { clear(box).append(h("div", { class: "error-note", role: "alert" }, e.message)); }
  }
  load();
  const tbl = createJobsTable({
    root: hist, path: `/workers/${encodeURIComponent(id)}/jobs`, caption: "Jobs run by this worker, newest first", defaultSize: 25, idBase: "worker-jobs", noun: "jobs",
    columns: ["started", "name", "status", "type", "duration", "wait", "exit", "input", "output", "slots"],
  });
  unsub.push(() => tbl.destroy());
  unsub.push(live.on("worker", (e) => {
    if (e.detail.id !== id) return;
    const o = w; w = { ...w, ...e.detail, recent_events: w?.recent_events };
    if (!box.contains(document.activeElement)) paint();
    if (o && (o.state !== w.state || o.health?.status !== w.health?.status)) announce(`This worker is now ${w.state.toUpperCase()}, health ${(w.health?.status || "unknown").toUpperCase()}`);
  }));
  unsub.push(live.on("resume", load));
  return () => unsub.forEach((f) => f());
}
