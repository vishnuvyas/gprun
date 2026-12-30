import { h, $, clear, isTyping } from "./dom.js";
import { initTheme, THEMES, getPref, setPref } from "./theme.js";
import { live } from "./live.js";
import { parseHash } from "./router.js";
import { getTimeMode, setTimeMode, refreshTimes } from "./timeel.js";
import { logout, getSession, sessionHooks } from "./api.js";
import { announce } from "./announce.js";
import { mountDashboard } from "./views/dashboard.js";
import { mountWorker } from "./views/worker.js";
import { mountJobs } from "./views/jobs.js";
import { mountJob } from "./views/job.js";
import { mountLogin } from "./views/login.js";

initTheme();
const main = $("#main");
let cleanup = null;
let shortcutsOn = (() => { try { return localStorage.getItem("gpurun.shortcuts") !== "0"; } catch { return true; } })();

function setup({ title, skips }) {
  document.title = `${title} - gpurun`;
  const box = $("#skip-links");
  clear(box);
  box.append(h("a", { href: "#main", "data-skip": "main" }, "Skip to main content"));
  for (const [id, label] of skips || []) box.append(h("a", { href: `#${id}`, "data-skip": id }, label));
  for (const li of document.querySelectorAll("#nav-list a")) { const cur = li.dataset.match; li.toggleAttribute("aria-current", false); if (cur && matches(cur)) li.setAttribute("aria-current", "page"); }
}
const matches = (m) => { const p = parseHash().parts; return m === "dashboard" ? p.length === 0 : m === "jobs" ? p[0] === "jobs" && p.length === 1 : false; };

$("#skip-links").addEventListener("click", (e) => {
  const a = e.target.closest("a[data-skip]"); if (!a) return;
  e.preventDefault();
  const id = a.dataset.skip; const t = id === "main" ? main : document.getElementById(id);
  const focusEl = t && (t.matches("[tabindex]") ? t : t.querySelector("h2, h1, [tabindex]") || t);
  if (focusEl) { if (!focusEl.hasAttribute("tabindex")) focusEl.setAttribute("tabindex", "-1"); focusEl.focus(); focusEl.scrollIntoView({ block: "start" }); }
});

function route() {
  cleanup?.(); cleanup = null;
  live.setAuto("use the table", false);
  clear(main);
  const { parts } = parseHash();
  const [a, b] = parts;
  let c;
  if (a === "login") c = mountLogin(main, setup);
  else if (a === "workers" && b) c = mountWorker(main, setup, b);
  else if (a === "jobs" && b) c = mountJob(main, setup, b);
  else if (a === "jobs") c = mountJobs(main, setup);
  else c = mountDashboard(main, setup);
  cleanup = typeof c === "function" ? c : null;
  const t = $("#page-title");
  if (t && route.count++ > 0) { t.focus({ preventScroll: false }); }
  window.scrollTo(0, 0);
}
route.count = 0;
addEventListener("hashchange", route);
addEventListener("popstate", route);

// ---- header controls
const pauseBtn = h("button", { type: "button", "aria-pressed": "false", id: "pause-live" }, "Pause live updates");
const liveText = h("span", { class: "live-status", id: "live-status" }, "Live updates: connecting");
pauseBtn.addEventListener("click", () => live.toggleManual());
const banner = h("div", { id: "conn-banner", class: "conn-banner", role: "alert", hidden: true });
live.on("status", (e) => {
  pauseBtn.setAttribute("aria-pressed", String(e.detail.paused)); liveText.textContent = e.detail.text;
  // A stale page must not look current: say loudly (in words and a heavy border, never colour alone) that the server is unreachable.
  const down = e.detail.mode === "down";
  banner.hidden = !down;
  if (down) banner.textContent = "\u26A0 SERVER UNREACHABLE. The numbers on this page may be out of date. Retrying automatically.";
});
const themeSel = h("select", { id: "theme-sel" }, THEMES.map(([v, l]) => h("option", { value: v }, l)));
themeSel.value = getPref();
themeSel.addEventListener("change", () => { setPref(themeSel.value); announce(`Theme: ${themeSel.selectedOptions[0].text}`); });
const timeSel = h("select", { id: "time-sel" }, [["relative", "Relative"], ["absolute", "Absolute (UTC)"]].map(([v, l]) => h("option", { value: v }, l)));
timeSel.value = getTimeMode();
timeSel.addEventListener("change", () => setTimeMode(timeSel.value));
const helpBtn = h("button", { type: "button", id: "help-btn", "aria-haspopup": "dialog" }, "Shortcuts (?)");
const logoutBtn = h("button", { type: "button", hidden: true }, "Log out");
logoutBtn.addEventListener("click", async () => { await logout(); try { sessionStorage.removeItem("gpurun.loggedin"); } catch { /* ignore */ } location.hash = "#/login"; location.reload(); });
const controls = $("#header-controls");
controls.append(
  h("div", { class: "pause-row" }, pauseBtn),
  h("details", { class: "hdr-more", open: window.innerWidth > 700 }, h("summary", {}, "Settings: theme, times, help"),
    h("div", { class: "hdr-more-inner" },
      h("label", { class: "field-inline", for: "theme-sel" }, "Theme", themeSel),
      h("label", { class: "field-inline", for: "time-sel" }, "Times", timeSel), helpBtn, logoutBtn)));
