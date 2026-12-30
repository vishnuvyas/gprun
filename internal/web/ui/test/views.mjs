// The views exercised by the axe, screenshot and keyboard scripts. Ids come from lib.mjs (fixture constants, or found through the API on a real server).
import { IDS } from "./lib.mjs";
const nextPage = async (p) => { await p.locator("button:has-text('Next page')").first().click(); await new Promise((r) => setTimeout(r, 1200)); };
export const VIEWS = [
  { name: "dashboard", hash: "#/" },
  { name: "worker", hash: `#/workers/${IDS.worker}` },
  { name: "queue", hash: "#/jobs" },
  { name: "queue-page2", hash: "#/jobs?size=25", before: nextPage },
  { name: "job", hash: `#/jobs/${IDS.biglog}`, before: async (p) => { await p.fill(".log-search", IDS.logTerm === "heartbeat" ? "needle" : IDS.logTerm); await p.waitForFunction(() => /Match 1 of/.test(document.querySelector(".log-count")?.textContent || ""), null, { timeout: 15000 }); } },
  { name: "job-attempts", hash: `#/jobs/${IDS.xss}` },
  { name: "preview-idle", hash: `#/jobs/${IDS.previewOk}`, focus: "#preview" },
  { name: "preview-running", hash: `#/jobs/${IDS.previewOk}`, focus: "#preview", before: async (p) => { await p.click("#preview-play"); await p.waitForFunction(() => document.querySelector("#preview-state")?.textContent === "RUNNING"); await new Promise((r) => setTimeout(r, 1800)); } },
  { name: "preview-failed", hash: `${IDS.stub ? "?stub=fail" : ""}#/jobs/${IDS.previewFail}`, focus: "#preview", before: async (p) => { await p.click("#preview-play"); await p.waitForFunction(() => document.querySelector("#preview-state")?.textContent === "FAILED", null, { timeout: 15000 }); } },
  { name: "login", hash: "#/login" },
];
