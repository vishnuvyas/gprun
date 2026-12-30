# Layered overhead attribution: gpurun GPT step (B=32,T=256,D=256,L=6; 170 dispatches/step), Apple M4

Question: is the 325 ms/step vs MLX ~180-200 gap shader quality or gpurun architecture overhead?
Answer: shader execution. Every layer that removes architecture overhead lands at the same ~341 ms/step.

## Results (steady state, steps 20-200/220 = >=180 timed steps, GPU lock held per run, interleaved L0,L1,L2b,L2a x3)
| layer | what | runs (ms/step) | median | delta vs prev | attributed overhead |
|---|---|---|---|---|---|
| L0 | `gpurun run` (wasm + wazero + ABI + wgpu backend) | 324.0, 341.8, 342.9 | 341.8 | - | - |
| L1 | same guest source, native darwin/arm64, in-process `internal/gpu` Device (no wasm/wazero/ABI) | 342.4, 341.3, 343.5 | 342.4 | +0.6 | wasm/wazero/ABI: ~0 ms (within noise; guest is blocked on GPU back-pressure, 332 ms of its 342 is waiting) |
| L2b | replay, 1 encoder/step, still 1 compute pass per dispatch, no chunking, no syncs (sync every 4 steps), WriteBuffer queued | 341.6, 341.0, 341.8 | 341.6 | -0.8 | backend chunking + sync-on-buffer_write: ~0 ms |
| L2a | replay, ONE compute pass per step (170 dispatches), same otherwise | 347.3, 348.1, 346.6 | 347.3 | +5.7 | pass-per-dispatch cost: negative (single pass is 1.7% SLOWER on Metal/wgpu) |
| L3 | GPU timestamps | n/a | | | unavailable (see below); L2b wall is the proxy |

Spread: within a layer 1-3 ms except the first L0 run (324.0, ran first on a quiet machine; the documented 325 ms matches it).
All layers drifted together between round 1 and 2 (machine state), so only the interleaved pairs are meaningful.
Loss curve identical in L0, L1, L2a, L2b: step 0/50/100/150 = 5.5795 / 3.2689 / 2.7096 / 2.5416 (L0/L1 also 199: 2.5023).
L2 loss-history validity check: 0 zero slots of 220.

**Overhead vs shader time: overhead <= ~1% (0-3 ms of ~342; L0 vs L1 vs L2b are indistinguishable). ~99-100% of the step is GPU shader execution.**
Even taking the quiet first L0 run (324) vs L2b (341.6) the "overhead" is negative: nothing is recoverable by removing wasm,
wazero, the ABI, per-dispatch passes, chunking or syncs. The GPU is saturated: in L2b host CPU in the step loop is 2.0 ms/step
(0.25 in queue.Submit) with a 4-step queue, so the GPU idle fraction is ~0 (L1/L0 vs L2b: -0.2% to +0.1%).

vs MLX fp32 (bench/mlx/tuned_stock/RESULTS.md: 181 quiet / 199 loaded ms/step): best layer here is 341.6 ms, i.e. 1.7-1.9x slower,
and that whole 140-160 ms gap is GPU-side kernel time (matmul ~1 TFLOP/s fp32, materialised attention S/P, many small elementwise
passes; see bench/gpurun/RESULTS.md "Remaining obvious inefficiencies" 1-3), not architecture.

## Latent per-dispatch floor (hidden today)
`OVH_GRID1=1` replays with every grid 1x1x1 (GPU ~empty, but one workgroup still runs the full K loop): 57.0 ms/step (ppd) and
56.2 ms/step (1pass), i.e. ~330 us/dispatch, with host CPU only 0.13-1.5 ms/step. This floor is GPU/driver-side dependent-dispatch
latency (barrier + tiny kernel), not wasm/ABI/host work, and it is fully overlapped by kernel execution at 341 ms. It would matter only
once kernels got much faster (~17% of the step at today's dispatch count).

## L3 (GPU timestamps): not usable here
cogentcore/webgpu v0.23 on Metal: adapter advertises `timestamp-query`, but `ComputePassDescriptor.TimestampWrites` is commented out
("unused in wgpu") and only `CommandEncoder.WriteTimestamp` is exposed. Using it (OVH_TS=1) returned all-zero timestamps, slowed the run to
1341 ms/step, and left 15 of 50 loss slots unwritten (work dropped) - unusable; no `Queue.GetTimestampPeriod` either. L2b wall time is the proxy.

## Gotcha found
Queuing many whole steps without any sync (`OVH_DEPTH=0`, single pass, 21+ steps in flight) silently dropped work: losses from step 41 on
were exactly 0 and the apparent 167 ms/step was bogus (no error reported by wgpu, log level Info). Valid runs use depth 1-8 (366/365/372 ms for
1pass depth 2/4/8 on a 30-step test), always check the "LOSS-HISTORY zero slots" line.

## How it works
- `sync.sh` copies bench/gpurun/{main,model,cpuref}.go to cmd/native/ (only change: import `gpurun/guest/gpu` -> `gpurun/bench/overhead/gpushim`)
  and guest/gpu/{gpu,log}.go to gpushim/ (only change: shader dir from `OVH_SHADERS`). `gpushim/native.go` replaces the wasm imports with direct calls into
  `internal/gpu` (same per-dispatch `[]Binding` allocation as internal/abi).
- L2: `cmd/native/ovh_replay.go` (init hook, `OVH_MODE=ppd|1pass`) runs the unmodified guest model code against `replay.Recorder` (a Device that
  only records: creates, writes, 170 dispatches x 220 steps, same sampler/seed), then `replay/replay.go` rebuilds buffers/pipelines/bind groups on a raw
  wgpu device and replays: per step `queue.WriteBuffer(step header+tokens)` + one encoder + one submit; `Poll(wait)` every `OVH_DEPTH` steps (default 0 = end only; runs used 4).
  Dispatch lists are verified identical across steps.

## Commands (repo root; GOCACHE=$TMPDIR/gocache; Metal needs the unsandboxed shell)
    go build -o bench/overhead/bin/gpurun ./cmd/gpurun
    bench/overhead/sync.sh && go build -o bench/overhead/bin/native ./bench/overhead/cmd/native
    bench/overhead/interleave.sh 3          # 3 rounds of L0 L1 L2b L2a, each run under bench/.gpu-lock, logs in bench/overhead/logs/
    # single runs (take the lock themselves):
    bench/overhead/run.sh L0 200     # gpurun run -no-log -in bench/data bench/gpurun/gptbench.tar -- -steps 200
    bench/overhead/run.sh L1 200     # OVH_SHADERS=bench/gpurun/shaders bin/native -steps 200 -data bench/data
    OVH_DEPTH=4 bench/overhead/run.sh L2b 200   # OVH_MODE=ppd
    OVH_DEPTH=4 bench/overhead/run.sh L2a 200   # OVH_MODE=1pass
    OVH_GRID1=1 OVH_DEPTH=4 OVH_MODE=ppd OVH_STEPS=200 OVH_SHADERS=$PWD/bench/gpurun/shaders bench/overhead/bin/native   # floor (hold the lock yourself)
