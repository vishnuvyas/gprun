# gpurun live dashboard: contract (WEB.md)

Status: design contract shared by three parallel work streams (A: server HTTP/API, B: dashboard UI,
C: in-browser preview runtime). The owner of a section may refine details but MUST keep this file
up to date in the same commit as any change, and must not break another stream's assumptions
without saying so in the commit message and the final report.

## 1. Goals (from the user)

1. `gpurun serve` also serves a LIVE web page showing the workers: health stats, capacity, counts of
   total succeeded / failed jobs and the current job(s). Clicking a worker opens that worker's job
   history, each job with timing, type and other metrics. Clicking a job shows its log in a
   scrollable, greppable view.
2. The live page also shows a PAGINATED table of the queue contents together with the jobs that are
   currently running. Clicking a job lets the user PREVIEW it in their browser with a play / stop
   button: the job's wasm package runs in the browser using WebGPU.
3. Everything must be easy to read and navigate for a FULLY COLOR-BLIND user (achromatopsia): no
   information may be carried by hue alone (section 6).

## 2. Architecture

* Served by `gpurun serve` from the same process/data as the gRPC services. New flags:
  `--http-addr ADDR` (default `127.0.0.1:8080`), `--no-http`. A non-loopback bind requires TLS
  (the same `--tls-cert/--tls-key` as gRPC) and tokens, mirroring the gRPC rules in DIST.md.
* No JS build step and no npm dependency at build time: the UI is vanilla ES modules + CSS embedded
  with `go:embed` (`internal/web/ui/...`). Third-party JS may be vendored only if small, permissively
  licensed, pinned, and recorded in `internal/web/ui/vendor/README` with version and license.
* Live updates: Server-Sent Events (`/api/v1/stream`) plus a polling fallback. The user can PAUSE
  live updates (essential for reading a table, and for screen readers).
* All API endpoints are read-only GET (no mutation from the web UI in this phase).
* Same-origin only. Responses carry `Cross-Origin-Opener-Policy: same-origin` and
  `Cross-Origin-Embedder-Policy: require-corp` on every page and asset (needed for
  SharedArrayBuffer in the preview runtime), `X-Content-Type-Options: nosniff`, a strict CSP
  (`default-src 'self'; script-src 'self' 'wasm-unsafe-eval'; style-src 'self'; connect-src 'self';
  worker-src 'self' blob:; img-src 'self' data:`; adjust only with a written reason), `Referrer-Policy: no-referrer`.

## 3. Auth

* New token role `view` (read-only) in addition to `submit` and `worker`; `submit` tokens may also
  view; `worker` tokens may not. See internal/rpcauth.
* The browser logs in once with a token on `/login`; the server sets an HttpOnly, SameSite=Strict
  (Secure when TLS) session cookie carrying an HMAC-signed session (random per-server-start key or
  persisted key; expiry 12 h); `/logout` clears it. API clients may instead send
  `Authorization: Bearer <token>`. With `--insecure-no-auth` on loopback no login is needed.
* Never put tokens in URLs. Constant-time comparisons. Failed logins are rate-limited.

## 4. API (JSON, `/api/v1`, UTF-8; times are RFC 3339 UTC strings; durations are float seconds;
sizes are integer bytes; ids are strings). Unknown fields must be ignored by clients; absent
values are `null`. Errors: `{"error":{"code":"not_found","message":"..."}}` with the HTTP status.
Pagination: `?limit=` (default 50, max 500) and opaque `?cursor=`; responses have `next_cursor`
(null at the end) and, for tables, `total` when cheap to compute.

* `GET /api/v1/summary` ->
  `{server:{version,started_at,uptime_s,store:"sqlite|files"}, now,
    counts:{queued,running,paused,succeeded,failed,canceled},
    workers:{total,online,offline,draining}}`
