# Preview runtime: tests (stream C)

Tests of `internal/web/ui/preview/` (the in-browser runtime of WEB.md section 7). Everything runs against a
small Go test server and headless system Chrome; every GPU result is compared with a native run of the same
package (`bin/gpurun`, wazero + wgpu-native).

Layout

| path | what |
|---|---|
| `setup.sh` | builds `bin/gpurun`, the example guests, the test guests, `bench/gpurun` and the Rust guest (if its prebuilt package exists in the main checkout), packs them into `$OUT/pkgs/*.tar`, runs `gen`, builds the server |
| `gen/` | deterministic inputs (`$OUT/inputs`), the fake jobs (`$OUT/jobs.json`), forged wasm packages that import forbidden things, WGSL probe jobs |
| `server/main.go` | test server: `/preview/*` (the runtime), `/test/*` (page + harness), `/api/v1/jobs/{id}/preview`, `/blobs/{digest}` (Range, ETag, immutable); COOP/COEP on everything, off for `?coi=0` |
| `guests/` | Go guests built for these tests: `spin`, `hang`, `wasitest`, `memhog`, `microbench`, `shadercheck` |
| `shaderprobe/` | WGSL snippets compiled natively and in the browser to compare the two compilers |
| `page/` | `index.html` + `harness.js` (records every callback; also a manual Play/Stop page), `jspi.html` (JSPI probe) |
| `run.mjs`, `lib.mjs` | Playwright driver (`--only a,b`, `--list`, `--headed`; `SLOW=1` adds `gpt-check`; `CYCLES=n`) |
| `gpulock.sh` | takes the shared GPU lock (`bench/.gpu-lock` of the main checkout, retries every 30 s, always releases) around a command |
| `dev.mjs`, `native.mjs` | run one fake job in the browser / natively and print everything |

## Commands that were used

```sh
# once: Playwright (core only, uses the system Chrome) in a scratch directory outside the repo; needs network
mkdir -p $SCRATCH && cd $SCRATCH && npm init -y && npm install playwright-core      # node: /Users/Vishnu/.nvm/versions/node/v26.3.1/bin/node (the shell aliases node to bun)

# build packages + inputs + server into $OUT (default $TMPDIR/preview-test; I used OUT=/tmp/gpurun-preview-test)
sh internal/web/ui/preview/test/setup.sh /tmp/gpurun-preview-test

# run everything (takes the GPU lock; PW_DIR = the scratch dir above)
cd internal/web/ui/preview/test
PW_DIR=$SCRATCH PREVIEW_OUT=/tmp/gpurun-preview-test SLOW=1 ./gpulock.sh $NODE run.mjs
./gpulock.sh $NODE run.mjs --only vecscale,fail-fast-failure       # a subset
CYCLES=60 ./gpulock.sh $NODE run.mjs --only play-stop-cycles       # longer leak check
go run ./internal/web/ui/preview/test/server -dir /tmp/gpurun-preview-test -addr 127.0.0.1:8099   # then open http://localhost:8099/test/ by hand
```

