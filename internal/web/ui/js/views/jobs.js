import { h } from "../dom.js";
import { createJobsTable } from "../table.js";

export function mountJobs(main, setup) {
  setup({ title: "Queue and running jobs", skips: [["queue", "Skip to queue"]] });
  const h1 = h("h1", { tabindex: "-1", id: "page-title" }, "Queue and running jobs");
  const sec = h("section", { id: "queue", "aria-label": "Queue" });
  main.append(h("p", { class: "crumbs" }, h("a", { href: "#/" }, "Dashboard"), " / Queue"), h1, h("p", {}, "Running jobs are listed first, then queued jobs in scheduling order. Use “Why waiting?” on a queued job to read the queue reason."), sec);
  const tbl = createJobsTable({
    root: sec, path: "/jobs", caption: "Running jobs first, then the queue in scheduling order", defaultSize: 50, idBase: "queue-table", showReason: true,
    columns: ["position", "name", "status", "progress", "worker", "waiteta", "priority", "type", "slots", "submitted"],
  });
  return () => tbl.destroy();
}