* `GET /api/v1/workers` -> `{items:[Worker]}` where Worker is:
  `{id,name,state:"online|offline|draining",last_seen,connected_since,version,os,arch,
    caps:{cpu_slots,gpus:[{index,name,type:"discrete|integrated|cpu|unknown",memory_bytes}],mem_bytes,labels:{}},
    slots:{cpu_used,cpu_total,gpu_used,gpu_total},
    health:{status:"ok|warn|critical|unknown", reasons:["load 14.2 > 12 cores", ...], sampled_at,
            load1,load5,mem_used_bytes,mem_total_bytes,disk_free_bytes,disk_total_bytes,
            process_rss_bytes,uptime_s,gpu_device_ok:true|false|null},
    totals:{succeeded,failed,canceled},
    current:[{job_id,name,phase:"staging|running|paused|stopping",started_at,progress:0..1|null,eta_s:null|number}]}`
* `GET /api/v1/workers/{id}` -> Worker (same shape) plus `recent_events:[{ts,text}]` (connect/disconnect,
  drain, rejects).
* `GET /api/v1/workers/{id}/jobs?status=&type=&q=&limit=&cursor=` -> `{items:[JobRow],next_cursor,total}`
  newest first; `status` is a comma list of job statuses, `type` is `cpu|gpu`, `q` matches name/package/id.
* `GET /api/v1/jobs?state=queued,running,paused&status=&q=&sort=&limit=&cursor=` -> `{items:[JobRow],next_cursor,total}`
  Default: running first, then queued in scheduling order (queue_position ascending).
* JobRow: `{id,name,package,type:"cpu|gpu",status:"queued|running|paused|succeeded|failed|canceled",
  phase,attempt,priority,queue_position:null|int,queue_reason:null|string,submitted_at,started_at,ended_at,
  queue_wait_s,duration_s,worker:{id,name}|null,exit_code,reason,error,
  cpu_slots,gpu:bool,input_bytes,output_bytes,progress:null|0..1,eta:{remaining_s,start_in_s,basis,confidence}|null,
  checkpoints:int,migrations:int}`
* `GET /api/v1/jobs/{id}` -> `{job:JobRow, spec:{args,params,inputs:[{path,size,source}],limits,requirements},
  attempts:[{attempt,worker,started_at,ended_at,reason,resumed_from_checkpoint,exit_code}],
  metrics:{gpu_seconds,dispatches,bytes_uploaded,bytes_downloaded,peak_memory_bytes,...any known},
  events:[{ts,type,text}] (the job's event stream, capped), preview:{available:bool,reason:null|string}}`
* `GET /api/v1/jobs/{id}/log?from=SEQ&limit=N&q=TEXT&stream=stdout,stderr,log,event&regex=0|1`
  -> `{lines:[{seq,ts,stream,level,text}],next_seq,truncated:bool,total_lines}`; server-side filtering is
  for large logs; the UI also filters client-side over the loaded lines. Lines are capped per
  response; `text` is plain text (UI must never inject it as HTML).
* `GET /api/v1/jobs/{id}/log/stream` -> SSE tail (`event: line` with the same line object, `event: end`).
* `GET /api/v1/stream` -> SSE with `event: summary|worker|job` messages carrying the same objects
  (Worker / JobRow / summary) so the UI can update in place; `retry:` set; heartbeat comment every 15 s.
* Preview support (stream C relies on it): `GET /api/v1/jobs/{id}/preview` ->
  `{package:{url,size,sha256},inputs:[{path,url,size}],args,params,limits:{max_memory_pages,...},
    abi_version:1,notes:[...]}`; `GET /blobs/{digest}` serves any blob referenced by a job the user may view,
  with `Range` support, `Content-Length`, immutable caching (`ETag` = digest). The package is the tar
  produced by `gpurun pack` (wasm + manifest + shaders). Large inputs are listed but the browser decides
  whether to fetch them (the runtime enforces a size cap, default 256 MiB total).
* `GET /healthz` (no auth) -> 200 `ok` for liveness probes.

## 5. Pages (stream B)

