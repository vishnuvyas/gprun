# Per-kernel isolated comparison: our WGSL kernels vs MLX ops (Apple M4, fp32)

Question: is the gap (gpurun 325 ms/step vs tuned stock MLX ~180-200) shader quality or architecture overhead?

## Answer
**Kernel quality, almost entirely the matmul.** Summing our isolated per-kernel times x per-step counts gives
**334 ms/step** (runs: 323 / 333 / 339), i.e. equal to the measured 325 ms/step (profile 341): batched back-to-back dispatches
leave no room for hidden overhead, so the per-dispatch host/ABI cost (~60-80 us/dispatch) is already overlapped
by GPU time. The MLX isolated sum is **165 ms** (vs 180-200 measured; ~15-35 ms is graph glue not benchmarked here, plus the
GELU-bwd row is pessimistic, see notes), so MLX's real overhead is small too.
Isolated difference ours-MLX = 169 ms, **172 ms of it in the 15 weight matmuls** (265 vs 93 ms/step). Everything non-matmul is a wash
(ours 69 vs MLX 72 ms/step: we lose on attention fwd, embedding bwd, LN; we win on attention bwd, GELU/residual fusion, AdamW).

Peak references (same machine, MLX): 4096^3 fp32 matmul **3.09 TFLOP/s** (44.6 ms); 8192x1024x1024 3.14 TFLOP/s; large eltwise add
**94 GB/s**. Our own generic mm kernel at 4096^3: **0.96 TFLOP/s = 31% of that ceiling** and every weight matmul in the model lands at
0.8-1.0 TFLOP/s (26-32% of ceiling); MLX runs the same shapes at 2.7-3.1 TFLOP/s (88-100% of ceiling) for fwd/dX and 1.85-1.95 TFLOP/s
for the K=8192 dW shapes (still 2.0-2.4x faster than ours). Our dW(256x256) and head dW are the worst (0.58 TFLOP/s, 4.7x slower than MLX;
only 16 workgroups x K=8192).

## Method
- Ours: `bench/kernels/main.go` (module `gpurun`, imports `gpurun/internal/gpu` `NewWGPU()` directly, no wasm/ABI). Loads the unmodified
  `bench/gpurun/shaders/*.wgsl` with the same constant substitutions, rebuilds each op of `bench/gpurun/model.go` (same strides, offsets,
  modes, grids) at B=32,T=256,D=256,H=4,L=6,V=256. For each kernel: warmup, then `n=40` back-to-back `Dispatch` calls (rotating over 3 buffer
  sets so inputs are not cache-resident) and **one `Sync` at the end**; per-dispatch ms = wall/n; 5 batches per kernel, median reported;
  whole program run 3 times. internal/gpu exposes no timestamp queries, so this is wall time of an amortised batch.
  Backend encodes one compute pass per dispatch (as in the real run), so inter-pass barriers are included. Floor measured with a 1-workgroup
  dispatch: 0.04-0.08 ms/dispatch (host encode + pass launch) - only `loss_sum`, `gn_final` sit at it; no kernel > 0.1 ms is floor-bound.
- MLX: `bench/kernels/mlx_ops.py` (mlx 0.33.0 from `bench/mlx/.venv`), n=40 independent op instances (3 rotating input sets) materialised by one
  `mx.eval`, 5 reps, median; run 3 times. Matmuls use the stock nn.Linear layout (W stored (out,in): fwd `x@W.T`, dX `g@W`, dW `g.T@x`);
  the NN-layout variants are in the raw JSON (up to ~8% faster for fwd, never changes conclusions). Attention = `mx.fast.scaled_dot_product_attention`
  causal (bwd = vjp(fwd+bwd) - fwd, which uses the unfused fallback). LN = `mx.fast.layer_norm` (+vjp). AdamW = grad-norm+clip+update over the real
  52-tensor tree under `mx.compile` (as inside the train step). CE = `nn.losses.cross_entropy` value_and_grad. GELU = custom fused fwd/bwd of tuned_stock.
- Columns "ours TFLOP/s" are nominal full-matrix FLOPs (attention is causal so our kernels skip tiles; not shown in the table).
- Lock: every timed batch ran under `bench/kernels/locked.sh` (same `bench/.gpu-lock`); load average 1.5-2.5 during runs. Spread between runs
  is 2-5% on ours (visible as [min-max] of per-run medians), <3% on MLX.

