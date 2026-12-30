// Worker card (dashboard) and shared worker header pieces.
import { h } from "./dom.js";
import { href } from "./router.js";
import { stateBadge, healthBadge } from "./glyphs.js";
import { capbar, progress } from "./capbar.js";
import { bytes, duration, num } from "./format.js";
import { timeEl } from "./timeel.js";

export function workerBody(w, { link = true, headingLevel = 3 } = {}) {
  const s = w.slots || {}, hl = w.health || {};
  const gpuNames = (w.caps?.gpus || []).map((g) => `${g.name} (${g.type})`);
  const frag = [];
  frag.push(h("div", { class: "badges" }, stateBadge(w.state), healthBadge(hl.status || "unknown")));
  if (hl.reasons && hl.reasons.length) frag.push(h("ul", { class: "reasons", "aria-label": "Health reasons" }, hl.reasons.map((r) => h("li", {}, r))));
  frag.push(capbar({ label: "CPU", used: s.cpu_used ?? 0, total: s.cpu_total ?? 0, unit: "cores" }));
  frag.push(capbar({ label: "GPU", used: s.gpu_used ?? 0, total: s.gpu_total ?? 0, unit: "GPUs", text: s.gpu_total ? undefined : "no GPU" }));
  if (hl.mem_total_bytes) frag.push(capbar({ label: "Memory", used: hl.mem_used_bytes, total: hl.mem_total_bytes, text: `${bytes(hl.mem_used_bytes)} / ${bytes(hl.mem_total_bytes)}, ${Math.round((hl.mem_used_bytes / hl.mem_total_bytes) * 100)} %` }));
  if (hl.disk_total_bytes) {
    const used = hl.disk_total_bytes - hl.disk_free_bytes;
    frag.push(capbar({ label: "Disk", used, total: hl.disk_total_bytes, text: `${bytes(used)} used of ${bytes(hl.disk_total_bytes)}, ${Math.round((used / hl.disk_total_bytes) * 100)} %` }));
  }
  const t = w.totals || {};
  frag.push(h("dl", {},
    h("dt", {}, "Succeeded"), h("dd", {}, num(t.succeeded)),
    h("dt", {}, "Failed"), h("dd", {}, num(t.failed)),
    h("dt", {}, "Canceled"), h("dd", {}, num(t.canceled)),
    h("dt", {}, "Last seen"), h("dd", {}, timeEl(w.last_seen)),
    h("dt", {}, "Load (1 min)"), h("dd", {}, hl.load1 != null ? hl.load1.toFixed(1) : "n/a"),
    h("dt", {}, "GPUs"), h("dd", {}, gpuNames.length ? gpuNames.join("; ") : "none"),
    h("dt", {}, "Platform"), h("dd", {}, `${w.os}/${w.arch}, ${w.version || "version n/a"}`)));
  const cur = w.current || [];
  frag.push(h("p", { class: "sub", style: null }, cur.length ? `Current jobs (${cur.length}):` : "No current jobs."));
  if (cur.length) frag.push(h("ul", { class: "current-jobs" }, cur.map((c) => h("li", {}, h("a", { href: href.job(c.job_id) }, c.name), ` ${c.phase.toUpperCase()} `, progress(c.progress, c.eta_s != null ? duration(c.eta_s) + " left" : null)))));
  return frag;
}

export function workerCard(w) {
  const head = h("h3", {}, h("a", { href: href.worker(w.id) }, w.name));
  const li = h("li", { class: "card", "data-id": w.id, "data-health": w.health?.status || "unknown", "data-state": w.state });
  li.append(head, ...workerBody(w));
  return li;
}