Routes (hash-based single page app is fine; every view must also work with a hard reload and have
a meaningful `<title>`): `#/` dashboard (summary strip + workers + queue), `#/workers/{id}` worker with
job history, `#/jobs` full queue/running table, `#/jobs/{id}` job detail (metrics, attempts,
events, log viewer, preview panel), `#/login`.

* Workers view: one row/card per worker: name, STATE as a word, health status as a word + shape,
  capacity bars with numbers (cpu used/total, gpu used/total, memory, disk), totals succeeded / failed /
  canceled, current job(s) (name, phase, progress, ETA). Sortable and filterable. Click/Enter opens the worker.
* Worker page: header like the card, then the paginated job history table (time started, duration,
  queue wait, type, status, name, exit code/reason, input/output bytes, slots/GPU), filters (status, type,
  text). Clicking a row opens the job.
* Queue/running table: paginated (page size selectable), sorting, filter by status/type/text, columns as
  JobRow (position, name, status, priority, worker, submitted, wait/ETA, slots/gpu). Running jobs are
  shown first; queued in scheduling order with the queue reason on demand (not only in a tooltip).
* Job page: metrics, attempts, events, the LOG VIEWER, and the PREVIEW panel (play / stop).
* Log viewer: virtualised scrolling (large logs), line numbers, stream label as text, timestamps toggle,
  wrap toggle, follow-tail toggle, in-viewer search with match count and next/previous match (grep-like:
  plain / case / regex modes, plus a 'show only matching lines' filter with context lines), copy and download,
  stable even while live lines arrive (does not jump while the user is reading).

## 6. Accessibility: fully color-blind (achromatopsia) and general (applies to every stream)

Hard requirements (testable):
1. NO information encoded by hue alone. Every status, health level, severity, selection, focus, match
   highlight and chart series has a TEXT label and/or a distinct SHAPE/icon glyph/pattern, and is
   distinguishable in a pure grayscale rendering. Status vocabulary (always the word, never only an icon):
   `OK / WARN / CRITICAL / UNKNOWN`, `ONLINE / OFFLINE / DRAINING`, `QUEUED / RUNNING / PAUSED / SUCCEEDED /
   FAILED / CANCELED`. Pair each with a different glyph silhouette (e.g. filled circle, triangle, square with X,
   diamond, hollow circle) plus a distinct row/badge treatment (border style: solid / dashed / double / thick),
   not color.
2. Contrast: normal text >= 7:1 (WCAG AAA), large text and UI component boundaries/glyphs >= 4.5:1,
   focus indicators >= 3:1 against both adjacent colors and at least 3 px thick, in light AND dark themes
   and in forced-colors / prefers-contrast: more. Provide a theme switch (system / light / dark / high contrast)
   persisted in localStorage. The palette may use hue for decoration but every pair of status colors must
   also differ in LIGHTNESS by >= 3:1 contrast ratio between each other, so they are distinct in grayscale.
3. Keyboard: everything operable by keyboard with a visible focus indicator, logical tab order, skip links
   ('Skip to workers', 'Skip to queue', 'Skip to log'), no keyboard traps, shortcuts documented on a help dialog
   (`?`) and disable-able; `/` focuses search; arrow keys move within tables where it helps but plain Tab must work.
4. Semantics: real `<table>` with `<caption>`, `<th scope>`, `aria-sort`; landmarks (header/nav/main); one `<h1>`
   per view; headings in order; buttons are `<button>`, links are `<a href>`; dialogs use `<dialog>` or proper
   roles; state changes announced via a single polite `aria-live` region, rate-limited, never announcing every
   row refresh; live updates can be paused (button with `aria-pressed`), and are paused automatically while
   a table row or the log has focus/selection interaction.
5. Text-first: sizes use rem, support 200% zoom and 400% reflow (320 px wide) without horizontal scrolling of
   page chrome; respect `prefers-reduced-motion` (no animation needed); relative timestamps always have the
   absolute time available (`<time datetime>` + title/visible toggle); numbers formatted with units in text.
