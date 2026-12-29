# gpurun distributed mode — design contract

Read SPEC.md first (package format, guest ABI, fail-fast, liveness watchdog, run log). This file adds
the gRPC client/server layer. The wire protocol is `proto/gpurun.proto` (generated into `internal/pb`;
regenerate with `proto/gen.sh`; do not hand-edit generated files).

Single binary, new subcommands (all in `cmd/gpurun`):

| command | role |
|---|---|
| `gpurun serve` | **server**: job queue, worker registry, scheduler, blob store, job/event persistence |
| `gpurun client` | **worker**: dials the server, announces capabilities, runs offered jobs |
| `gpurun submit` / `jobs` / `workers` | **submitter** CLI against the server |
| `gpurun run` (existing) | local run; gains `--in/--out/--param` so the same guest filesystem works locally |

## 1. Flows

**Worker session** (`Coordinator.Session`, one bidirectional stream, the worker dials out):
1. worker -> `Hello{worker_id, name, caps, running[], unacked_results[]}`; server -> `Welcome{session_id,
   status_interval_s}` or `Reject{reason, retry_after_s}` (bad token, duplicate live session for the same
   worker_id, draining ...). A second Hello for a worker_id with a live session replaces the old session
   (the old stream is closed with `ABORTED`): a crashed worker must be able to reconnect immediately.
2. worker -> `Status{available, running_jobs, load1}` every `status_interval_s` (default 15 s). The server
   treats a worker as lost after 3 missed intervals with no message at all. gRPC keepalive (client pings
   every 30 s, `PermitWithoutStream`) is also on.
3. server -> `JobOffer{job_id, attempt, spec}` only when the worker has a free slot and satisfies the
   requirements. worker -> `JobAck{accepted}` (reject if no longer able: busy, low disk, unknown ABI ...).
4. accepted: the worker fetches every missing blob (package + inputs) with `Blobs.Get` (resumable, parallel up
   to 4, verified), prepares the guest filesystem, and sends `JobState{PHASE_STAGING}` then
   `JobState{PHASE_RUNNING}` when the guest starts, `JobState{PHASE_UPLOADING}` when it ends.
5. live: `JobEvent{job_id, attempt, seq, json}` for every run-log event (the runner's `events.Recorder`
   `SetSink` tap): lifecycle, host/guest heartbeats, guest logs, guest stdout/stderr lines, stalls.
6. done: the worker uploads every output blob with `Blobs.Put` (skipping ones `Blobs.Has` says exist), then
   sends `JobResult`. server -> `ResultAck{accepted}`; `accepted=false, missing_digests` means re-upload and
   resend. Until acked, the worker keeps the result (and output blobs) spooled on disk.
