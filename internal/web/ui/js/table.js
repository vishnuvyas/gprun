// Generic server-paginated job table controller: filters, sort, page size, cursor chain in the hash query,
// in-place live updates, queue-reason disclosure. Server text only via DOM text nodes.
import { h, uid, debounce, clear } from "./dom.js";
import { getJSON } from "./api.js";
import { live } from "./live.js";
import { parseHash, replaceQuery, href } from "./router.js";
import { jobBadge } from "./glyphs.js";
import { timeEl } from "./timeel.js";
import { bytes, duration, num, eta as fmtEta, etaLeft } from "./format.js";
import { progress } from "./capbar.js";
import { announce } from "./announce.js";

const STATUSES = ["queued", "running", "paused", "succeeded", "failed", "canceled"];
const SIZES = [10, 25, 50, 100, 200];

const slots = (j) => `${j.cpu_slots} cpu${j.gpu ? " + GPU" : ""}`;
const exitText = (j) => (j.exit_code != null ? `exit ${j.exit_code}` : "") + (j.reason ? `${j.exit_code != null ? ", " : ""}${j.reason}` : "") || "n/a";
const waitOrEta = (j) => {
  if (j.status === "queued") return j.eta?.start_in_s != null ? `${startsIn(j.eta.start_in_s)} (waiting ${duration(j.queue_wait_s)})` : `waiting ${duration(j.queue_wait_s)}`;
  if (j.status === "running" || j.status === "paused") return j.eta?.remaining_s != null ? etaLeft(j.eta.remaining_s) : "n/a";
  return j.queue_wait_s != null ? `waited ${duration(j.queue_wait_s)}` : "n/a";
};
const nameCell = (j) => h("td", { "data-label": "Job" }, h("a", { class: "row-title", href: href.job(j.id) }, j.name), h("span", { class: "sub mono" }, j.package + " · " + j.id));
const workerCell = (j) => h("td", { "data-label": "Worker" }, j.worker ? h("a", { href: href.worker(j.worker.id) }, j.worker.name) : "none");

export const COLUMNS = {
  position: { label: "Position", sort: "position", cls: "num", cell: (j) => h("td", { class: "num" }, j.queue_position != null ? `#${j.queue_position}` : j.status === "running" ? "running" : "n/a") },
  name: { label: "Job", sort: "name", scope: "row", cell: nameCell },
  status: { label: "Status", sort: "status", cell: (j) => h("td", {}, jobBadge(j.status), j.phase && j.phase !== j.status && j.phase !== "done" ? h("span", { class: "sub" }, `phase: ${j.phase}`) : null) },
  type: { label: "Type", sort: "type", cell: (j) => h("td", {}, j.type.toUpperCase()) },
  priority: { label: "Priority", sort: "priority", cls: "num", cell: (j) => h("td", { class: "num" }, String(j.priority)) },
  worker: { label: "Worker", sort: "worker", cell: workerCell },
  submitted: { label: "Submitted", sort: "submitted", cell: (j) => h("td", { class: "nowrap" }, timeEl(j.submitted_at)) },
  started: { label: "Started", sort: "started", cell: (j) => h("td", { class: "nowrap" }, timeEl(j.started_at || j.submitted_at)) },
  waiteta: { label: "Wait / ETA", cell: (j) => h("td", {}, waitOrEta(j)) },
  progress: { label: "Progress", cell: (j) => h("td", {}, j.status === "running" || j.status === "paused" ? progress(j.progress, etaLeft(j.eta?.remaining_s)) : "n/a") },
  slots: { label: "Slots / GPU", cell: (j) => h("td", {}, slots(j)) },
  duration: { label: "Duration", sort: "duration", cls: "num", cell: (j) => h("td", { class: "num nowrap" }, duration(j.duration_s)) },
  wait: { label: "Queue wait", cls: "num", cell: (j) => h("td", { class: "num nowrap" }, duration(j.queue_wait_s)) },
  exit: { label: "Exit / reason", cell: (j) => h("td", {}, exitText(j)) },
  input: { label: "Input", cls: "num", cell: (j) => h("td", { class: "num nowrap" }, bytes(j.input_bytes)) },
  output: { label: "Output", cls: "num", cell: (j) => h("td", { class: "num nowrap" }, j.output_bytes == null ? "n/a" : bytes(j.output_bytes)) },
};