6. Charts/gauges (capacity bars, progress): always printed numbers ('6 / 16 cores, 38 %'); bars use a
   luminance-contrasting fill plus a pattern or tick marks; no legend that depends on color.
7. Verification each stream must do and record in its report: (a) render key pages in headless Chrome under
   (i) normal, (ii) grayscale (`filter: grayscale(1)` or Chrome's `--force-color-profile`/emulated vision
   deficiency 'achromatopsia' via DevTools protocol `Emulation.setEmulatedVisionDeficiency`) and confirm
   every status is still unambiguous by reading the screenshots; (b) an automated pass with axe-core (vendor
   it only for tests under a test-only directory, or install it in a scratch dir) with zero serious/critical
   violations; (c) a keyboard-only walkthrough script (Playwright or CDP) that reaches workers, a worker's job
   history, the queue page 2, a job, the log search and the preview play/stop; (d) a computed-contrast check of
   the CSS custom properties for every foreground/background pair used (script in `internal/web/ui/test/`).

## 7. Preview runtime (stream C)

* Runs the job's package IN THE BROWSER: a wasm guest (Go wasip1 or Rust wasi) importing our `gpu` ABI
  (SPEC.md; internal/abi) and WASI preview1. The runtime implements the `gpu` module over WebGPU
  (WGSL is native there) and a WASI shim over an in-memory filesystem (/pkg, /in, /out, /tmp, /ckpt,
  /job/spec.json, /node/info.json as in DIST.md section 2). Behavior must match the native host where it
  matters: fail-fast on any GPU error (guest stops, error shown), errno values, `heartbeat`, `log`,
  `control_poll` (always 0 in preview), `checkpoint_commit` returns the 'not enabled' errno.
* The guest ABI is SYNCHRONOUS (buffer_read, sync block) while WebGPU is asynchronous: run the guest in a
  Web Worker and let it block with `Atomics.wait` on a SharedArrayBuffer while a second thread (another worker
  or the page) executes the async WebGPU work and signals completion (needs the COOP/COEP headers above);
  evaluate JSPI (`WebAssembly.Suspending`) as an optional faster path where available, with feature
  detection; no other fallback is required, but when unsupported (no WebGPU, no SAB, insecure context) the
  panel must say exactly why, in text.
* Controls: Play (fetch package + inputs, instantiate, run), Stop (terminate the workers, destroy the
  GPU device and buffers, release memory), status text, elapsed time, progress from `heartbeat(step,total)`,
  the guest's stdout/stderr/log lines in a log pane (same viewer component as the job log), outputs listed
  from /out with download links (kept in memory; never uploaded: preview never changes server state and never
  affects the real job).
