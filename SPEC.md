# gpurun — design contract (v0)

A single static Go binary, `gpurun`, runs a **package**: a wasm module plus WGSL shaders.
The wasm calls a small custom GPU ABI; the host executes it on Metal via wgpu-native.
For the author's own use (ML models, physics sims). Trusted packages; no hostile-code hardening in v0.

## Layout

```
gpurun/
  go.mod                      module gpurun
  SPEC.md                     this file
  cmd/gpurun/main.go          CLI                      (agent: pkg-cli)
  internal/gpu/api.go         Device interface, Errno  (FIXED — do not change without telling the lead)
  internal/gpu/wgpu.go ...    wgpu-native impl         (agent: gpu-backend)
  internal/gpu/fake.go        in-memory fake Device     (agent: abi-host)
  internal/abi/               wazero host module "gpu"  (agent: abi-host)
  internal/pkg/               package read/write/fs     (agent: pkg-cli)
  guest/                      guest-side Go package + examples, built GOOS=wasip1 GOARCH=wasm (agent: guest-examples)
```

Each agent owns ONLY its listed paths. Do not edit another agent's files; if you need a change to the
contract, stop and report it instead.

## Toolchain notes (this machine)

- Go 1.27, macOS arm64, Apple M4. clang present.
- GPU access and Go module downloads FAIL inside the Bash sandbox. Run `go get` and anything that touches
  the GPU or TLS with `dangerouslyDisableSandbox: true`. Set `GOCACHE=$TMPDIR/gocache` for sandboxed builds.
- Known-good wgpu binding: `github.com/cogentcore/webgpu v0.23.0` (package `wgpu`). A working reference
  program is in `/Users/Vishnu/programs/misc/cambia_analysis/go_wgpu_matmul/main.go` — read it.
  Quirks: release the compute pass (`pass.Release()`) BEFORE `Finish`/`Submit`; `MapAsync` needs a
  following `device.Poll(true, nil)`; wgpu handles need `Release()`.
- Wasm runtime: `github.com/tetratelabs/wazero` (pure Go; WASI preview1 via its `wasi_snapshot_preview1` package).
- Guest language: Go compiled with `GOOS=wasip1 GOARCH=wasm`, using `//go:wasmimport gpu <name>`.

## Guest ABI — wasm import module `"gpu"`

wasm32. All handles are `i32`, `0` = invalid/none. Pointers are `i32` offsets into guest linear memory.
64-bit values are `i64`. Every function returning `errno` returns `0` on success.

