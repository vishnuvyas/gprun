import { h, clear, uid } from "../dom.js";
import { getJSON } from "../api.js";
import { live } from "../live.js";
import { glyph, JOB_STATUS } from "../glyphs.js";
import { num, duration, plural } from "../format.js";
import { workerCard } from "../workercard.js";
import { createJobsTable } from "../table.js";
import { announce } from "../announce.js";
import { timeEl } from "../timeel.js";
import { parseHash, replaceQuery } from "../router.js";
import { healthBadge } from "../glyphs.js";

const TILES = ["queued", "running", "paused", "succeeded", "failed", "canceled"];
const HEALTH_ORDER = { critical: 0, warn: 1, unknown: 2, ok: 3 };
const STATE_ORDER = { online: 0, draining: 1, offline: 2 };

export function mountDashboard(main, setup) {
  setup({ title: "Dashboard", skips: [["workers", "Skip to workers"], ["queue", "Skip to queue"]] });
  const unsub = [];
  const h1 = h("h1", { tabindex: "-1", id: "page-title" }, "Dashboard");
  const strip = h("ul", { class: "summary-strip", "aria-label": "Job counts" });
  const meta = h("p", { class: "meta-line" });
  main.append(h1, strip, meta);
  let summary = null, workers = new Map();

  // ---- workers section
  const wid = "workers";
  const { params } = parseHash();
  let wsort = params.get("wsort") || "name", wfilter = params.get("wq") || "", wstate = params.get("wstate") || "";
  const q = h("input", { type: "search", id: "w-q", value: wfilter, autocomplete: "off", "data-search": "1" });
  const sortSel = h("select", { id: "w-sort" }, [["name", "Name"], ["state", "State (online first)"], ["health", "Health (worst first)"], ["load", "CPU use (highest first)"]].map(([v, l]) => h("option", { value: v }, l)));
  sortSel.value = wsort;
  const stateSel = h("select", { id: "w-state" }, [["", "All states"], ["online", "ONLINE"], ["offline", "OFFLINE"], ["draining", "DRAINING"]].map(([v, l]) => h("option", { value: v }, l)));
  stateSel.value = wstate;
  const list = h("ul", { class: "cards", "aria-label": "Workers" });
  const wStatus = h("p", { class: "table-status" });
  const wsec = h("section", { "aria-labelledby": "workers-h" },
    h("h2", { id: "workers-h", tabindex: "-1" }, "Workers"),
    h("details", { class: "filters", open: Boolean(wfilter || wstate || wsort !== "name") }, h("summary", {}, "Filter and sort workers"),
      h("div", { class: "toolbar" },
        h("div", { class: "field" }, h("label", { for: "w-q" }, "Filter by name"), q),
        h("div", { class: "field" }, h("label", { for: "w-state" }, "State"), stateSel),
        h("div", { class: "field" }, h("label", { for: "w-sort" }, "Sort by"), sortSel))),
    wStatus, list);
  wsec.id = wid;
  main.append(wsec);

  function renderStrip() {
    if (!summary) return;
    clear(strip);
    for (const k of TILES) {
      const d = JOB_STATUS[k];
      strip.append(h("li", { class: "tile", "data-status": k }, h("span", { class: "tile-label" }, glyph(d.glyph), d.label), h("span", { class: "tile-num" }, num(summary.counts[k]))));
    }
    const w = summary.workers;
    strip.append(h("li", { class: "tile" }, h("span", { class: "tile-label" }, "WORKERS"), h("span", { class: "tile-num" }, `${num(w.online)} / ${num(w.total)}`), h("span", { class: "sub" }, `online of total; ${w.offline} offline, ${w.draining} draining`)));
    meta.textContent = `Server ${summary.server.version}, store ${summary.server.store}, up ${duration(summary.server.uptime_s)}. Data as of `;
    meta.append(timeEl(summary.now), ".");
  }
  function visibleWorkers() {
    let ws = [...workers.values()];
    if (wfilter) ws = ws.filter((w) => w.name.toLowerCase().includes(wfilter.toLowerCase()));
    if (wstate) ws = ws.filter((w) => w.state === wstate);
    const cpu = (w) => (w.slots?.cpu_total ? w.slots.cpu_used / w.slots.cpu_total : 0);
    const cmp = { name: (a, b) => a.name.localeCompare(b.name), state: (a, b) => STATE_ORDER[a.state] - STATE_ORDER[b.state] || a.name.localeCompare(b.name),
      health: (a, b) => HEALTH_ORDER[a.health?.status || "unknown"] - HEALTH_ORDER[b.health?.status || "unknown"] || a.name.localeCompare(b.name), load: (a, b) => cpu(b) - cpu(a) }[wsort];
    return ws.sort(cmp);
  }
  function renderWorkers() {
    const ws = visibleWorkers();
    const active = document.activeElement;
    if (list.contains(active)) return; // never rebuild under the user's focus
    clear(list);
    for (const w of ws) list.append(workerCard(w));
    wStatus.textContent = ws.length ? `Showing ${plural(ws.length, "worker")} of ${workers.size}.` : workers.size === 0 ? "No workers have connected to this server yet. Start one with: gpurun client --server HOST:PORT --token-file FILE" : "No workers match these filters.";
  }
  const syncWState = () => { const p = parseHash().params; for (const [k, v, d] of [["wsort", wsort, "name"], ["wq", wfilter, ""], ["wstate", wstate, ""]]) { if (v === d) p.delete(k); else p.set(k, v); } replaceQuery(p); };
  q.addEventListener("input", () => { wfilter = q.value.trim(); syncWState(); renderWorkers(); });
  sortSel.addEventListener("change", () => { wsort = sortSel.value; syncWState(); renderWorkers(); announce(`Workers sorted by ${sortSel.selectedOptions[0].text}`); });
  stateSel.addEventListener("change", () => { wstate = stateSel.value; syncWState(); renderWorkers(); });

  // ---- queue section
  const qsec = h("section", { "aria-labelledby": "queue-h", id: "queue" }, h("h2", { id: "queue-h", tabindex: "-1" }, "Queue and running jobs"));
  main.append(qsec);
  const tbl = createJobsTable({
    root: qsec, path: "/jobs", caption: "Running jobs first, then the queue in scheduling order", prefix: "q_", defaultSize: 10, idBase: "dash-queue", showReason: true,
    columns: ["position", "name", "status", "progress", "worker", "waiteta", "priority", "slots", "submitted"],
  });
  unsub.push(() => tbl.destroy());

  async function refresh() {
    try {
      const [s, w] = await Promise.all([getJSON("/summary"), getJSON("/workers")]);
      summary = s; workers = new Map(w.items.map((x) => [x.id, x]));
      renderStrip(); renderWorkers();
    } catch (e) {
      clear(strip); strip.append(h("li", {}, h("div", { class: "error-note", role: "alert" }, e.message)));
    }
  }
  refresh();
  unsub.push(live.on("summary", (e) => { summary = e.detail; renderStrip(); }));
  unsub.push(live.on("worker", (e) => {
    const w = e.detail, old = workers.get(w.id);
    workers.set(w.id, w);
    if (old && (old.state !== w.state || old.health?.status !== w.health?.status)) announce(`Worker ${w.name}: ${w.state.toUpperCase()}, health ${(w.health?.status || "unknown").toUpperCase()}`);
    renderWorkers();
  }));
  unsub.push(live.on("resume", refresh));
  return () => unsub.forEach((f) => f());
}