## Table (median over 3 runs of per-run medians; [min-max over the 3 runs]; per-step = x n/step)
| op (per call) | ours ms [min-max] | MLX ms [min-max] | ours/MLX | n/step | ours ms/step | MLX ms/step | ours TFLOP/s | MLX TFLOP/s |
|---|---|---|---|---|---|---|---|---|
| qkv | 3.327 [3.233-3.364] | 1.161 [1.141-1.163] | 2.9x | 6 | 20.0 | 7.0 | 0.97 | 2.78 |
| wo | 1.140 [1.120-1.180] | 0.393 [0.393-0.395] | 2.9x | 6 | 6.8 | 2.4 | 0.94 | 2.73 |
| fc+gelu | 4.582 [4.377-4.617] | 1.544 [1.519-1.549] | 3.0x | 6 | 27.5 | 9.3 | 0.94 | 2.78 |
| proj | 4.385 [4.198-4.431] | 1.500 [1.499-1.507] | 2.9x | 6 | 26.3 | 9.0 | 0.98 | 2.86 |
| head | 1.217 [1.164-1.217] | 0.395 [0.393-0.396] | 3.1x | 1 | 1.2 | 0.4 | 0.88 | 2.72 |
| dxf | 1.176 [1.138-1.216] | 0.363 [0.362-0.363] | 3.2x | 1 | 1.2 | 0.4 | 0.91 | 2.96 |
| dwte_head | 1.858 [1.832-1.898] | 0.394 [0.393-0.395] | 4.7x | 1 | 1.9 | 0.4 | 0.58 | 2.73 |
| dh+gelu' | 4.543 [4.429-4.658] | 1.413 [1.412-1.414] | 3.2x | 6 | 27.3 | 8.5 | 0.95 | 3.04 |
| dWproj | 5.297 [5.138-5.414] | 2.306 [2.242-2.316] | 2.3x | 6 | 31.8 | 13.8 | 0.81 | 1.86 |
| dc | 4.463 [4.320-4.545] | 1.375 [1.375-1.378] | 3.2x | 6 | 26.8 | 8.3 | 0.96 | 3.12 |
| dWfc | 5.328 [5.154-5.419] | 2.179 [2.177-2.203] | 2.4x | 6 | 32.0 | 13.1 | 0.81 | 1.97 |
| datt | 1.181 [1.139-1.215] | 0.363 [0.363-0.363] | 3.3x | 6 | 7.1 | 2.2 | 0.91 | 2.96 |
| dWo | 1.855 [1.812-1.896] | 0.392 [0.392-0.393] | 4.7x | 6 | 11.1 | 2.4 | 0.58 | 2.74 |
| da | 3.362 [3.252-3.419] | 1.042 [1.042-1.043] | 3.2x | 6 | 20.2 | 6.3 | 0.96 | 3.09 |
| dWqkv | 4.065 [3.956-4.205] | 1.664 [1.654-1.688] | 2.4x | 6 | 24.4 | 10.0 | 0.79 | 1.94 |
| attention fwd (S+softmax+PV) | 3.075 [2.986-3.113] | 0.537 [0.532-0.546] | 5.7x | 6 | 18.5 | 3.2 |  |  |
| attention bwd (dP+softmax_bwd+dV+dQ+dK) | 4.435 [4.300-4.462] | 5.301 [4.907-5.316] | 0.8x | 6 | 26.6 | 31.8 |  |  |
| LayerNorm fwd | 0.311 [0.310-0.349] | 0.158 [0.158-0.171] | 2.0x | 13 | 4.0 | 2.1 |  |  |
| LayerNorm bwd (ln_bwd + gamma/beta kernel) | 0.618 [0.616-0.656] | 0.518 [0.501-0.513] | 1.2x | 13 | 8.0 | 6.7 |  |  |
| GELU fwd (ours: epilogue delta in fc) | 0.120 [0.120-0.120] | 0.586 [0.580-0.610] | 0.2x | 6 | 0.7 | 3.5 |  |  |
| GELU bwd (ours: epilogue delta in dh) | 0.119 [0.119-0.119] | 3.059 [3.029-3.093] | 0.0x | 6 | 0.7 | 18.4 |  |  |
| residual adds fwd (ours fused in wo/proj) | 0.000 [0.000-0.000] | 0.257 [0.252-0.263] | - | 12 | 0.0 | 3.1 |  |  |
| cross-entropy fwd+bwd (+loss_sum) | 0.354 [0.352-0.428] | 0.262 [0.254-0.262] | 1.3x | 1 | 0.4 | 0.3 |  |  |
| embedding fwd+bwd | 8.255 [8.254-8.259] | 0.458 [0.457-0.461] | 18.0x | 1 | 8.3 | 0.5 |  |  |
| grad-norm+clip+AdamW | 1.642 [1.606-1.681] | 2.275 [2.213-2.286] | 0.7x | 1 | 1.6 | 2.3 |  |  |
| **SUM** | | | 2.03x | | **334.2** | **164.9** | | |