$("#nav-list").append(
  h("li", {}, h("a", { href: "#/", "data-match": "dashboard" }, "Dashboard")),
  h("li", {}, h("a", { href: "#/jobs", "data-match": "jobs" }, "Queue")));
$("#header-controls").after(liveText);
$(".site-header").after(banner);

// ---- help dialog and shortcuts
const dlg = h("dialog", { "aria-labelledby": "help-h", id: "help-dialog" });
const scCheck = h("input", { type: "checkbox", id: "sc-on", checked: shortcutsOn });
scCheck.addEventListener("change", () => { shortcutsOn = scCheck.checked; try { localStorage.setItem("gpurun.shortcuts", shortcutsOn ? "1" : "0"); } catch { /* ignore */ } });
const closeBtn = h("button", { type: "button", class: "primary" }, "Close");
closeBtn.addEventListener("click", () => dlg.close());
dlg.append(h("h2", { id: "help-h" }, "Keyboard shortcuts"),
  h("table", {}, h("caption", {}, "Single-key shortcuts (ignored while typing in a field)"), h("thead", {}, h("tr", {}, h("th", { scope: "col" }, "Key"), h("th", { scope: "col" }, "Action"))),
    h("tbody", {}, [["?", "Open this help"], ["/", "Focus the search field on this page"], ["p", "Pause or resume live updates"], ["n / Shift+N", "Next / previous match in the log"], ["Enter / Shift+Enter", "Next / previous match while typing in the log search"], ["Home / End", "Jump to top / bottom of the focused log"], ["Esc", "Close this dialog, or leave the log"], ["Tab", "Everything is reachable with Tab; shortcuts are optional"]].map(([k, a]) => h("tr", {}, h("th", { scope: "row" }, h("kbd", {}, k)), h("td", {}, a))))),
  h("p", {}, h("label", { class: "check", for: "sc-on" }, scCheck, "Enable single-key shortcuts")), h("div", { class: "dialog-actions" }, closeBtn));
document.body.append(dlg);
helpBtn.addEventListener("click", () => dlg.showModal());
document.addEventListener("keydown", (e) => {
  if (!shortcutsOn || e.ctrlKey || e.metaKey || e.altKey || isTyping(e.target) || dlg.open) return;
  if (e.key === "?") { e.preventDefault(); dlg.showModal(); }
  else if (e.key === "/") { const s = document.querySelector("input[data-search]"); if (s) { e.preventDefault(); s.focus(); } }
  else if (e.key === "p") { live.toggleManual(); }
  else if (e.key === "n" || e.key === "N") { const b = document.querySelector(e.key === "n" ? ".log-viewer .nav-btn:last-of-type" : ".log-viewer .nav-btn"); if (b && !b.disabled) b.click(); }
});

// Session first: no API calls (and no 401 noise) when a login is needed.
let sess = null;
try { sess = await getSession(); } catch { /* server unreachable: the views show their own error */ }
const needLogin = Boolean(sess && sess.auth_required && !sess.authenticated);
logoutBtn.hidden = !(sess && sess.auth_required && sess.authenticated);
if (needLogin && parseHash().parts[0] !== "login") history.replaceState(null, "", "#/login");
let lost = false;
sessionHooks.onLost = () => {
  if (lost) return; lost = true;
  live.stop(); logoutBtn.hidden = true;
  if (parseHash().parts[0] !== "login") location.hash = "#/login";
};
route();
if (needLogin) live.stop(); else live.start();
refreshTimes();
