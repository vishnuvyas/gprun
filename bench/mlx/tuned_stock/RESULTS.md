# Tuned stock-MLX (fp32) results

mlx 0.33.0, M4. Same model/hparams as SPEC. Measurements were noisy (machine load avg 16-40, other GPU users):
the SAME config varied 180-204 ms/step run to run, so only paired/interleaved deltas are trusted.

| optimization | delta ms/step | verdict |
|---|---|---|
| Custom fused tanh-GELU (mx.custom_function, hand-written bwd in one compiled elementwise kernel) | about -25 to -30 (paired: nn 210/227/239 vs custom 181/197/196) | KEPT (default). nn.gelu_approx bwd = 3.5 ms/layer vs ~1 ms |
| Plain-op GELU (autodiff of the formula) | about -2 | not enough |
| mx.fast.layer_norm | 0 (nn.LayerNorm already calls it) | neutral |
| fused CE (logsumexp - take_along_axis) | 0 to -5, within noise | neutral |
| device-side batch sampling (--src dev) | 0 (data+h2d = 0.03 ms warm) | no gain, +0.5 GB |
| async_eval / eval loss only / wired limit | 0 | no gain |
| one-hot embedding | 0 to +5 | worse |
| weights stored (in,out) | 0 to +10 | worse |
| fused opt (--opt fold) | 0 to -8 within noise | neutral |
| manual / chunked-causal attention, custom SDPA bwd | +6 to +15 | worse than fast SDPA |

Profile: data pipeline is not a bottleneck. Whole step is GPU-bound. fwd 38.6 ms (about 2.3 TFLOPs, matmul-bound),
fwd+bwd 156 ms (after GELU fix), optimizer about 8 ms. Removing attention entirely (--attn none) gives 123 ms, so
attention (fwd+bwd) costs about 34 ms (6 layers x 5.7 ms): memory-bound on the [32,4,256,256] fp32 score tensors,
SDPA bwd falls back to unfused matmul+softmax. The non-attention part is near the matmul floor (about 109 ms).

Final 1000-step run (default flags = custom GELU; results_final.json): 199.0 ms/step, 41,170 tok/s under heavy
machine load; quiet-machine 200-step runs gave 180.8 ms/step (45,300 tok/s). Peak mem 2.44 GiB (was 3.65).
Baseline in same conditions: 210-239 ms. Startup 1.6 s, wall 202.9 s.

Loss (val): step0 5.5774, 250 2.5282, 500 2.2338, 1000 1.8607 (baseline 5.5774/2.5282/2.2338/1.8598). Step-0 train 5.5794.

Re-run (from bench/mlx, take ../.gpu-lock first; tuned_stock/locked.sh does it):
    ./tuned_stock/locked.sh .venv/bin/python tuned_stock/train.py --steps 1000 --data ../data --out tuned_stock/results_final.json
Exploration: tuned_stock/run.sh <flags> (150 steps; STEPS=n to change). Microbenches: ab2.py, ab3.py, mm.py, ablate.py.