| import | params → results | notes |
|---|---|---|
| `buffer_create` | `(size i64, usage i32) → handle i32` | 0 on failure. usage bit0 (`1`) = uniform; otherwise storage. All buffers are also copy src/dst. Size rounded up to multiple of 4 internally; reads/writes use the requested size. |
| `buffer_write` | `(buf i32, offset i64, ptr i32, len i32) → errno i32` | Flushes pending dispatches first, then uploads. |
| `buffer_read` | `(buf i32, offset i64, ptr i32, len i32) → errno i32` | Flushes pending dispatches, **blocks** until data is copied into guest memory. |
| `buffer_destroy` | `(buf i32) → errno i32` | |
| `shader_create` | `(src_ptr i32, src_len i32) → handle i32` | WGSL text. 0 on failure; see `last_error`. |
| `pipeline_create` | `(shader i32, entry_ptr i32, entry_len i32) → handle i32` | Compute pipeline, auto layout, entry point name. 0 on failure. |
| `dispatch` | `(pipeline i32, binds_ptr i32, binds_len i32, x i32, y i32, z i32) → errno i32` | `binds_ptr` → array of `binds_len` structs `{slot u32, buffer u32}` (8 bytes each, little-endian), all `@group(0)`. Records one compute pass into the pending command encoder; does NOT wait for completion (the backend may submit the recorded work early, in chunks, but never reorders it). Bind groups may be cached by (pipeline, binds). |
| `sync` | `() → errno i32` | Submit pending work and block until the GPU is idle. |
| `log` | `(level i32, msg_ptr i32, msg_len i32, fields_ptr i32, fields_len i32) → errno i32` | Structured log. `level`: 0 debug, 1 info, 2 warn, 3 error (out of range clamps). `fields` = optional JSON **object** text formatted by the guest (`fields_len` 0 = none); non-object/invalid text is kept as a JSON string and flagged `fields_invalid`. Message is cut to 8 KiB (`truncated`), fields over 64 KiB are dropped (`truncated`). Bad pointers → errno 2 (fatal under fail-fast). |
| `heartbeat` | `(step i64, total i64) → errno i32` | Progress report (`total` 0 = unknown). Cheap; call freely. |
| `control_poll` | `() → flags i32` | Host-to-guest signals, a bitmask: `1` PAUSE_REQUESTED, `2` CHECKPOINT_REQUESTED, `4` STOP_REQUESTED. Never blocks (even while paused). See "Control, pause and checkpoints". |
| `checkpoint_commit` | `(step i64, meta_ptr i32, meta_len i32) → errno i32` | Snapshot `/ckpt` into an immutable checkpoint. `meta` is optional JSON (at most 64 KiB; `meta_len` 0 = none). Failures return an errno and a `last_error` text but never stop the guest. |
| `last_error` | `(ptr i32, cap i32) → n i32` | Copies the last error message (UTF-8, truncated to `cap`) into guest memory; returns bytes written. |

Ordering rule: operations take effect in call order. Any call other than `dispatch` first submits all
pending recorded dispatches (so writes/reads/destroys never reorder against earlier dispatches).

Errno values: `0` OK, `1` invalid handle, `2` out of range / bad pointer, `3` validation or compile error,
`4` device/driver error, `5` other, and for `checkpoint_commit` only: `6` checkpointing is not enabled for this
run, `7` `/ckpt` is larger than the checkpoint size limit, `8` storing the checkpoint failed. Errnos 6-8 are never
fatal, not even under fail-fast. `control_poll` and `checkpoint_commit` were added without changing the ABI version
(new imports on the same module are additive; an old guest never imports them, and an old host that lacks them fails a
guest that does at instantiation).

## Timeout and long runs

Jobs are expected to run for hours, so by default there is **no overall wall-clock limit**: the liveness
watchdog (next section) is what stops a stuck guest. `limits.timeout_seconds` is an optional cap on total
run time (compilation included); 0 or absent means unlimited. When set, expiry cancels the run at the next wasm
safe point and `gpurun` exits 124; a guest blocked inside a host call is not interrupted until that call
returns, which is why the watchdog has a forced-exit stage. A guest that keeps submitting real GPU work (or
heartbeating) is never stopped by the watchdog, by design; only the optional cap bounds it.

Time spent **paused** does not count against `limits.timeout_seconds` (see "Control, pause and checkpoints").

Hours-long-run details:
- Liveness timestamps use Go's monotonic clock, so wall-clock jumps (NTP steps, sleep/wake) cannot look like a stall.
- On macOS `gpurun run` holds `caffeinate -i -m -s -w <pid>` for the life of the run so an idle Mac does not
  sleep under the job (it exits with gpurun, even on SIGKILL); `--allow-sleep` opts out. It cannot stop a forced
  sleep such as closing a laptop lid outside clamshell mode. `run_start.sleep_prevented` records whether it was held.
- The event log grows slowly: one host heartbeat per minute, one guest-heartbeat event per 10 s at most, plus
  whatever the guest logs/prints (capped; see Run log).

## Control, pause and checkpoints

(The distributed side is DIST.md section 14; this is the guest contract.)

