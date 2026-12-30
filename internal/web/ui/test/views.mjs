// The views exercised by the axe, screenshot and keyboard scripts.
export const VIEWS = [
  { name: "dashboard", hash: "#/" },
  { name: "worker", hash: "#/workers/w-7f3a1c" },
  { name: "queue", hash: "#/jobs" },
  { name: "queue-page2", hash: "#/jobs?size=25&c=bzoyNQ" },
  { name: "job", hash: "#/jobs/job-biglog0", before: async (p) => { await p.fill(".log-search", "needle"); await p.waitForFunction(() => /Match 1 of/.test(document.querySelector(".log-count")?.textContent || ""), null, { timeout: 15000 }); } },
  { name: "job-attempts", hash: "#/jobs/job-xss0000" },
  { name: "preview-idle", hash: "#/jobs/job-xss0000", focus: "#preview" },
  { name: "preview-running", hash: "#/jobs/job-xss0000", focus: "#preview", before: async (p) => { await p.click("#preview-play"); await p.waitForFunction(() => document.querySelector("#preview-state")?.textContent === "RUNNING"); await new Promise((r) => setTimeout(r, 1800)); } },
  { name: "preview-failed", hash: "?stub=fail#/jobs/job-xss0000", focus: "#preview", before: async (p) => { await p.click("#preview-play"); await p.waitForFunction(() => document.querySelector("#preview-state")?.textContent === "FAILED", null, { timeout: 15000 }); } },
  { name: "login", hash: "#/login" },
];