const startsIn = (s) => (s == null ? "start unknown" : s < 1 ? "starts imminently (estimate)" : `starts in ~${duration(s)}`);
export function createJobsTable({ root, path, caption, columns, prefix = "", defaultSize = 50, defaultSort = "", defaultStatus = "", showReason = false, idBase, noun = "jobs", fixedParams = {} }) {
  const id = idBase || uid("jt");
  const P = (k) => prefix + k;
  const cols = columns.map((k) => ({ key: k, ...COLUMNS[k] }));
  let dead = false, abort = null, data = null, loadErr = null;
  let rowsById = new Map(); // id -> {tr, reasonTr, job}
  let dirty = false;
  const expanded = new Set();

  function readState() {
    const { params } = parseHash();
    const chain = (params.get(P("c")) || "").split(".").filter(Boolean);
    return {
      size: Number(params.get(P("size"))) || defaultSize,
      sort: params.get(P("sort")) ?? defaultSort,
      status: params.get(P("status")) ?? defaultStatus,
      type: params.get(P("type")) || "",
      q: params.get(P("q")) || "",
      chain,
    };
  }
  let S = readState();
  function writeState(push) {
    const { params } = parseHash();
    const set = (k, v, d = "") => { if (v === "" || v == null || v === d) params.delete(P(k)); else params.set(P(k), v); };
    set("size", S.size ? String(S.size) : "", String(defaultSize)); set("sort", S.sort, defaultSort); set("status", S.status, defaultStatus);
    set("type", S.type); set("q", S.q); set("c", S.chain.join("."));
    if (S.status === "" && defaultStatus !== "") params.set(P("status"), "");
    replaceQuery(params, push);
  }

  // ---- static chrome
  const statusP = h("p", { class: "table-status", tabindex: "-1", id: `${id}-status` }, "Loading…");
  const filterForm = buildFilters();
  const wrap = h("div", { class: "table-wrap stack-wrap", tabindex: "0", role: "region", "aria-label": `${caption} (scrollable table)` });
  const table = h("table", { class: "stack", role: "table", "aria-describedby": `${id}-status` });
  const cap = h("caption", {});
  const thead = h("thead", { role: "rowgroup" });
  const tbody = h("tbody", { role: "rowgroup" });
  table.append(cap, thead, tbody);
  wrap.append(table);
  const pagerTop = h("div", { class: "pager" });
  const pager = h("div", { class: "pager" });
  const section = h("div", { class: "table-section", "data-live-region": "table" }, filterForm, statusP, pagerTop, wrap, pager);
  root.append(section);

  const unsub = [];
  // Auto-pause live updates while a row/link/button inside the table has focus.
  section.addEventListener("focusin", (e) => { if (wrap.contains(e.target)) live.setAuto("use the table", true); });
  section.addEventListener("focusout", (e) => { if (!section.contains(e.relatedTarget)) live.setAuto("use the table", false); });

  function buildFilters() {
    const q = h("input", { type: "search", id: `${id}-q`, autocomplete: "off", value: S.q, "data-search": "1", enterkeyhint: "search" });
    const type = h("select", { id: `${id}-type` }, h("option", { value: "" }, "Any type"), h("option", { value: "cpu" }, "CPU"), h("option", { value: "gpu" }, "GPU"));
    type.value = S.type;
    const size = h("select", { id: `${id}-size` }, SIZES.map((n) => h("option", { value: String(n) }, `${n} per page`)));
    size.value = String(S.size);
    if (![...size.options].some((o) => o.value === String(S.size))) size.append(h("option", { value: String(S.size), selected: true }, `${S.size} per page`));
    const checks = STATUSES.map((s) => {
      const cb = h("input", { type: "checkbox", id: `${id}-st-${s}`, value: s, checked: S.status.split(",").includes(s) });
      return h("label", { class: "check", for: `${id}-st-${s}` }, cb, s.toUpperCase());
    });
    const sortSel = h("select", { id: `${id}-sort` });
    const sorts = [["", "Default order"]].concat(columns.map((k) => COLUMNS[k]).filter((c) => c.sort).flatMap((c) => [[c.sort, `${c.label}, ascending`], [`-${c.sort}`, `${c.label}, descending`]]));
    for (const [v, l] of sorts) sortSel.append(h("option", { value: v }, l));
    sortSel.value = S.sort; if (sortSel.value !== S.sort) sortSel.value = "";
    const clearBtn = h("button", { type: "button" }, "Clear filters");
    const apply = () => {
      S.q = q.value.trim(); S.type = type.value; S.size = Number(size.value); S.sort = sortSel.value;
      S.status = checks.map((l) => l.firstChild).filter((c) => c.checked).map((c) => c.value).join(",");
      S.chain = [];
      writeState(false); load();
    };
    const deb = debounce(apply, 350);
    q.addEventListener("input", deb);
    q.addEventListener("keydown", (e) => { if (e.key === "Enter") { e.preventDefault(); deb.flush(); } });
    for (const el of [type, size, sortSel, ...checks.map((l) => l.firstChild)]) el.addEventListener("change", apply);
    clearBtn.addEventListener("click", () => { q.value = ""; type.value = ""; sortSel.value = ""; for (const l of checks) l.firstChild.checked = false; apply(); q.focus(); });
    const detId = `${id}-filters`;
    const inner = h("div", { class: "toolbar", id: detId },
      h("div", { class: "field" }, h("label", { for: `${id}-q` }, "Filter by name, package or id"), q),
      h("fieldset", {}, h("legend", {}, "Status (none selected = default set)"), checks),
      h("div", { class: "field" }, h("label", { for: `${id}-type` }, "Type"), type),
      h("div", { class: "field" }, h("label", { for: `${id}-sort` }, "Sort by"), sortSel),
      h("div", { class: "field" }, h("label", { for: `${id}-size` }, "Page size"), size),
      clearBtn);
    const det = h("details", { class: "filters", open: Boolean(S.q || S.type || S.status !== defaultStatus || S.sort !== defaultSort || S.size !== defaultSize) },
      h("summary", {}, "Filters, sorting and page size"), inner);
    det._sortSel = sortSel;
    return det;
  }

  function sortState() {
    const key = S.sort.replace(/^-/, "");
    return { key, desc: S.sort.startsWith("-") };
  }
  function renderHead() {
    const { key, desc } = sortState();
    const tr = h("tr", { role: "row" });
    for (const c of cols) {
      const th = h("th", { scope: "col", role: "columnheader", class: c.cls || "" });
      if (c.sort) {
        const active = key === c.sort;
        th.setAttribute("aria-sort", active ? (desc ? "descending" : "ascending") : "none");
        const b = h("button", { type: "button", class: "th-sort" }, c.label, h("span", { class: "arrow", "aria-hidden": "true" }, active ? (desc ? "▼" : "▲") : "↕"));
        b.addEventListener("click", () => {
          S.sort = active && !desc ? `-${c.sort}` : c.sort;
          S.chain = []; filterForm._sortSel.value = S.sort; writeState(false); load();
          announce(`Sorted by ${c.label}, ${S.sort.startsWith("-") ? "descending" : "ascending"}`);
        });
        th.append(b);
      } else th.append(c.label);
      tr.append(th);
    }
    clear(thead).append(tr);
  }

  function buildRow(j) {
    const tr = h("tr", { "data-status": j.status, "data-id": j.id, role: "row" });
    for (const c of cols) {
      const td = c.cell(j);
      if (c.scope === "row") { const th = h("th", { scope: "row", role: "rowheader" }); th.append(...td.childNodes); tr.append(th); } else { td.setAttribute("data-label", c.label); td.setAttribute("role", "cell"); tr.append(td); }
    }
    if (showReason && j.status === "queued") {
      const first = tr.querySelector("th, td");
      const reasonId = `${id}-why-${j.id}`;
      const btn = h("button", { type: "button", class: "toggle link-like", "aria-expanded": expanded.has(j.id) ? "true" : "false", "aria-controls": reasonId }, "Why waiting?");
      btn.addEventListener("click", () => toggleReason(j.id, btn));
      first.append(h("span", { class: "sub" }, btn));
    }
    return tr;
  }
  function reasonRow(j) {
    const eta = j.eta ? `Estimate: ${j.eta.start_in_s == null ? "start unknown" : startsIn(j.eta.start_in_s)} (${j.eta.basis || "no basis given"}, confidence ${j.eta.confidence || "unknown"}).` : "";
    return h("tr", { class: "reason-row", role: "row", id: `${id}-why-${j.id}` }, h("td", { role: "cell", colspan: String(cols.length) }, h("span", { class: "reason-text" }, `Why #${j.queue_position} is waiting: `), j.queue_reason || "No reason reported by the server.", h("span", { class: "sub" }, eta)));
  }
  function toggleReason(jid, btn) {
    const ent = rowsById.get(jid); if (!ent) return;
    if (expanded.has(jid)) { expanded.delete(jid); ent.reasonTr?.remove(); ent.reasonTr = null; btn.setAttribute("aria-expanded", "false"); }
    else { expanded.add(jid); ent.reasonTr = reasonRow(ent.job); ent.tr.after(ent.reasonTr); btn.setAttribute("aria-expanded", "true"); }
  }

  function renderRows(items) {
    const frag = document.createDocumentFragment();
    rowsById = new Map();
    for (const j of items) {
      const tr = buildRow(j); frag.append(tr);
      const ent = { tr, job: j, reasonTr: null };
      if (expanded.has(j.id) && j.status === "queued") { ent.reasonTr = reasonRow(j); frag.append(ent.reasonTr); }
      rowsById.set(j.id, ent);
    }
    clear(tbody).append(frag);
    if (!items.length) tbody.append(h("tr", {}, h("td", { colspan: String(cols.length) }, h("span", { class: "empty-note" }, (S.q || S.type || S.status !== defaultStatus) ? `No ${noun} match these filters.` : `No ${noun} to show.`))));
  }

  function renderPager() {
    const page = S.chain.length + 1;
    const total = data?.total;
    const pages = total != null ? Math.max(1, Math.ceil(total / S.size)) : null;
    for (const box of [pagerTop, pager]) {
      clear(box);
      const prev = h("button", { type: "button", disabled: S.chain.length === 0 }, "Previous page");
      const first = h("button", { type: "button", disabled: S.chain.length === 0 }, "First page");
      const next = h("button", { type: "button", disabled: !data?.next_cursor }, "Next page");
      prev.addEventListener("click", () => go(S.chain.slice(0, -1)));
      first.addEventListener("click", () => go([]));
      next.addEventListener("click", () => go(S.chain.concat(data.next_cursor)));
      box.append(first, prev, h("span", { class: "page-label", "aria-hidden": "true" }, `Page ${page}${pages ? " of " + pages : ""}`), next);
    }
  }
  function go(chain) {
    S.chain = chain; writeState(true);
    load(true);
  }

  function status() {
    const page = S.chain.length + 1;
    const from = (page - 1) * S.size + 1;
    const n = data?.items.length || 0;
    const total = data?.total;
    const t = n === 0 ? `No ${noun} to show.` : `Showing ${num(from)} to ${num(from + n - 1)}${total != null ? " of " + num(total) : ""} ${noun}, page ${page}${total != null ? " of " + Math.max(1, Math.ceil(total / S.size)) : ""}.`;
    statusP.textContent = t;
    cap.replaceChildren(caption + " ", h("span", { class: "cap-note" }, `(${t})`));
  }

  async function load(focusStatus = false) {
    if (dead) return;
    abort?.abort(); abort = new AbortController();
    statusP.textContent = "Loading…";
    const params = { ...fixedParams, limit: S.size, sort: S.sort || undefined, q: S.q || undefined, type: S.type || undefined, cursor: S.chain[S.chain.length - 1] };
    if (S.status) params[fixedParams.statusParam || "status"] = S.status;
    try {
      data = await getJSON(path, params, { signal: abort.signal });
      loadErr = null; dirty = false;
    } catch (e) {
      if (e.name === "AbortError") return;
      loadErr = e; data = null;
      clear(tbody); statusP.textContent = "";
      tbody.append(h("tr", {}, h("td", { colspan: String(cols.length) }, h("div", { class: "error-note", role: "alert" }, e.message))));
      renderPager(); return;
    }
    renderHead(); renderRows(data.items); renderPager(); status();
    if (focusStatus) statusP.focus();
  }

  // Live: update known rows in place; unknown/moved rows schedule a debounced refetch.
  const refetch = debounce(() => { if (!live.paused && !dead && !wrap.contains(document.activeElement)) load(); }, 2500);
  unsub.push(live.on("job", (e) => {
    const j = e.detail; const ent = rowsById.get(j.id);
    if (!ent) { if (S.chain.length === 0) { dirty = true; refetch(); } return; }
    const statusChanged = ent.job.status !== j.status;
    const nt = buildRow(j);
    if (!ent.tr.contains(document.activeElement)) { ent.tr.replaceWith(nt); ent.tr = nt; ent.job = j; if (ent.reasonTr && j.status !== "queued") { ent.reasonTr.remove(); ent.reasonTr = null; } if (ent.reasonTr) nt.after(ent.reasonTr); }
    if (statusChanged) { dirty = true; refetch(); }
  }));
  unsub.push(live.on("resume", () => load()));
  unsub.push(live.on("poll", () => { if (S.chain.length === 0) load(); }));

  renderHead();
  load();
  return { destroy() { dead = true; abort?.abort(); unsub.forEach((f) => f()); live.setAuto("use the table", false); refetch.cancel(); }, reload: () => load(), el: section };
}
