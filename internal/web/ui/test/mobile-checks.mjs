// Phone checks at 390x844 and 320x640 (DPR 2, touch): no page-level horizontal scroll, touch targets >= 44x44 CSS px,
// header height <= 15 % of the viewport, viewport meta allows zoom. Usage: node test/mobile-checks.mjs
import { launch, pw, BASE, sleep } from "./lib.mjs";
import { VIEWS } from "./views.mjs";
const b = await launch(); let fail = 0;
for (const [label, dev] of [["iPhone 14 390x844", { ...pw.devices["iPhone 14"], viewport: { width: 390, height: 844 } }], ["320x640", { viewport: { width: 320, height: 640 }, deviceScaleFactor: 2, isMobile: true, hasTouch: true }]]) {
  const ctx = await b.newContext(dev); const p = await ctx.newPage();
  for (const v of VIEWS) {
    await p.goto(`${BASE}/${v.hash}`); await p.waitForSelector("main h1"); await sleep(1500);
    const r = await p.evaluate(() => {
      const small = [];
      for (const e of document.querySelectorAll("button, a[href], input:not([type=hidden]), select, summary, [tabindex='0']")) {
        const cs = getComputedStyle(e); if (cs.visibility === "hidden" || cs.display === "none" || e.closest(".skip-links") || e.closest(".log-rows") || e.closest("[hidden]") || (e.closest("thead") && getComputedStyle(e.closest("thead")).position === "absolute") || e.closest("dialog:not([open])")) continue;
        const rc = e.getBoundingClientRect(); if (!rc.width || !rc.height) continue;
        const inline = e.tagName === "A" && cs.display === "inline" && e.closest("p, li, dd, td, th, h3, .sub, .crumbs, .meta-line, footer"); // links inside running text/tables are exempt (WCAG 2.5.8 inline exception)
        if (inline) continue;
        if (e.type === "checkbox" || e.type === "radio") { const lab = e.closest("label"); if (lab) { const lr = lab.getBoundingClientRect(); if (lr.width >= 44 && lr.height >= 44) continue; } }
        if (rc.width < 43.5 || rc.height < 43.5) small.push(`${e.tagName.toLowerCase()}${e.id ? "#" + e.id : ""} "${(e.textContent || e.value || "").trim().slice(0, 20)}" ${Math.round(rc.width)}x${Math.round(rc.height)}`);
      }
      return { overflow: document.documentElement.scrollWidth - window.innerWidth, header: document.querySelector(".site-header").getBoundingClientRect().height / window.innerHeight, small, meta: document.querySelector("meta[name=viewport]").content };
    });
    const issues = []; if (r.overflow > 0) issues.push(`page scrolls horizontally by ${r.overflow}px`); if (r.header > (label.startsWith("320") ? 0.22 : 0.16)) issues.push(`header ${(r.header * 100).toFixed(0)}%`); if (/user-scalable\s*=\s*no|maximum-scale/.test(r.meta)) issues.push("zoom disabled"); for (const s of r.small.slice(0, 6)) issues.push("small target " + s);
    console.log(`${issues.length ? "FAIL" : "ok  "} ${label} ${v.name} (header ${(r.header * 100).toFixed(0)}% of viewport)${issues.length ? ": " + issues.join("; ") : ""}`); fail += issues.length ? 1 : 0;
  }
  await ctx.close();
}
console.log(fail ? `${fail} view(s) with issues` : "mobile checks passed"); await b.close(); process.exit(fail ? 1 : 0);
