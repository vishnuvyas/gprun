# gpurun byte-level GPT benchmark — results

Hand-written WGSL fwd+bwd+AdamW, Go/wasip1 guest, run with `gpurun run` on Apple M4 (Metal via wgpu-native).
Config per bench/SPEC.md: 6 layers, D=256, 4 heads, T=256, B=32 (8192 tok/step), fp32, 4,856,320 params, 1000 steps.

## Numbers (timed run, GPU lock held, nothing else on GPU)
| metric | value |
|---|---|
| steady state (steps 20-1000, eval excluded) | **325.4 ms/step = 25,175 tokens/s** |
| total train loop (1000 steps incl. 4 val evals of 20 batches) | 334.7 s (eval 9.1 s); process wall 335.5 s |
| startup (guest start -> shaders compiled, weights resident) | 0.8 s (wasm compile 30 ms, cached) |
| dispatches / step | 170 (59 fwd + 111 bwd/opt) |
| val loss (20 fixed batches) at step 0 / 250 / 500 / 1000 | 5.571 / 2.533 / 2.230 / 1.865 |
| train loss at step 0 / 250 / 500 / 999 | 5.580 / 2.535 / 2.186 / 1.794 |
| peak memory | not measured (~1 GB of GPU buffers: 6 x ~130 MB activations + 6 x 33 MB attention probs + params/optimizer) |

Train loss every 50 steps: 5.58 3.27 2.71 2.54 2.49 2.53 2.51 2.45 2.34 2.22 2.19 2.13 2.14 2.04 1.98 1.94 1.93 1.93 1.95 1.88.

## Correctness
`-mode check` uses a tiny config (B=2, T=128, D=128, H=2, L=2: multi-tile causal attention, multi-batch, multi-head) with
randomised LN params and N(0,0.1) weights. GPU loss vs a float64 CPU forward (cpuref.go): diff 7.5e-9. GPU gradients of
2 random elements of every tensor kind in every layer (wte, wpe, lnf g/b, per layer wqkv/wo/wfc/wproj/ln1 g,b/ln2 g,b)
vs central finite differences of the float64 CPU loss: worst relative error 2.4e-5 -> CHECK PASS. (Also asserts lr=0
AdamW leaves params unchanged.) Loss starts at 5.54-5.58 (~ln 256) and falls monotonically to 1.79.
Takes ~4 minutes (CPU reference runs inside wasm).

## Design (what is resident / what crosses the ABI)
- One flat param buffer + grad/m/v buffers (matrices first, LN params last so weight decay is `i < NDECAY`).
- Per step: ONE `buffer_write` (32 B header [lr, bias corrections, loss slot] + B*(T+1) token bytes = 8.2 KB), then 170 `dispatch`
  calls. No readbacks except the scalar loss at log steps (loss history lives in a GPU buffer indexed by step).
- Kernels: embedding (gather-style, race-free backward), LN fwd/bwd (+ separate gamma/beta reduction kernel), one generic
  64x64x16 tiled matmul (workgroup memory, 4x4/thread, arbitrary strides so NN/NT/TN are the same kernel; epilogues fuse
  residual add, GELU, GELU', scaling; batched+causal-tile-skipping variants for attention), row softmax fwd/bwd,
  fused softmax-cross-entropy fwd+bwd, grad-norm (2-stage reduction) + AdamW with clip scale read from a GPU scalar.
- Attention = batched tiled matmuls on materialised S/P ([B*H,T,T], kept for backward) + softmax kernels (round-1 rewrite;
  the first version, a per-thread flash-style kernel, is kept as `shaders/attn_v1_unused.wgsl`: it was 55% of step time).
- Uniform buffers (one per dispatch, created once) carry offsets/strides; the dispatch list is built once and replayed.

## Where the time goes (profile: each op replayed 10x + sync, GPU idle otherwise; ms/step, sum 341 ms vs 325 measured)
- matmuls ~ 81% (~0.8-1.1 TFLOP/s each; 7 weight matmuls/layer x 3 passes), largest: dWproj/dWfc 31 ms each, dh+gelu' 27, fc+gelu 27.
- attention matmuls (S,PV,dP,dV,dQ,dK) 6 x 6 ms = ~35 ms; softmax fwd/bwd 14 ms; LN fwd/bwd/gb 16 ms (13 LN per pass);
  emb_bwd_wte 8 ms; AdamW+clip 2 ms; CE 0.5 ms.
- Host: guest blocked on the GPU the whole time (dispatch 193 ms/step + buffer_write 130 ms/step "total_ms" in the run log;
  both back-pressure on the in-flight chunk). Pure per-dispatch host cost (`-mode overhead`: same 170 dispatches with 1x1x1
  grids, GPU empty): 59-62 ms/step = ~350 us/dispatch through guest->wazero->wgpu pass encode/submit. That is ~18% of the
  GPU time, hidden today only because the GPU is the bottleneck; it would become the floor if kernels got 5x faster.
  The step's `buffer_write` flushes pending work, so there is at most ~1 step of queue depth (no CPU run-ahead across steps).
- Guest side (wasm Go) per-step CPU work is negligible (sampling 32 x 257 B preads, byte copy).

## Remaining obvious inefficiencies (not done)
1. Matmul at ~1 TFLOP/s of ~3-4 peak: scalar global loads, 4x4 register tile, no vec4 loads, no split-K for the small-grid dW
   matmuls (M=256: only 64-96 workgroups). A vec4-in-LDS attempt (component stores into vec4 workgroup arrays) gave
   10% but produced wrong results (racy sub-vector stores) and was reverted; BK=32 + precomputed addresses was slower (spills).
2. Attention materialises S/P (33 MB/layer, 2x wasted FLOPs on masked tiles inside diagonal blocks) instead of flash-style fusion.
3. Many small elementwise passes: LN fwd/bwd/gb (could fuse into neighbours), emb_bwd_wte (256 workgroups scanning 8192 tokens),
   ln_gb_bwd has only 16 workgroups, grad-norm/clip not fused with Adam.
4. 170 dispatches x ~350 us host cost per step; per-dispatch pass encode in the backend (one compute pass per dispatch) is the
   cost center; batching several dispatches into one pass in the backend would cut it (ABI unchanged).
5. No fp16/simdgroup-matrix (not reachable from portable WGSL here).

## Re-run
```sh
cd /Users/Vishnu/programs/misc/cambia_analysis/gpurun
go build -o bin/gpurun ./cmd/gpurun                       # (or use any built gpurun)
GPURUN=bin/gpurun sh bench/gpurun/build.sh                # -> bench/gpurun/gptbench.tar  (GOOS=wasip1 build + pack)
# correctness (tiny, ~4 min, no GPU lock needed):
bin/gpurun run -no-log bench/gpurun/gptbench.tar -- -mode check
# timed run (takes the shared GPU lock, retrying every 30 s):
bench/gpurun/locked.sh bin/gpurun run -in bench/data bench/gpurun/gptbench.tar -- -steps 1000
# profile / host-overhead:
bench/gpurun/locked.sh bin/gpurun run -no-log -in bench/data bench/gpurun/gptbench.tar -- -mode profile
bench/gpurun/locked.sh bin/gpurun run -no-log -in bench/data bench/gpurun/gptbench.tar -- -mode overhead
```
Needs GPU access (outside the Bash sandbox) and GOCACHE set for sandboxed builds. Only guest/gpu was used, unmodified; ABI untouched.
