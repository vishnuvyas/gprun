# Benchmark spec: byte-level GPT on Project Gutenberg (MLX vs gpurun)

Data (produced by the data agent, in bench/data/):
  train.u8  - concatenated plain-text books, raw bytes (vocab 256, no tokenizer), books separated by a 0x00 byte
  val.u8    - held-out books (disjoint), >= 4 MiB
  README.txt - source URL, book count, byte sizes, license-header stripping done, sha256 of both files
  DONE      - empty marker file written last

Model (identical in both implementations), float32 everywhere:
  GPT-style decoder: token emb (256) + learned pos emb, N_LAYER=6, D_MODEL=256, N_HEAD=4 (head dim 64),
  MLP 4x with GELU (tanh approximation), pre-LayerNorm, causal attention, final LN, tied output head (weights shared
  with token embedding), no dropout, no biases except LayerNorm. Init: N(0, 0.02), residual-out projections scaled 1/sqrt(2*N_LAYER).
  Context T=256, batch B=32 (8192 tokens/step). Optimizer AdamW lr 3e-4 (linear warmup 100 steps, then constant),
  betas (0.9, 0.95), eps 1e-8, weight decay 0.1 on matrices only, grad clip 1.0 (global norm).
  Batches: sample B random windows of T+1 bytes from train.u8 with a fixed seed (the two implementations may use different
  RNGs; that is fine, compare loss curves statistically, not bitwise).
  Run: 1000 steps. Log train loss every 50 steps and val loss (avg of 20 fixed batches) at steps 0,250,500,1000.

Metrics to report from each: steady-state tokens/s and ms/step (exclude first 20 steps warmup and compile/startup; report startup separately),
  total wall time, peak memory if measurable, loss at steps 0/250/500/1000.

Hardware: this Mac's Apple M4 GPU. THE TWO BENCHMARK TIMING RUNS MUST NOT OVERLAP (shared GPU). Before any timed run
take the lock:  mkdir /Users/Vishnu/programs/misc/cambia_analysis/gpurun/bench/.gpu-lock  (fails if held; retry every 30s)
and release after with rmdir. Debug/correctness runs with small sizes need no lock but keep them short.
