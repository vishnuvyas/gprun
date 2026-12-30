# Dashboard integration: running the whole stack, and what the end-to-end run found

The three streams (server `internal/web`+`internal/health`, UI `internal/web/ui`, preview `internal/web/ui/preview`) were first run
together against a real `gpurun serve`, real workers (a Metal GPU worker and CPU-only workers), real guests and real WebGPU in
headless Chrome. Contract: `WEB.md`; server side: `DIST.md` section 17.

## Demo (one command)

```sh
scripts/demo-dashboard.sh              # server + 2 workers + seeded jobs; prints the URL and the view token; Ctrl-C tears it all down
scripts/demo-dashboard.sh --no-gpu     # no GPU slot anywhere: GPU jobs stay queued (a good queue demo)
#   --history N (300 finished tiny jobs)  --queue N (120)  --http-port P  --keep (keep the temp dir)  --no-seed
```

It builds `bin/gpurun` and the example guests (cached in `guest/dist`) if needed, starts `gpurun serve` (plaintext loopback, random
ports, random tokens including a `--view-token-file`), a worker `metal-gpu` (real GPU, 4 cpu slots) and `cpu-only` (`--gpu-slots none`,
3 slots), then submits: 300 tiny CPU jobs (history pagination), vecscale/matmul/mlp/nbody (GPU), cpuhash with inputs, a failing GPU job,
a job printing 120 000 log lines (`noisy-training-log`), a job with an HTML name, one with a very long name, a cancelled job, a paused
job, a long-running job, a checkpointing job (with a GPU worker) and 120 queued jobs with mixed priorities (some need more cpu slots
than any worker has). Only the PIDs it started are killed on exit; the temp directory is removed (unless `--keep`).
The Metal worker uses the real GPU: on a shared machine hold your GPU lock while the demo runs.

## Test tooling against a real server

All scripts of `internal/web/ui/test/` take `UI_BASE` (URL) and, for a real server, `UI_TOKEN` (the view token: every browser context
is logged in with `POST /login` first); without `UI_TOKEN` they run against the fixture server as before. Job ids are found
through the API by the names the demo uses (`lib.mjs`, `IDS`). Extra scripts: `preview-real.mjs` (GPU lock!), `flows-real.mjs`
(login/logout/restart/server down; needs `UI_RESTART_CMD`, optional `UI_STOP_CMD`/`UI_START_CMD`), `ops-real.mjs` (limits, stream caps,
stalled clients), `tabs-real.mjs` (server CPU/RSS with 5 tabs), `states-real.mjs` (empty/error/offline screenshots), `guests/logspam`
(a CPU-only guest that prints a lot, used to make real logs). Real-data screenshots: `internal/web/ui/test/screens/real/`
(`SCREENS_SUBDIR=real node screens.mjs all`, then `python3 contact-sheet.py real`).

## Found and fixed

| area | problem | fix |
|---|---|---|
| UI auth | first load of a logged-out browser fired four API calls (401 console errors), the SSE retried forever with 401, "Log out" showed only in the tab that logged in | `GET /api/v1/session` first; login view without API noise; live updates OFF while logged out; Log out from the session state (WEB.md 3.1) |
| UI auth | after a server restart (new signing key) or session expiry nothing sent the user to login: EventSource cannot see a 401, polling used `noRedirect` | SSE error / failed poll triggers a session check, then login view; `sessionLost()` stops live updates |
| UI live | `event: resync` and `event: end` of the stream were ignored | resync refetches every view; end reconnects after 3 s |
| UI live | server down: only a small "disconnected" text, stale numbers looked current | banner "SERVER UNREACHABLE ..." (words, heavy double border, glyph) |
| contract | `attempts[].worker` is a name string + `worker_id`; the UI read `.worker.id` (links to `#/workers/undefined`, axe link-name) | UI accepts both; WEB.md says what the server sends; fixture matches the server |
| contract | `resumed_from_checkpoint` is a seq (0 valid), UI treated it as boolean | shows "yes (checkpoint N)" |
| UI | log timestamps have microseconds on a real server: the time overlapped the stream column | shown as milliseconds |
| UI | `eta.remaining_s` 0 for a job past its estimate showed "0 ms left"; `start_in_s` 0 showed "starts in ~0 ms" | "past its estimate" / "starts imminently (estimate)"; WEB.md note |
| UI | job metrics showed the word `null` | "n/a" |
| UI | preview error text (multi-line WGSL errors) was squashed into one line | `white-space: pre-wrap` |
| UI | empty server: "No workers match." / login label beside the input | "No workers have connected ..."; stacked label |
| fixture | `/api/v1/session` missing, error code `unauthorized` (contract: `unauthenticated`), served the real player instead of the stub once it existed | fixed |

## Verified end to end (details in the final report of the integration run)

Real server + workers + Chrome: keyboard walkthrough, axe (30 view x theme combinations plus empty/error states: zero serious/critical),
mobile checks (390x844, 320x640), 120 000-line log viewer (search, regex, tail, XSS inertness, CSP), login/logout/restart flows,
health display for real workers (OK/WARN numbers, OFFLINE after killing a worker, DRAINING after `gpurun workers drain`), counts and
slot usage equal to `gpurun workers` / `gpurun jobs list`, cursor walks of every table (no duplicates, no gaps), preview of
vecscale/matmul/mlp/nbody/ckptdemo/a CPU guest on the real GPU (outputs, progress, log, Stop in 40 ms), fail-fast text for the failing
job, refusal of a 300 MiB input, 409 text for a garbage-collected package, preview issues only GETs and changes nothing on the server;
COOP/COEP/CSP on every response (including 404s and blobs), `crossOriginIsolated` over http and https; TLS: `__Host-` Secure cookie,
HTTP/2, preview works; `--no-http`; non-loopback plaintext bind refused; request limits; a client that stops reading is dropped
while other requests stay at 4 ms.

## Remaining gaps

* A drain is lost when the server restarts (by design, DIST.md); the dashboard then shows the worker as ONLINE until drained again.
* An unknown path such as `/nope` serves the SPA shell with 200 (hash routing); static assets that do not exist are 404.
* Chromium only was tested; the preview needs WebGPU and a secure context (localhost counts).