7. server -> `Cancel{job_id, attempt, reason}`: the worker cancels the run (graceful: the runner's context),
   uploads whatever is in /out, and sends `JobResult{reason:"canceled", outputs_partial:true}`.
8. server -> `Drain`: finish running jobs, accept none, disconnect. worker -> `Goodbye` on shutdown
   (SIGINT/SIGTERM): stop accepting, cancel running jobs gracefully unless `--finish-jobs`, flush results.

**Blobs** are content-addressed (`sha256:<hex>`), immutable, deduplicated. Packages, inputs and outputs are all
blobs; a worker keeps a local LRU cache (`<work-dir>/blobs`, default cap 20 GiB, never evicting blobs used by
a running job). The server has one store under `<data-dir>/blobs`. Submitters upload with `Blobs.Put` before
`Jobs.Submit`; `Has` first to skip what the server has.

**Job status** (server): `QUEUED -> OFFERED -> STAGING -> RUNNING -> UPLOADING -> SUCCEEDED | FAILED | CANCELED`.
- A `JobAck{accepted=false}` returns the job to QUEUED, excluding that worker for this attempt number's
  remaining offers for a short time (default 30 s); the attempt counter is not consumed.
- Terminal status from `JobResult`: exit_code 0 and reason `ok` -> SUCCEEDED; reason `canceled` -> CANCELED;
  anything else -> FAILED (reason is the runner's: guest_exit, guest_trap, timeout, heartbeat_timeout, gpu_error,
  output_limit, host_error, ...). A job's `exit_code`, `reason`, `error`, `outputs` are copied into JobInfo.
- Worker session lost while OFFERED/STAGING: back to QUEUED, attempt not consumed.
- Worker session lost while RUNNING/UPLOADING: the job stays RUNNING ("orphaned") for `reconnect_grace`
  (default 15 min). If the same worker_id reconnects and lists the job in `Hello.running`, it is reattached;
  results for finished-while-away jobs arrive via `unacked_results`/resent `JobResult`. If the grace expires,
  or the worker reconnects without the job, the attempt is abandoned: `attempts++`; if `attempts <
  max_attempts` (spec value, else server default 3) the job is re-QUEUED, otherwise FAILED with reason
  `worker_lost`. A late result for an abandoned attempt is acked (accepted=true) and discarded.
- `Jobs.Cancel`: QUEUED -> CANCELED at once; otherwise send `Cancel` to the worker, status becomes CANCELED when
  its result arrives (or after the reconnect grace if the worker is gone).
- Scheduling: FIFO by submit time among jobs that fit; a worker is picked by best fit (prefer CPU-only
  workers for non-GPU jobs, then most free memory). Requirements: `gpu` (worker has caps.gpu), memory/cpu/gpu
  buffer/abi minimums vs the worker's last announced `available`/`caps`, `worker` pin (name or id), label
  equality. `max_concurrent_jobs` slots per worker (default 1: the GPU is shared).
- The server persists everything needed to survive a restart under `<data-dir>`: job table (atomic JSON
  snapshot or per-job `job.json`), per-job event log, blobs. On start, QUEUED jobs stay queued; jobs that were
  OFFERED/STAGING go back to QUEUED; RUNNING/UPLOADING become orphaned with a fresh grace period.
- Retention: finished jobs (and their event logs) older than `--keep-weeks` (default 12; 0 = forever) are
  deleted, then blobs not referenced by any retained job and unused for 7 days are GC'd.

**Events**: the server wraps each worker `JobEvent` (and its own `{"type":"job_state",...}` events) with a
per-job gapless `seq` starting at 1, persists them, and fans them out to `Jobs.Watch` subscribers (replay
`seq > from_seq`, then live until terminal). Workers send events through a bounded non-blocking queue: under
backpressure they drop the newest non-lifecycle events and report `events_dropped` in the result; a slow
network must never stall a job. (The worker still writes its normal local run log per job.)

## 2. Guest virtual filesystem

The guest sees exactly these mounts (WASI preopens), same for remote jobs and local `gpurun run`:

| path | mode | content |
|---|---|---|
| `/pkg` | ro | the package tar's files (as today) |
| `/in` | ro | the job's input files, laid out by `InputFile.path` (real files, hardlinked/copied from the blob cache; local mode: an existing directory) |
| `/out` | rw | results. Everything under it when the job ends (any outcome) is collected and uploaded, path relative to `/out`. Regular files only: symlinks/specials fail the job (`output_limit`-style host_error). |
| `/tmp` | rw | scratch, discarded |
| `/job/spec.json` | ro, synthesized | `vfs.JobDoc`: job_id, name, attempt, args, params, labels, submitter, limits, inputs[] |
| `/node/info.json` | ro, synthesized | `vfs.NodeDoc`: worker name, hostname, os, arch, cpu_cores, memory, gpu{}, abi_version, version, labels |

Nothing else of the host is visible. Output limits: `max_output_bytes` (JobLimits, else server default 4 GiB)
and 100 000 files; the worker polls `/out` size every 5 s and cancels the run with reason `output_limit` when
exceeded; collection enforces the same limits.

Inputs are staged completely before the guest starts (no lazy fetch in v1).

## 3. Security

- Tokens: server `--worker-token-file`, `--submit-token-file` (or `GPURUN_WORKER_TOKEN`/`GPURUN_SUBMIT_TOKEN`;
  a single `--token-file` sets both). Sent as `authorization: Bearer <token>` metadata. Constant-time compare.
  Coordinator requires the worker role, Jobs the submit role, Blobs either. No token configured = refuse to
  start unless `--insecure-no-auth` (loopback listeners only).
- TLS: server `--tls-cert/--tls-key`; client/submit `--tls-ca FILE` (trust a private CA) or the system roots,
  `--tls-server-name`. Plaintext requires explicit `--insecure` on clients (and the server refuses to
  serve plaintext on a non-loopback address unless `--allow-plaintext`). Per-RPC token credentials require
  transport security unless `--insecure`.
- Workers run untrusted-ish wasm exactly as today (wazero sandbox, fail-fast, watchdog). The server never
  executes guest code. Reject `..`/absolute/NUL paths in InputFile.path and OutputFile.path everywhere.

## 4. CLI

```
gpurun serve   --listen :7070 --data-dir DIR [--worker-token-file F] [--submit-token-file F | --token-file F]
               [--tls-cert F --tls-key F] [--keep-weeks 12] [--reconnect-grace 15m] [--max-attempts 3]
gpurun client  --server HOST:PORT [--token-file F | GPURUN_TOKEN] [--name N] [--work-dir DIR]
               [--max-jobs 1] [--label k=v]... [--cache-size 20GiB] [--tls-ca F] [--insecure] [--allow-sleep]
               [--finish-jobs] [--no-gpu]
gpurun submit  --server HOST:PORT [--token-file F] PKG.tar [-- args...]
               [--input GUESTPATH=LOCALFILE]... [--input-dir DIR] [--param k=v]... [--name N] [--label k=v]...
               [--require-gpu] [--worker NAME] [--timeout S] [--heartbeat-timeout S] [--max-output SIZE]
               [--wait] [--follow] [--out DIR]
gpurun jobs    --server ... list [--status S,..] | get ID | watch ID [--from SEQ] | cancel ID | fetch ID --out DIR
gpurun workers --server ...
gpurun run     PKG.tar [--in DIR] [--out DIR] [--param k=v]... [existing flags] [-- args]
```
`--server` and the token default from `GPURUN_SERVER` / `GPURUN_TOKEN`. `submit --wait` streams the job's events
(guest stdout/stderr lines printed as-is, other events summarized), then downloads outputs to `--out`, and exits
with the job's exit code (125/70/124 pass through as in SPEC.md; `canceled` -> 130; worker lost -> 1).

## 5. Package / file ownership

| path | owner |
|---|---|
| `proto/`, `internal/pb/`, `DIST.md`, `SPEC.md`, `internal/runner/`, `internal/events/`, `internal/abi/`, `internal/pkg/`, `go.mod` | lead (do not edit; report needed changes) |
| `internal/blobs/` | agent `blobs` |
| `internal/vfs/`, `internal/node/`, and `internal/gpu/*` Info-related only if broken | agent `vfs-node` |
| `internal/server/`, `internal/rpcauth/server.go` | agent `server` |
| `internal/client/`, `internal/rpcauth/client.go` | agent `client` |
| `internal/submit/`, `cmd/gpurun/*` (new subcommands, `run --in/--out/--param`) | agent `cli` |

`go.mod` already has grpc and protobuf; do NOT run `go get`/`go mod tidy` (concurrent edits). If you truly need
another module, stop and report it.

Each package has a compiling `api.go` (interfaces, types, documented signatures) written by the lead, plus
`stub.go` with placeholder implementations returning errors. The owner replaces `stub.go` with the real code
(delete the stub) and may extend the API additively; changing or removing an existing exported signature needs
the lead. Other agents code against `api.go` and may use the stubs' signatures before the real ones land (poll
`ls` for the owner's files; do not edit them). Tests in your package must not depend on another agent's
unfinished work: use small in-test fakes behind the interfaces, then (when the real thing lands) add an
integration test that uses it.

## 6. Environment notes

- macOS arm64, Go 1.27. The Bash sandbox blocks module downloads and GPU access: run GPU tests, `go test`
  that touches the GPU or the network stack on non-loopback, and anything needing `caffeinate`/Metal with
  `dangerouslyDisableSandbox: true`. Loopback gRPC and `bufconn` work in either mode (try the sandbox first).
  Set `GOCACHE=$TMPDIR/gocache`. `$TMPDIR` is not shared between sandboxed and unsandboxed runs: build and
  run in the same command.
- Real GPU: `gpu.NewWGPU()` works unsandboxed; `gpu.NewFake()` for everything else. Demo guests are in
  `guest/dist/*` (built; rebuild with `guest/examples/<n>/build.sh`) and `rustguest/pkg`; `gpurun pack DIR OUT.tar`.
- Format with gofmt, keep `go vet ./...` clean (build only your packages while others are mid-edit).
- Keep tests fast (< 30 s per package) and deterministic; use `t.TempDir()`, ephemeral loopback ports.

## 7. As built (deviations and additions to the contract above)

Quick start (all on one machine; every command takes `-h`):
```
gpurun serve  --listen 127.0.0.1:7070 --data-dir ./srv --worker-token-file wtok --submit-token-file stok
gpurun client --server 127.0.0.1:7070 --token-file wtok --insecure            # a worker; add --name, --label
gpurun submit --server 127.0.0.1:7070 --token-file stok --insecure pkg.tar \
              --input vec.f32=./vec.f32 --param factor=3 --wait --out ./results
gpurun jobs   --server ... list | get ID | watch ID | cancel ID | fetch ID --out DIR ;  gpurun workers --server ...
```
Remote servers use `--tls-cert/--tls-key` on `serve` and `--tls-ca CA.pem` on clients instead of `--insecure`.

- **Attempt numbers.** `JobOffer.attempt` is an offer id, 1-based. It stays the same after a reject and is bumped
  whenever the job is re-queued because a worker session was lost (including while OFFERED/STAGING), so a stale
  worker's results are distinguishable. The `max_attempts` budget is consumed only when a RUNNING/UPLOADING attempt
  is abandoned. `JobInfo.attempts` is the attempt number of the most recent offer.
- **Worker shutdown.** A worker that shuts down cancels its jobs gracefully and reports reason `worker_shutdown`
  (exit 130, partial outputs). The server treats it as `worker_lost` (acks, discards the partial outputs, consumes the
  attempt budget, re-queues; FAILED `worker_lost` when exhausted; CANCELED if a user cancel was pending).
- **Goodbye.** The worker sends Goodbye but keeps the stream open to deliver results and read acks; the server marks it
  draining (no new offers) and keeps reading until the worker closes. After Goodbye the worker does not reconnect once it
  has no jobs or unacked results. The server never sends Drain in v1.
- **Results can be duplicated** (after reconnects, after `accepted=false`); the server re-acks idempotently. The worker
  sends a result only after the job's events drained (or after 5 s).
- **Slots.** The server holds a worker slot until the result is acked; the worker counts a job from accept until the
  result is sent.
- **Events.** Event log per job: `jobs/<id>/events.dat` + fixed-width `events.idx`, O(1) seek to any seq. Server job
  events are `{"type":"job_state","status","worker","attempt","reason","time"}` (terminal ones add exit_code,
  events_dropped), including same-status ones such as "worker reattached".
- **Blob GC.** The server tracks blob last-use itself (`<data-dir>/state/bloblast.json`); only blobs it has recorded,
  unreferenced by retained jobs and idle > 7 days, are removed.
- **Guest filesystem.** `/in`, `/out`, `/tmp`, `/job/spec.json`, `/node/info.json` exist for every run, local runs
  included (`gpurun run --in/--out/--param`). wazero lets a guest create a *relative* symlink in `/out`; collection rejects
  symlinks, which fails the job with `host_error`. In local mode `/job/spec.json` lists the real files under `--in`.
- **GPU sharing.** One GPU device is shared by all concurrent jobs on a worker; the worker serializes GPU calls with a
  mutex (the Device contract is single-goroutine). `MaxJobs > 1` therefore overlaps CPU work, not GPU work.
- **CPU-only workers** (`--no-gpu` or no usable GPU) have no `gpu` wasm module: guests that import it (even only
  `heartbeat`) trap at instantiation, and the watchdog is off.
- **Not covered by v1:** lazy fetch of `/in` from the server, TLS client certificates (token auth only), per-job
  GPU time accounting, resuming uploads that failed mid-stream (downloads resume), multiple servers/HA.