**Why cooperative.** A wasm instance cannot be snapshotted generically: a guest's execution state is its wasm call stack
and registers, which wazero 1.12 neither exposes nor restores (`experimental.Snapshotter` is an in-memory setjmp for a
host function inside one call stack, not a serializable state; memory and mutable globals can be read, but not the
stack), and a GPU guest's buffers live in the host. So the *guest* decides what its state is, writes it to `/ckpt`,
commits it, and on a restart reads it back.

- **`/ckpt`** is a read-write guest directory like `/out` (not collected as a result). On a fresh start it is empty; on
  a resume it holds, as plain copies, the files of the checkpoint being resumed. Its size limit is
  `limits.max_checkpoint_bytes` (manifest; default 1 GiB; a job spec can override it); `checkpoint_commit` fails with
  errno 7 above it.
- **`checkpoint_commit(step, meta)`** copies every regular file under `/ckpt` (a copy, never a hardlink: the guest may
  keep modifying its files), hashes them into content-addressed blobs, and then records a manifest (`checkpoint_id`,
  `job_id`, `attempt`, `seq`, `step`, `meta`, `created_at`, `files[{path,digest,size}]`, `total_size`). It returns when
  that is durable on the host. It is all-or-nothing: the manifest is written last by an atomic rename, so a failure or crash
  leaves the previous checkpoint intact. `seq` is assigned by the host (1, 2, ...; it keeps growing after a resume);
  `step` is the guest's own progress counter. Close or flush files before committing: the host copies what is on disk.
  Symlinks and special files in `/ckpt` are an error.
- **`control_poll()`** returns the flags. `PAUSE_REQUESTED` is set from the request until the pause is lifted.
  `CHECKPOINT_REQUESTED` is set by a user request or by `submit --checkpoint-every` and stays set until the next
  successful `checkpoint_commit`: take a checkpoint at the next safe point. `STOP_REQUESTED` is never cleared: finish
  the step, checkpoint and exit with **75** (EX_TEMPFAIL, "stopped for migration/eviction"; the run log's `reason` is
  `stopped`).
- **`/job/spec.json`** gains `checkpoint` (`max_bytes`, `min_interval_seconds`, `every_seconds`; present when the package
  supports checkpoints) and, when the attempt starts from a checkpoint, `resume: {checkpoint_id, seq, step, meta}`.
- The manifest declares support: `"checkpoint": {"supported": true, "min_interval_seconds": 0}`. A checkpoint-capable
  package that runs on a job *without* a GPU slot still gets the `gpu` module, backed by a device-less stub (GPU imports
  fail with errno 4), so a CPU-only guest can use `heartbeat`, `log`, `control_poll` and `checkpoint_commit`.

**Pause.** A running wasm instance cannot be frozen, so a pause blocks the guest at its **next host call**: every `gpu`
import except `control_poll` and `last_error`, plus `clock_time_get`, `poll_oneoff`/sleep and writes to
stdout/stderr (so a Go guest, whose runtime reads the clock constantly, pauses promptly). While paused: the guest's
monotonic clock stands still (a pause is not a jump in `time.Since`), `limits.timeout_seconds` and the liveness watchdog
do **not** advance, GPU work already submitted drains, and slots stay held. Cancellation and worker shutdown release a
blocked guest at once, and a guest blocked in a pause is never "stalled". Honest limits: a guest that makes no host call
(a pure CPU loop) cannot be paused. The request stays *pending* (state `PAUSING`; the clocks keep running, so the watchdog
can still act) until a host call happens, or until `--pause-timeout`, after which the pause fails with a message
and the guest runs on. A paused guest is frozen at an arbitrary host call, so it cannot be asked for a checkpoint.

