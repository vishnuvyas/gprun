# Dashboard UI tests (stream B)

Everything here runs against the FIXTURE server (`fixtures/main.go`) by default. With `UI_BASE=http://127.0.0.1:PORT UI_TOKEN=<view token>` the same scripts
run against a REAL `gpurun serve` (see `internal/web/INTEGRATION.md`, `scripts/demo-dashboard.sh`); extra real-server scripts: `preview-real.mjs`,
`flows-real.mjs`, `ops-real.mjs`, `tabs-real.mjs`, `states-real.mjs`. Real-data screenshots live in `screens/real/` (`contact-sheet-mobile.png` there).

## Setup (once)

```sh
# Playwright and axe live OUTSIDE the repo (scratch dir); system Chrome is used, no browser download.
export NODE=/Users/Vishnu/.nvm/versions/node/v26.3.1/bin/node      # the interactive shell aliases `node` to bun
mkdir -p $TMPDIR/scratch && cd $TMPDIR/scratch && npm init -y && npm i playwright-core axe-core
export UI_TEST_SCRATCH=$TMPDIR/scratch         # default if unset
# Chrome path defaults to /Applications/Google Chrome.app/Contents/MacOS/Google Chrome (override with CHROME=)
```

Fixture server (from the repo root; it serves `internal/web/ui` from the filesystem, so edits show on reload):

```sh
GOCACHE=$TMPDIR/gocache go run ./internal/web/ui/test/fixtures -addr 127.0.0.1:8099
#   -auth             require POST /login {"token":"fixture-token-not-a-secret"} (cookie session)
#   -stub-preview     (default on) serves test/stub-player.js at /preview/player.js while ui/preview/player.js is absent
#   -tick 1.5s        SSE state mutation period
```
Data: 6 workers (online/offline/draining; ok/warn/critical/unknown; discrete/integrated/cpu/unknown GPUs and one without),
one worker with 5,200+ finished jobs, ~140 queued jobs, running/paused jobs that progress and finish over SSE,
`job-biglog0` (200,000 log lines), `job-xss0000` (HTML/script payload lines and an HTML job name), `job-livetail` (20 lines/s),
`job-nopreview` (preview unavailable). The preview stub accepts `?stub=ok|fail|unsupported` in the page URL.

## Scripts (run from this directory with `$NODE script.mjs`)

| script | what it proves | latest result |
|---|---|---|
| `lint-no-html-injection.mjs` | no innerHTML/outerHTML/insertAdjacentHTML/document.write/eval/new Function/string timers/srcdoc/javascript: in `js/`, `index.html`, `stub-player.js`; no inline script/style | 0 violations |
| `contrast.mjs [--table]` | WCAG ratios for every fg/bg token pair in light, dark, hc (text >= 7, UI/glyph/status >= 4.5, tier separation >= 3, opposed status pairs >= 3), unique word/glyph/border/tier signature per status, focus/forced-colors/reduced-motion CSS present | all pass (tightest: 3.10:1 light, 3.32:1 dark) |
| `axe.mjs` | axe-core (wcag2a/aa, 21a/aa, 22aa, best-practice) on 10 views x light/dark/hc plus the help dialog | 0 serious/critical, 0 other |
| `keyboard.mjs` | keyboard-only: skip link, worker, history paging, job, log search next/previous, preview Play/Stop, queue page 2, "Why waiting?", help dialog, pause shortcut | all steps pass (3 consecutive runs) |
| `logperf.mjs` | 200k-line log: timings, bounded DOM, server search, regex, case, only-matching+context, live-tail stability, XSS inertness, CSP headers and no CSP console errors, `crossOriginIsolated` | all assertions pass |
| `mobile-checks.mjs` | iPhone 14 (390x844) and 320x640: no page-level horizontal scroll, touch targets >= 44x44, header <= 16% (22% at 320x640), zoom not disabled | passes |
| `screens.mjs [desktop|mobile|all]` | screenshots, normal + Chrome emulated achromatopsia (CDP), dark/hc themes, CSS `grayscale(1)` filter run | see `screens/` |
| `optimize-pngs.py`, `contact-sheet.py` | shrink PNGs (grey for achromatopsia shots), build `screens/mobile/contact-sheet.png` | |

Log viewer measurements (fixture on localhost, headless Chrome, 1280x900):

| measurement | result |
|---|---|
| hash navigation to first painted log line (200,000-line log) | 45 ms (first chunk fetch + paint 11-16 ms) |
| DOM nodes on the job page / after 8 random jumps / after 6 searches | 589 / 652 / 589 (rendered rows ~40) |
| jump to a random position until text is painted | median 33 ms, max 34 ms |
| 1.5 s of fast programmatic scrolling | 91 frames, worst gap 20 ms |
| server-side plain search (390 matches of 200,000) | 235 ms; next/previous match 32-35 ms |
| no-match search (full server scan) / regex / case-sensitive / only matching +2 context | 257 / 376 / 253 / 259 ms |
| live tail, scrolled up for 4 s with 80 new lines | scrollTop and first row unchanged |

## Screenshots

`screens/` (desktop 1280 px) and `screens/mobile/` (iPhone 14 390x844, Pixel 7 412x915, 320x640; DPR 2). File names:
`NN-view-device-theme[-achromatopsia|-grayfilter].png`. Regenerate: `$NODE screens.mjs all; QCOLORS=40 python3 optimize-pngs.py screens/mobile; python3 contact-sheet.py`.
