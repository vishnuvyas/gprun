# MLX benchmark results (byte-level GPT, SPEC.md, float32, Apple M4)

Versions: mlx 0.33.0 (mlx-metal 0.33.0), numpy 2.6.0, CPython 3.12.12. Params 4.86M (tied head).
Implementation: train.py. nn.value_and_grad, whole step (fwd+bwd+clip+AdamW w/ bias correction) under mx.compile,
mx.eval each step. WD 0.1 on all ndim>=2 tensors (incl. embeddings, nanoGPT-style); LayerNorm params excluded.
Steady state = steps 20..999 (val evals excluded). Startup = process start to end of step 0 (incl. import, compile, val@0).

| variant | ms/step | tokens/s | startup | peak mem | wall total |
|---|---|---|---|---|---|
| sdpa (mx.fast.scaled_dot_product_attention, causal) | 209.7 | 39,064 | 1.36 s | 3.65 GiB | 216.7 s |
| manual (matmul + additive mask + softmax) | 223.2 | 36,710 | 1.82 s | 2.91 GiB | 231.3 s |

Loss (val = mean of 20 fixed batches / train = single batch at that step; last train log is step 999):
| step | val sdpa | val manual | train sdpa | train manual |
|---|---|---|---|---|
| 0 | 5.5774 | 5.5774 | 5.5794 | 5.5794 |
| 250 | 2.5282 | 2.5282 | 2.4768 | 2.4768 |
| 500 | 2.2338 | 2.2338 | 2.1108 | 2.1108 |
| 1000 | 1.8598 | 1.8602 | 1.7767 | 1.7757 |

Re-run (from bench/mlx, holds no lock itself; take ../.gpu-lock first):
    uv venv .venv --python 3.12 && uv pip install --python .venv/bin/python mlx numpy
    .venv/bin/python train.py --attn sdpa   --out results_sdpa.json
    .venv/bin/python train.py --attn manual --out results_manual.json
