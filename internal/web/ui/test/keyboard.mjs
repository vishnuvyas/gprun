// Keyboard-only walkthrough (only page.keyboard is used to move/activate; no mouse, no direct DOM clicks):
// skip link -> worker -> its job history -> a job -> log search (next/previous match) -> preview play/stop (stub)
// -> queue -> page 2 -> a job. Prints the focus trail. Exit 1 on any failed expectation.
import { launch, BASE, watchConsole, sleep, IDS } from "./lib.mjs";
const b = await launch(); const ctx = await b.newContext({ viewport: { width: 1280, height: 900 } }); const p = await ctx.newPage();
const logs = []; watchConsole(p, logs);
let fail = 0; const trail = [];
const desc = () => p.evaluate(() => { const a = document.activeElement; if (!a) return "none"; const t = (a.getAttribute("aria-label") || a.textContent || a.value || "").trim().replace(/\s+/g, " ").slice(0, 50); return `${a.tagName.toLowerCase()}${a.id ? "#" + a.id : ""} "${t}"`; });
async function tabTo(test, label, { max = 250, back = false } = {}) {
  for (let i = 0; i < max; i++) {
    await p.keyboard.press(back ? "Shift+Tab" : "Tab");
    const ok = await p.evaluate(`(${test})(document.activeElement)`);
    if (ok) { const d = await desc(); trail.push(`${label}: ${d} (after ${i + 1} Tab)`); return i + 1; }
  }
  console.log(`FAIL could not reach: ${label}`); fail++; throw new Error("unreachable " + label);
}
const expect = async (cond, msg) => { const ok = await cond(); console.log(`${ok ? "ok  " : "FAIL"} ${msg}`); if (!ok) fail++; };
const waitText = async (sel, re, t = 15000) => { try { await p.waitForFunction(([s, r]) => new RegExp(r).test(document.querySelector(s)?.textContent || ""), [sel, re.source], { timeout: t }); } catch (e) { console.log(`waitText ${sel} ${re} failed; text is: ${JSON.stringify(await p.textContent(sel).catch(() => null))}`); throw e; } };
try {
  await p.goto(`${BASE}/#/`); await p.waitForSelector("main h1"); await sleep(1500);
  await p.evaluate(() => document.body.focus());
  // 1. skip link to workers
  await tabTo(`(a) => a.dataset && a.dataset.skip === "workers"`, "skip link 'Skip to workers'");
  await p.keyboard.press("Enter"); await sleep(300);
  await expect(() => p.evaluate(() => document.activeElement?.closest("#workers") !== null), "Skip to workers moved focus into the workers section");
  // 2. open worker gpu-box-01
  await tabTo(`(a) => a.tagName === "A" && a.textContent.trim() === ${JSON.stringify(IDS.workerName)}`, `worker link ${IDS.workerName}`);
  await p.keyboard.press("Enter"); await p.waitForFunction((n) => document.title.startsWith("Worker " + n), IDS.workerName); await sleep(1200);
  await expect(() => p.evaluate(() => document.activeElement?.id === "page-title"), "worker page: focus moved to the heading");
  await expect(() => p.evaluate(() => document.querySelectorAll("#history tbody tr[data-id]").length > 10), "job history rows rendered");
  // 3. pagination inside the history (next page), then back to first and open a job
  await tabTo(`(a) => a.tagName === "BUTTON" && a.textContent === "Next page"`, "history: Next page");
  await p.keyboard.press("Enter"); await waitText("#worker-jobs-status", /page 2 of/);
  await expect(() => p.evaluate(() => document.activeElement?.id === "worker-jobs-status"), "history page 2: focus on the status line");
  await tabTo(`(a) => a.tagName === "BUTTON" && a.textContent === "First page"`, "history: First page");
  await p.keyboard.press("Enter"); await waitText("#worker-jobs-status", /page 1 of/);
  await tabTo(`(a) => a.tagName === "A" && a.closest("#history tbody") && a.href.includes("#/jobs/")`, "history: first job link");
  await p.keyboard.press("Enter"); await p.waitForFunction(() => document.title.startsWith("Job ")); await sleep(1500);
  // 4. log search with next/previous
  await tabTo(`(a) => a.classList && a.classList.contains("log-search")`, "log search field");
  await p.keyboard.type(IDS.keyTerm); await waitText(".log-count", /Match \d+ of \d+/);
  const cur = async () => { const m = (await p.textContent(".log-count")).match(/Match (\d+) of (\d+)/); return [Number(m[1]), Number(m[2])]; };
  const [n0, tot] = await cur(); const nx = (n) => (n % tot) + 1, pv = (n) => ((n - 2 + tot) % tot) + 1;
  const cnt1 = `Match ${n0} of ${tot}`;
  await p.keyboard.press("Enter"); await waitText(".log-count", new RegExp(`Match ${nx(n0)} of`));
  await p.keyboard.press("Shift+Enter"); await waitText(".log-count", new RegExp(`Match ${n0} of`));
  await tabTo(`(a) => a.classList && a.classList.contains("nav-btn") && a.textContent === "Next match"`, "Next match button");
  await p.keyboard.press("Enter"); await waitText(".log-count", new RegExp(`Match ${nx(n0)} of`));
  await expect(() => p.evaluate(() => document.querySelectorAll("mark").length > 0 && document.querySelector(".log-row.is-cur") !== null), `search matches marked, current match outlined (${cnt1})`);
  await tabTo(`(a) => a.classList && a.classList.contains("nav-btn") && a.textContent === "Previous match"`, "Previous match button", { back: true });
  await p.keyboard.press("Enter"); await waitText(".log-count", new RegExp(`Match ${n0} of`));
  // 5. preview
  await tabTo(`(a) => a.id === "preview-play"`, "preview Play");
  await p.keyboard.press("Enter"); await waitText("#preview-state", /^RUNNING$/);
  await expect(() => p.evaluate(() => document.activeElement?.id === "preview-stop"), "focus moved to Stop when Play became disabled");
  await sleep(800);
  await p.keyboard.press("Enter"); await waitText("#preview-state", /^STOPPED$/);
  await expect(() => p.evaluate(() => document.activeElement?.id === "preview-play"), "focus moved back to Play after Stop");
  // 6. queue page 2 via nav
  await p.keyboard.press("Home");
  await tabTo(`(a) => a.tagName === "A" && a.textContent === "Queue" && a.closest("#nav-list")`, "nav: Queue", { back: true, max: 400 });
  await p.keyboard.press("Enter"); await p.waitForFunction(() => document.title.startsWith("Queue")); await sleep(1500);
  await tabTo(`(a) => a.tagName === "BUTTON" && a.textContent === "Next page"`, "queue: Next page");
  await p.keyboard.press("Enter"); await waitText("#queue-table-status", /page 2 of/);
  await expect(() => p.evaluate(() => location.hash.includes("c=")), "queue page 2 state is in the URL (deep-linkable)");
  await tabTo(`(a) => a.tagName === "BUTTON" && a.textContent === "Why waiting?"`, "queue: Why waiting? disclosure");
  await p.keyboard.press("Enter"); await expect(() => p.evaluate(() => document.querySelector(".reason-row .reason-text") !== null), "queue reason shown as visible text on demand");
  await tabTo(`(a) => a.tagName === "A" && a.closest("#queue-table-status, #queue tbody") && a.href.includes("#/jobs/")`, "queue: job link");
  await p.keyboard.press("Enter"); await p.waitForFunction(() => document.title.startsWith("Job ")); 
  // 7. help dialog and pause shortcuts
  await p.keyboard.press("?"); await expect(() => p.evaluate(() => document.getElementById("help-dialog").open), "'?' opens the shortcut help dialog");
  await p.keyboard.press("Escape"); await expect(() => p.evaluate(() => !document.getElementById("help-dialog").open), "Escape closes it");
  await p.keyboard.press("p"); await expect(() => p.evaluate(() => document.getElementById("pause-live").getAttribute("aria-pressed") === "true"), "'p' toggles pause live updates (aria-pressed)");
} catch (e) { console.log("ABORT", e.message); fail++; }
console.log("\nfocus trail:\n  " + trail.join("\n  "));
const csp = logs.filter((l) => /Content Security|CSP|Refused/i.test(l));
console.log(logs.length ? `console messages: ${logs.join(" | ")}` : "no console errors"); if (csp.length) fail++;
console.log(fail ? `keyboard walkthrough: ${fail} failure(s)` : "keyboard walkthrough: all steps passed");
await b.close(); process.exit(fail ? 1 : 0);