* Limits and safety: total input fetch cap (default 256 MiB; refuse with a clear message and offer 'run with
  first N MiB' ONLY if the guest can tolerate it, otherwise just refuse), memory cap from the manifest limits,
  wall-clock watchdog parity (guest heartbeat required within the package's limit or the preview stops),
  and a visible 'This runs on YOUR machine' notice. The guest only gets the `gpu` + WASI imports (no
  network, no DOM, no cookies); the runtime must not expose any other capability.
* Requested WebGPU limits: ask the adapter for its maximum `maxStorageBufferBindingSize`,
  `maxBufferSize`, `maxComputeWorkgroupStorageSize` etc. as needed by the package manifest; surface a clear
  error if the device cannot satisfy a shader/buffer.

### 7.1 As built (stream C)

Code: `internal/web/ui/preview/` (dependency-free ES modules; tests, test server and fixtures under `preview/test/`, see
`preview/test/README.md`). Stream B only needs `import { PreviewPlayer } from './preview/player.js'` (same constructor and
methods as above; states `idle|loading|running|stopping|stopped|finished|failed`). Details B and A rely on:

* (stream C) **Serving**: all of `preview/*.js` (not `test/`) must be served same-origin with a JavaScript MIME type and the
  COOP/COEP headers of section 2; the page, the module workers (`gpu-worker.js`, `guest-worker.js`) and every fetch must be
  same-origin. The CSP of section 2 is sufficient (`script-src 'self' 'wasm-unsafe-eval'` covers `WebAssembly.compile` in the
  workers, `worker-src 'self'` the two workers). Output downloads are `blob:` URLs meant for `<a href download>` (a `fetch()` of a
  `blob:` URL is blocked by `connect-src 'self'`, a plain download link is not). Blob URLs are revoked on the next `play()` and on `destroy()`.
* (stream C) **Preview description**: `package.sha256` is required (hex, optional `sha256:` prefix) and is verified with
  SubtleCrypto before anything runs; `package.url` and every `inputs[].url` must be same-origin and are fetched with the session
  cookie; `args` are the job's extra arguments appended after `manifest.args` (guest `argv` = `[manifest.name, ...manifest.args, ...args]`);
  non-zero numbers in `limits` override the manifest's limits of the same name (`max_memory_pages`, `heartbeat_timeout_seconds`,
  `timeout_seconds`); `notes[]` are shown as `event` log lines. Caps: inputs 256 MiB in total (refused up front from the declared sizes
  and again while streaming), package 256 MiB.
* (stream C) **Log lines** delivered to `onLog`: `stream` is `stdout`, `stderr` (line-buffered, 8 KiB per line, 32 MiB / 200k lines in
  total), `log` (the guest's `gpu.log`, `level` debug|info|warn|error, JSON fields appended to the text) or `event` (runtime messages,
  prefixed `[preview]`); `seq` restarts at 1 on every `play()`.
* (stream C) **Outputs** (`onOutputs`) are offered once, when the guest ends on its own (exit 0, non-zero exit, trap or GPU error);
  a Stop terminates the workers, so a stopped preview has no outputs. Nothing is ever sent to the server.
* (stream C) **Threads**: page (fetch, sha256, unpack, watchdog, callbacks) + guest worker (the wasm guest, blocks in `Atomics.wait`)
  + GPU worker (WebGPU) sharing one SharedArrayBuffer: a 32 MiB command ring (dispatch, buffer_create/write/destroy are
  fire-and-forget; shader_create, pipeline_create, buffer_read, sync and the first use of every distinct dispatch are request/response).
  A package whose wasm does not import the `gpu` module (e.g. `cpuhash`) gets no GPU worker and no watchdog, as natively.
  `capabilities()` is strict: it requires WebGPU even for such packages.
* (stream C) **Differences from the native host that matter** (measured, see test README): a GPU error found by WebGPU error scopes
  may be reported by a later call (`sync`, `buffer_read`, the end of the run) instead of the call that caused it, except that the first
  use of each distinct (pipeline, bindings) is validated synchronously; the browser's Tint compiler is stricter than naga for
  uniform control flow (a `workgroupBarrier()` after a thread-dependent early `return` or inside a thread-dependent branch is an
  error), for atomics (need `read_write` storage) and for device limits (this machine: 10 storage buffers per stage, 32 KiB
  workgroup memory). Packages that compile natively can therefore fail in the browser with the compiler's exact message; the
  message includes the device limits.
* (stream C) JSPI: available in Chrome 159 (`WebAssembly.Suspending/promising`) and works with a Go wasip1 guest, but it is not
  used: the ring design pipelines the guest and the GPU on two threads (measured 0.3 us per recorded dispatch) and the page needs COOP/COEP
  for the rest of the dashboard anyway; see the test README for numbers.

## 8. Testing expectations (all streams)

* Go tests for everything server-side; `-race` clean. UI/preview verified in headless Chrome (Playwright or CDP;
  system Chrome or a scratch-dir Playwright install; WebGPU on macOS needs flags such as
  `--enable-unsafe-webgpu --enable-features=Vulkan,UseSkiaRenderer --use-angle=metal`; find what works and record
  the exact command in `internal/web/ui/test/README`). Machine's GPU is shared: follow the GPU lock protocol
  (mkdir bench/.gpu-lock) for any run that uses WebGPU/Metal.
* No real secrets in tests; tokens in tests are random.
