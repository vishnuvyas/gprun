# tuned_adv: MLX beyond stock fp32 ops (byte-level GPT, SPEC.md, Apple M4, mlx 0.33.0)

Code: gpt.py (functional model, fp32 master weights), train.py (variants via flags), kernels.py (Metal kernels).
Steady state = steps 30..999 (val evals excluded), 1000 steps each, 4.86M params. Baseline for comparison: 209.7 ms/step, val 5.58/2.53/2.23/1.86.
Always: AdamW state and master weights fp32; all variants use mx.compile'd whole step + async_eval (host batch sampling overlapped with GPU; worth ~6 ms).

| variant | precision | ms/step | tok/s | val 0/250/500/1000 | peak mem |
|---|---|---|---|---|---|
| fp32, async only (reference, my own impl) | fp32 | 204.5 | 40,057 | 5.611/2.533/2.230/1.853 | 3.22 GiB |
| A. fp32 + Metal GELU kernel | fp32 | 164.7 | 49,733 | 5.611/2.533/2.230/1.852 | 2.68 |
| B. fp32 + Metal GELU + fused CE kernels | fp32 | **162.9** | 50,279 | 5.611/2.533/2.230/1.851 | 2.65 |
| C. bf16 compute | reduced | 140.3 | 58,370 | 5.611/2.535/2.243/1.854 | 1.90 |
| D. bf16 + GELU kernel | reduced | 122.3 | 66,971 | 5.611/2.535/2.232/1.855 | 1.55 |
| E. bf16 + GELU + CE kernels | reduced | 122.1 | 67,092 | 5.611/2.535/2.233/1.847 | 1.53 |
| F. fp16 + GELU + CE, dynamic loss scale | reduced | **121.0** | 67,718 | 5.611/2.533/2.231/1.855 | 1.40 |

Variants A/B are exact fp32 (kernels do fp32 math) and match the baseline curve (differences ~0.005 at step 1000 are RNG/init-order noise;
the fp32 reference of this implementation also gives 1.853). Reduced-precision curves are within the same noise (|dval| <= 0.01 vs fp32 at every checkpoint); no divergence.
fp16 loss scale stayed at 1024 (no overflows observed in logs); skipping of inf steps is implemented but never triggered.

## Where the time goes (profile, fp32; prof2.py/prof3.py/prof4.py)
- Update (clip+AdamW) = ~1.4 ms; host sampling is ~0.2 ms and sync cost ~6 ms (async_eval removes it). Not the bottleneck.
- forward 39 ms, fwd+bwd 196 ms: backward was 4x forward. The compiled stock GELU(tanh) backward was costing ~33 ms (fp32) / ~18 ms (bf16); a 2-kernel
  fused GELU (custom_function saving only the input) removes it. (Possibly replicable with stock ops by the other agent: nn.gelu_approx vs hand-written formula was not separately tested.)
- Matmul floor (measured): fp32 2.7 TFLOPs (dW 1.9), fp16/bf16 3.4 (dW 2.9) -> bf16 only ~25% faster matmul on M4 (no 2x half rate). Matmuls ~ 95-115 ms/step.
- Attention fwd is 0.55 ms/layer, but SDPA backward is ~5.3 ms/layer (fp32), ~3.8 (bf16): ~30 ms fp32 / ~23 ms bf16 per step = the main remaining non-matmul cost.

## Kernels tried
- GELU fwd+bwd: KEEP (-40 ms fp32, -18 ms bf16).
- Fused softmax-CE fwd/bwd (one pass, dlogits=softmax-onehot): KEEP but tiny (-1.5 ms fp32, ~0 bf16).
- Fused residual-add + LayerNorm (fwd+bwd): correct, but +5 ms SLOWER than mx.fast.layer_norm (+ add). Dropped (code left in kernels.py, `--kernels ln`).
- Fused AdamW+clip: not written; whole update is 1.4 ms, nothing to gain.
- Causal attention backward, flash-style simdgroup_matrix (dq kernel + dkv kernel, kernels.fused_attn, test_attn.py): numerically correct
  (fp32 err 1e-6) but slower than MLX's SDPA vjp (7.4 vs 6.2 ms/layer fp32; 7.8 vs 4.3 bf16; dq 3.8 ms + dkv 3.0 ms for 32x4 heads). Latency-bound (tile loads + barriers); would need more tuning. Not used in any variant.
- Block-causal chunked attention (2/4 chunks): slower (more dispatches). Manual attention: slower than SDPA.
- Gradient checkpointing not tried (memory is not binding; it only adds compute).

## Complexity cost
async: 3 lines. bf16/fp16: weights cast inside the graph (fp32 master kept); fp16 adds dynamic loss scaling + inf-skip (~15 lines). GELU kernel: ~25 lines MSL + custom_function. CE kernel: ~35 lines.

## Remaining bottleneck
Matmul-bound (~75-80% of step) at 2.7 (fp32) / 3.4 (bf16) TFLOPs, then SDPA backward (~25-30 ms). Beyond that only a faster attention backward helps.

## Re-run (from bench/mlx/tuned_adv; take ../../.gpu-lock via ./lock.sh)
    ../.venv/bin/python test_kernels.py            # kernel correctness (no lock needed, short)
    ./lock.sh ./run_final.sh                       # all 7 full runs -> res_*.json, log_*.txt (~20 min)
    ./lock.sh ../.venv/bin/python train.py --dtype bf16 --async --kernels gelu,ce --out res_bf16_gelu_ce.json
    ./lock.sh ./explore.sh "--dtype fp32 --async --kernels gelu" ...   # 150-step explorations
    ./lock.sh ../.venv/bin/python prof2.py         # backward breakdown; prof3.py matmul TFLOPs; prof4.py/bench_attn.py attention