**Run log events.** `pause_requested`, `paused`, `resumed` (`paused_ms`), `pause_canceled` (lifted before the guest
blocked), `pause_failed`, `checkpoint_requested`, `checkpoint_begin`, `checkpoint_commit` (`checkpoint_seq`, `step`,
`bytes`, `files`, `seconds`, `checkpoint_id`), `checkpoint_failed`, `resume_from` (`checkpoint_seq`, `step`, ...),
`stop_requested`. `host_heartbeat` gains `paused_ms` and `pause_state`; `run_start` records `checkpoint_supported`.
(`checkpoint_seq`, not `seq`: `seq` is the event's own number.)

**Local runs.** `gpurun run --ckpt-dir DIR [--resume] [--ckpt-every DUR] [--ckpt-keep N] [--control-file F]`: checkpoints go
to `DIR/blobs` + `DIR/manifests` (the same artifact a worker uploads); `--resume` starts from the newest one in DIR
(without it a run starts from scratch but numbers its checkpoints after the existing ones); `SIGUSR1` requests a
checkpoint, `SIGUSR2` toggles pause, and each line written to `--control-file` (`pause`, `resume`, `checkpoint`, `stop`) is
a command. Guest library: `guest/gpu` (`gpu.Control`, `gpu.ShouldCheckpoint`, `gpu.ShouldStop`, `gpu.Checkpoint`,
`gpu.Resume`, `gpu.SaveBuffer`/`gpu.LoadBuffer`, `gpu.ExitStopped`); demo: `guest/examples/ckptdemo`.

## Guest liveness watchdog

The host terminates a guest that shows no sign of life for `limits.heartbeat_timeout_seconds` (default
**300**; CLI override `--heartbeat-timeout DUR`). Liveness is the most recent of:

1. **guest start** (after compilation),
2. a **`heartbeat` call** from the guest, from any code: a CPU-bound phase (preprocessing, CPU physics,
   reference checks; no GPU calls at all) and a GPU phase use the same API and reset the same deadline,
3. **GPU progress**: the GPU completing submitted work (`Device.LastProgress`).

GPU *calls* alone are not liveness; completed GPU *work* is. This matters because a guest blocked in one
long `sync`/`buffer_read` (or in a `dispatch` that is back-pressured by a deep queue) cannot heartbeat, yet is
clearly alive while the GPU works through its backlog. A GPU that has stopped completing anything (hung)
gives no progress, so the clock runs out. A single kernel that itself runs longer than the limit also shows no
progress until it finishes, so such packages must raise `heartbeat_timeout_seconds`.

To make progress observable the wgpu backend submits recorded dispatches in **chunks** (initially 8 compute
passes, adapting between 1 and 64 so a chunk takes roughly 60 ms) instead of one batch at `sync`; a monitor
goroutine polls the device (non-blocking) and stamps completions. Call order is unchanged. One consequence: if a
`dispatch` fails validation, only the current unsubmitted chunk is discarded, earlier chunks have already run.

**Bounded in flight.** wgpu-native's blocking wait gives up after 5 s yet reports the queue empty, after which
queued work that depends on queue-write staging memory is silently lost (a training loop with ~40 queued steps
lost every step after the 40th). The backend therefore never uses a blocking wait: all waits are polling loops.
A non-blocking poll only observes "queue empty", so the host also bounds what it lets queue up: before a
submission it blocks until the queue has drained when the unfinished passes are estimated to hold ~250 ms of GPU
work (or 256 submissions, or 256 MB of queued writes). Progress stamps therefore arrive at least every ~250 ms
while the GPU works, at a cost of one short GPU bubble per drain (under 1% in the 1000-step benchmark pattern).
**Integrity canary.** Every submitted chunk ends with a one-thread pass that bumps an epoch counter; every
`buffer_read` (and `sync`, at most every 50 ms) compares it with the number of chunks submitted. A mismatch means
GPU work was lost: the call fails with `ErrDevice` ("GPU work was lost: N of M submitted chunks executed") and the
device stays failed, instead of returning zeros.

If the deadline passes the host terminates the guest and `gpurun` exits **125**:

1. Graceful: the run context is cancelled; a guest executing wasm code is closed at its next safe point.
2. Forced: a guest blocked *inside a host call* (waiting on the GPU) cannot be cancelled. If it has not
   stopped within a 10 s grace period, the host writes `run_end` (`forced_exit: true`), closes the log and
   **exits the process**. Ending the process is how the OS reclaims its GPU work: Metal has no API to cancel a
   command buffer that has already been submitted.

With no GPU module (no device) there is no way to heartbeat, so the watchdog is off.

## Run log (telemetry)

Every `gpurun run` writes `~/.gpurun/logs/<ISO week>/<name>-<UTC time>-<runid>.jsonl.gz` (override the base with
`--log-dir`, disable with `--no-log`; directories 0700, files 0600). Events are encoded with the standard library's
`log/slog` `JSONHandler`: one JSON object per line with core keys `ts` (RFC 3339 UTC), `type`, `seq`, `run`, plus:

**Rotation (weekly).** The standard library has no log rotation, so gpurun does it: a run's file goes in the
directory of the UTC ISO week it *started* in (`2026-W53`; a run crossing a week boundary stays whole), and every
`gpurun run` first deletes the `*.jsonl.gz` files of week directories older than `--log-keep-weeks` (default 12,
counting the current week; 0 keeps everything) and then removes directories it emptied. Only `YYYY-Www`
directories and `*.jsonl.gz` files in them are ever deleted; the current week is never pruned. One file per run
(not one shared file per week) keeps concurrent runs from interleaving and a killed run's log readable.
`run_start.logs_pruned` records how many files a run's rotation step removed.

| type | when | notable fields |
|---|---|---|
| `run_start` | start | package, version, args, wasm_sha256, wasm_bytes, limits, heartbeat_ms, sleep_prevented, pid |
| `guest_start` | after compile | compile_ms |
| `host_heartbeat` | every `--heartbeat` (default **1 min**), gzip flushed | elapsed_ms, timeout_remaining_ms (only if a cap is set), heartbeat_deadline_ms, gpu_progress_age_ms, host_heap_mb, `gpu` = stats snapshot |
| `guest_log` | each `log` call | level, msg, fields, fields_invalid?, truncated? |
| `guest_output` | each line the guest writes to stdout/stderr (its CPU-side logging) | stream (`stdout`/`stderr`), line, json? (if the line is a JSON object), partial? |
| `guest_heartbeat` | first `heartbeat` call in each 10 s window | step, total, coalesced (calls folded in) |
| `guest_stalled` | no heartbeat and no GPU progress within the limit | since_last_liveness_ms, limit_ms, in_call, in_call_ms, gpu_progress_age_ms, stats |
| `run_end` | always, last | exit_code, reason, elapsed_ms, error?, gpu_error?, stats, dropped_events? |

`reason`: `ok`, `guest_exit` (non-zero exit), `stopped` (exit 75 after STOP_REQUESTED), `guest_trap`, `timeout`, `heartbeat_timeout`, `interrupted`, `gpu_error`, `host_error`. `forced_exit: true` marks a run ended by the watchdog's process exit (below).
`stats` = per-import `ops{calls,total_ms}`, `bytes_written/read`, `errors`, `in_call`/`in_call_ms` (the import the
guest is blocked in right now), `guest_heartbeats`, `last_step`, `last_total`, `last_beat_age_ms`.

Durability: the gzip stream is sync-flushed at least once a second, on every host heartbeat and on error-level
logs, so a run that hangs or is killed (even SIGKILL) leaves a log readable up to the last flush (it then lacks
`run_end`; `gpurun logs` warns "truncated"). Guest-controlled volume (`guest_log`, `guest_heartbeat`) is capped at
200 000 events per run; the excess is counted in `run_end.dropped_events`. Lifecycle, host heartbeat and error
events are never dropped. Logging is best-effort: failure to open the log only prints a warning.

`guest_output`: the guest's stdout/stderr are tee'd, so the terminal still receives exactly what the guest wrote
(including partial lines) while each complete line is also recorded, with the host's receive time. Lines over
8 KiB are split into `partial` chunks; an unterminated last line (e.g. a panic message) is flushed at the end of
the run. A JSON-object line (Go `slog`, Rust `tracing` JSON, ...) also gets a parsed `json` field. At most 32 MiB of
output is recorded per run; the excess still reaches the terminal and is counted in `run_end.output_dropped_bytes`.
Output events count toward the 200 000-event cap. Host messages (`gpurun: ...`) are never recorded as guest output.
`--no-output-log` turns capture off.

Read logs with `gpurun logs` (list), `gpurun logs latest|<file> [--type a,b] [--level warn]`, or `zcat`.

## Error policy: fail-fast

Under `gpurun run`, **any failing GPU call is fatal**. The host captures the error (import name, errno,
message), terminates the guest immediately (the guest never sees the error and executes no further
instruction), and `gpurun` exits with code **70** after printing
`gpurun: guest stopped: gpu <op> failed (errno N): <message>` to stderr.

- "Failing" means a non-zero errno, a returned handle of 0, or an ABI-level fault (bad guest pointer/length,
  too many binds).
- Work recorded by `dispatch` is only submitted later, so a GPU error can be reported by the *next*
  call that flushes (`sync`, `buffer_read`, `buffer_write`), not by the `dispatch` that caused it.
  The reported `<op>` is the call that observed it.
- 70 is also reachable by a guest calling `proc_exit(70)`; gpurun distinguishes the two by the captured error.
- Guest-side `errno`/`last_error` handling therefore only matters to tests that use the non-fatal
  `abi.Instantiate`; guests run by the CLI can ignore errors.
- Other termination codes: 124 timeout, 125 missed heartbeat, 130 interrupt, otherwise the guest's own exit code.

## Go host interface

`internal/gpu/api.go` (fixed contract) defines `Device`, `Handle`, `Errno`, `Binding`. The abi layer
translates wasm calls ↔ `Device`; the backend implements `Device` on wgpu.

## Package format

A `.tar` (uncompressed) file:

```
manifest.json
main.wasm            (path named by manifest.entry)
shaders/*.wgsl       (any extra files are allowed; everything under the tar is exposed to the guest)
```

`manifest.json`:
```json
{
  "name": "matmul-demo",
  "version": "0.1.0",
  "entry": "main.wasm",
  "args": ["-n", "1024"],
  "limits": { "max_memory_pages": 16384, "timeout_seconds": 0, "heartbeat_timeout_seconds": 300, "max_checkpoint_bytes": 1073741824 },
  "checkpoint": { "supported": false, "min_interval_seconds": 0 },
  "eta_hint": { "fixed_seconds": 5, "seconds_per_input_mib": 0.2 }
}
```
`limits` is optional (defaults: 16384 pages = 1 GiB, no overall time limit, 300 s heartbeat timeout, 1 GiB of `/ckpt`).
`checkpoint` is optional (default: unsupported; see "Control, pause and checkpoints"). `eta_hint` is optional: the author's rough
model of the ACTIVE run time (`fixed_seconds + seconds_per_input_mib * input MiB`), used by the server's runtime estimator only
until it has measurements of the package (DIST.md section 15). The tar's contents are mounted read-only
in the guest at `/pkg` via WASI preview1 (so the guest reads shaders with `os.ReadFile("/pkg/shaders/x.wgsl")`).
The guest gets stdout/stderr passed through, args = `[manifest.name] + manifest.args + CLI extra args`,
no network, no host filesystem. Run model: instantiate and run `_start` to completion.

## CLI

```
gpurun pack <dir> <out.tar>        # tar a directory that contains manifest.json
gpurun run  <pkg.tar> [-- args...]
gpurun info <pkg.tar>              # print manifest, file list
```
Non-zero wasm exit code → gpurun exits with the same code. Timeout → exit 124.