`run.mjs` picks a random port (other agents' servers sit on fixed ones) and writes `$OUT/results.json`
(including all notes). Playwright-launched Chrome here is `Google Chrome 159.0.8154.113`, `headless: true`
(the new headless mode).

## Chrome flags

None. On this Apple Silicon Mac (Chrome 159, Darwin 25.6) headless Chrome launched by Playwright exposes WebGPU with
the default flags: `crossOriginIsolated` true under COOP/COEP, `navigator.gpu` present, adapter `vendor "apple",
architecture "metal-3"`, `maxBufferSize` and `maxStorageBufferBindingSize` 4 GiB - 4, `maxComputeInvocationsPerWorkgroup`
1024, `maxStorageBuffersPerShaderStage` 10, `maxComputeWorkgroupStorageSize` 32768. `--enable-unsafe-webgpu`,
`--use-angle=metal` etc. are not needed; headed mode is not needed. The tests add only
`--host-resolver-rules=MAP insecure.test 127.0.0.1` (a non-localhost http origin for the insecure-context test),
`--js-flags=--expose-gc` (to force a GC before reading the JS heap) and an unknown marker flag (to find the browser process for RSS).
`--disable-gpu` makes `navigator.gpu` exist but `requestAdapter()` return null (used for the no-adapter test).

## Results (last full run, `SLOW=1`: 37/37 passed; the one failure of the first full run was an RSS threshold of `play-finish-cycles` that was too tight for the allocator sawtooth)

Correctness against native (`bin/gpurun`):

| test | result |
|---|---|
| vecscale | `result.f32` byte-identical (sha256 474daee0...), summary.json identical (sum 74625000) |
| matmul N=512 | PASS, max abs err 2.86e-06 (identical to native); 1.99 ms/iter browser vs 3.04 native |
| mlp | PASS, max abs prob err 5.36e-07, argmax 256/256 (identical); 1.13 vs 2.42 ms/forward |
| nbody | PASS, max pos diff 3.21e-07, energy drift 3.94e-08 (identical); 0.23 vs 0.79 ms/step |
| cpuhash | CPU-only guest (no gpu import: no GPU worker, no watchdog); file digests and prime count identical |
| Rust guest (`rustguest`) | PASS (verify max error 0, bench, drift 1.37e-9) |
| failure shader / bindings / read | state `failed`, text `gpu <op> failed (errno N): ...`, guest never ran past the error (see below) |
| failure ok | finished |
| wasitest (filesystem/WASI) | stdout line-for-line identical to native except one line (see below); `/out` files byte-identical |
| 200 MiB input (`cpuhash`) | sha256 identical, 1.1 s in the browser |
| bench/gpurun GPT, tiny config, 20 steps | train loss at every logged step identical to 4 decimals, val loss identical |
| bench/gpurun GPT, spec config (6 layers, D=256, B=32, T=256, 4.86 M params), 30 steps | losses identical at every logged step (5.5991, 5.0485, 4.4166, 4.0419, 3.6141, 3.2398, 3.0239). **218.8 / 224.5 ms/step browser (Chrome Dawn on Metal) vs 324.8 / 323.2 native (wgpu-native)** (steps 20..30), 37 k vs 25 k tokens/s |
| bench/gpurun `-mode check` (GPU loss vs float64 CPU, gradients vs finite differences, all ~30 kernels) | CHECK PASS: loss diff 7.52e-09, worst relative gradient error 2.423e-05 (the numbers in RESULTS.md); 19 s in the browser |
| bench/gpurun `-mode overhead` (170 dispatches/step, 1x1x1 grids) | guest records a step in 0.04-0.06 ms (0.2-0.4 us/dispatch) vs 57-58 ms (336-342 us) natively; record + GPU drain 25.5 vs 58-59 ms per step |

Informal micro-benchmarks (`microbench` guest; browser vs native): sync with nothing queued 6.2 vs 0.23 us; 4-byte
`buffer_read` 217 vs 160 us (a `mapAsync` round trip); `dispatch` recording 0.33 vs 21 us, with drain 1.2 vs 22 us per
1x1x1 dispatch; `buffer_write` 5.2 vs 2.0 GiB/s; `buffer_read` 5.3-5.8 vs 6.0-7.9 GiB/s (64 MiB, SAB copies on both sides).

Behaviour:

| test | result |
|---|---|
| caps-ok / not-isolated / no-webgpu / insecure-context | `{ok:true}`; exact texts for the other three (COOP/COEP, `navigator.gpu is undefined`, `http://insecure.test:PORT` not a secure context); `play()` then fails with the same text; nothing throws |
| no-gpu-adapter (`--disable-gpu`) | `failed`: "WebGPU is present but no GPU adapter is available (requestAdapter returned null ...)"; a CPU-only guest still runs |
| watchdog: guest that does one sync then goes silent (sleeping or burning CPU), limit 3 s | `failed` "no heartbeat and no GPU progress for 3.2 s (limit 3 s ...)", workers gone, after 3.3 s |
| watchdog: no heartbeat calls but the GPU busy for 7.3 s, limit 3 s | finished (GPU progress is liveness) |
| Stop mid-run | `running > stopping > stopped`, both workers gone, device destruction acknowledged by the GPU worker, no later state change; stop returns in a few ms |
| 20 / 60 play+stop cycles (`spin`) | Chrome process-tree RSS 632 -> 638, 608, 598, 616, 654, 627 MiB (cycles 0..60), no growth; JS heap (after GC) flat |
| 20 / 60 play+finish cycles (`vecscale`, 4 MB in + 4 MB out each) | JS heap (after GC) 1 -> 2 MiB; RSS sawtooths 628 -> 938 -> 658 MiB, back at the baseline |
| bad package sha256 | `failed`, "Package checksum mismatch: expected sha256 000... downloaded ...", no worker started |
| inputs 300 MiB (declared) | `failed`, "Preview refused: the job's inputs total 300.0 MiB, above the preview cap of 256.0 MiB ...", before any download |
| unknown job | `failed`, "Could not fetch the preview description: HTTP 404 Not Found: no such job" |
| guest with forged imports (`env.fetch`, `worker.postMessage`, `wasi_snapshot_preview1.sock_open`, imported memory) | `failed` "the guest imports functions the preview runtime does not provide: ..." (instantiation refused) |
| `memhog` (256 MiB allocation, `max_memory_pages` 1024) | Go runtime dies with out of memory (exit 2): the memory maximum rewritten into the module is enforced |
| `checkpoint_commit` | returns errno 6 and does not stop the guest (ckptdemo runs to the end) |

Why a guest cannot reach `fetch`/`postMessage`/DOM: a wasm instance can only call what is in its import object. The
object built in `guest-worker.js` holds exactly the `gpu` functions of `guest-gpu.js` and the WASI preview1 functions
of `wasi.js`, which only touch the worker's in-memory filesystem and a line buffer; the instantiation check refuses a
module that imports anything else (tests above). The guest cannot name a JS global, and the page never hands it a URL.
Preview only issues GETs for the description, the package and the inputs (all same-origin) and never writes back.

### Fail-fast: where the error is reported

Native `dispatch` fails at the call. WebGPU reports validation errors asynchronously, so the runtime validates what it
can in the guest worker (handles, ranges, pointers, sizes against the device limits, binds count: same errnos and message
texts as `internal/abi`), validates the FIRST use of every distinct (pipeline, bindings) synchronously (bind group creation plus a dry-run
pass encode in an error scope; up to 1024 distinct combinations), wraps every submission window in error scopes,
and runs an implicit `sync` when the guest exits. In all cases the guest is stopped, the state is `failed` with the
exact text and the guest never sees an error. What can differ from native: an error in work that is not covered by
the first-use check is reported by the next `sync`/`buffer_read`/`shader_create`/end of run, and the reported `<op>` is then that call.

Native-vs-browser filesystem differences found: `open(O_WRONLY)` of a file on a read-only mount succeeds natively (wazero)
and fails here with EROFS (the shim is stricter; the test ignores that one line). `/job/spec.json` and `/node/info.json`
are synthesized like `internal/vfs`: `name` is the manifest name, `submitter` `browser-preview`, `/node/info.json` has
`name: "browser-preview"`, `labels.preview: "browser"`, `arch: "wasm32"` and the WebGPU adapter in `gpu`
(null for CPU-only packages).

## WGSL: wgpu-native (naga) vs the browser (Tint)

The whole bench/gpurun GPT guest (about 30 kernels in `matmul.wgsl`, `elem.wgsl`, `attn.wgsl`) and all example shaders
compile unchanged in Tint and give the same numbers: **no guest-side shader needed a fix**. The unused first attention kernels
(`attn_v1_unused.wgsl`) compile too. A probe run (`wgsl-dialect-probes`; `shaderprobe/*.wgsl`; each compiled by
the native host and by the browser) shows where the two compilers differ. Native here is the wgpu-native bundled with
`cogentcore/webgpu v0.23.0` (an older naga: no `enable`, `override`, `const_assert`, `dot4U8Packed`).

Rejected by the browser, accepted natively (these are the ones that can break a package in the preview):

| probe | browser message | minimal fix on the shader side |
|---|---|---|
| `uniformity-barrier`, `barrier-in-divergent-loop`, `early-return-before-barrier` | `error: 'workgroupBarrier' must only be called from uniform control flow` (at the barrier line:col) | keep every thread on the path to the barrier: replace `if (i >= n) { return; }` by `let ok = i < n;` and guard only the loads/stores with `ok` (probe `barrier-guarded-compute` is the fixed form and compiles in both) |
| `atomic-in-readonly` | `error: atomic variables in 'storage' address space must have 'read_write' access mode` | declare `var<storage, read_write>` |
| `many-storage-buffers` (12 storage buffers in one stage) | `pipeline_create(main): The number of storage buffers (12) in the Compute stage exceeds the maximum per-stage limit (10)` | bind at most 10 storage buffers per stage on Metal-via-browser (pack arrays into one buffer with offsets); this is a device limit, no shader syntax change helps |
| `workgroup-storage-too-big` (64 KiB `var<workgroup>`) | `pipeline_create(main): The total use of workgroup storage (65536 bytes) is larger than the maximum allowed (32768 bytes)` | at most 32 KiB of workgroup memory |

Accepted by the browser, rejected by this native host: `const_assert`, `dot4U8Packed` (language feature), `override` declarations,
pointer parameters into storage (`ptr<storage,...>`), dynamic indexing of a `let` array, `array<f32,N>` in a `uniform` struct
(uniform_buffer_standard_layout). Same result in both: reserved words (`target`, `filter`), `enable f16` / `enable subgroups`
(the device features are not requested), integer overflow and division by zero in constants, `workgroup_size(2048)`, workgroup
variable initializers, wrong builtin types, an `override` without a default (no way to set it through the ABI).
Error text format in the browser: `shader_create: WGSL compilation failed (N bytes):` then for each message `line:col: error: text`, the source line and a caret, then the device limits.

## JSPI evaluation

`WebAssembly.Suspending` / `WebAssembly.promising` are available in Chrome 159 (`typeof` both `function`). A real Go
wasip1 guest (the `hang` guest: `gpu.NewBuffer`, `gpu.Sync`) runs through `promising(_start)` with `gpu.sync` as a Suspending
import that awaits a 20 ms timer: it is suspended inside Go's runtime stack, the page's event loop keeps ticking meanwhile,
and it resumes and continues (`page/jspi.js`). Cost per suspend/resume (in a worker, awaiting a later event-loop task): 1.4 us;
one cross-thread Atomics round trip (the ring's request/response): 6-7 us. So JSPI would make `sync`/`read` latency
about 4x lower and would drop SharedArrayBuffer/COOP/COEP for the preview, but it keeps the guest and the WebGPU recording on one thread
(measured here: ring `dispatch` recording is 0.3 us because the guest only writes bytes), and a second import layer would have to be
written and tested. Not implemented: the ring design (required by WEB.md) is complete and faster per dispatch; JSPI remains a
possible later fast path behind `typeof WebAssembly.Suspending`.

## Known limits

* Chrome (and other Chromium based browsers) only was tested. Needs `Atomics.waitAsync` (falls back to 1 ms polling), module workers, WebGPU in workers.
* Linear memory above 2 GiB (`max_memory_pages` > 32768) is handled by normalising pointers, untested.
* The unpacked package, inputs and `/out` live in memory (writable files together are capped at 1 GiB); outputs are only offered when the guest ends by itself.
* Guest output is capped at 32 MiB / 200 000 lines; shader sources at 8 MiB; one `buffer_write`/`buffer_read` call of any size is split into 8 MiB / 16 MiB ring transfers.
* `capabilities()` requires WebGPU even for packages that do not use the GPU.