matmul-only (15 weight matmuls): ours 265.4 ms/step, MLX 93.1 ms/step; non-matmul ours 68.8, MLX 71.8
ours full-kernel-list sum per run: [322.9, 332.8, 339.3]


Notes on specific rows
- GELU/residual: our GELU is an epilogue of fc/dh (cost = difference vs the plain matmul, ~0.12 ms); MLX's GELU fwd is 0.59 ms and the compiled bwd
  3.06 ms standalone (tuned_stock notes ~1 ms/layer inside its compiled step, i.e. ~12 ms/step lower than the 18.4 shown, so MLX's true sum
  is ~153-165 ms and the matmul-only gap is closer to the whole story). Residual adds are separate kernels in MLX, fused for us.
- Attention fwd: ours 3.08 ms/layer (S 0.95 + softmax 1.22 + PV 0.91, materialised 33 MB S/P) vs sdpa fwd 0.54 ms. Attention bwd: ours
  4.4 ms/layer vs MLX 5.3 ms (its sdpa bwd is unfused). Our attention matmuls run at 1.1-1.2 TFLOP/s nominal (about 2x the useful rate thanks to causal tile skipping).
- Embedding bwd: `emb_bwd_wte` is 8.0 ms (256 workgroups each scanning all 8192 tokens) vs MLX scatter-add 0.46 ms total: a cheap 7.5 ms/step win.
- ln_gb_bwd (16 workgroups) is 0.23 ms x 13 = 3 ms/step; fusing/parallelising would save ~2 ms.
- AdamW+clip is faster for us (1.64 vs 2.28 ms); CE close (0.35 vs 0.26).
- What the isolated numbers do NOT include: MLX reshape/transpose/copy glue, MLX's per-step graph/eval cost, and for us the real-run host
  encode (350 us/dispatch through wazero, hidden behind GPU time).

## Implication
Hand-written kernels cost 160+ ms/step more than MLX's, nearly all matmul at 31% of the machine's measured fp32 ceiling. Reaching MLX-level
matmul (~3 TFLOP/s) would bring our isolated sum to ~160 ms, i.e. at/below MLX's 180-200 total, with the 7.5 ms embedding fix and
attention-fwd fusion as secondary wins. Architecture overhead per se (host/ABI, 170 dispatches) is not what separates the two today; it only
becomes the floor (59-62 ms/step) once matmuls get ~5x faster.

## Commands (from /Users/Vishnu/programs/misc/cambia_analysis/gpurun)
```sh
export GOCACHE=$TMPDIR/gocache
go build -o bench/kernels/kbench ./bench/kernels/        # run outside the Bash sandbox for Metal
mkdir -p bench/kernels/out
for i in 1 2 3; do bench/kernels/locked.sh bench/kernels/kbench -n 40 -reps 5 -json bench/kernels/out/ours_$i.json | tee bench/kernels/out/ours_$i.txt; done
cd bench
for i in 1 2 3; do ./kernels/locked.sh mlx/.venv/bin/python kernels/mlx_ops.py --n 40 --reps 5 --json kernels/out/mlx_$i.json | tee kernels/out/mlx_$i.txt; done
cd kernels && python3 report.py > out/tables.md        # all tables, incl. raw per-kernel GB/s and %-of-ceiling
```
Flags: `kbench -only <substr>` runs a subset; `mlx_ops.py --only <substr>`. Files: main.go, mlx_ops.py, report.py, locked.sh, out/ (raw logs + JSON + tables.md).
