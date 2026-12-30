"""Join out/ours_*.json and out/mlx_*.json into markdown tables (median over runs of the per-run medians)."""
import json, glob, statistics as st
ours_runs = [json.load(open(f)) for f in sorted(glob.glob("out/ours_*.json"))]
mlx_runs = [json.load(open(f)) for f in sorted(glob.glob("out/mlx_*.json"))]
def agg_o(name_sub):
    ms = []
    for run in ours_runs:
        for r in run:
            if r["Name"].startswith(name_sub):
                ms.append(r["MsMed"]); break
    assert ms, name_sub
    return st.median(ms), min(ms), max(ms)
def agg_m(key):
    ms = [run[key]["ms"] for run in mlx_runs]
    return st.median(ms), min(ms), max(ms)
def cnt(name_sub):
    for r in ours_runs[0]:
        if r["Name"].startswith(name_sub): return r["Count"]
def comb(*parts):  # sum of (agg, mult) -> (med,min,max)
    return tuple(sum(p[0][i] * p[1] for p in parts) for i in range(3))
O = agg_o; M = agg_m
rows = []  # (label, ours(ms/disp-group), mlx, count, flops)
def row(label, o, m, n, fl=0.0):
    rows.append((label, o, m, n, fl))
mm = [  # ours name, mlx key, count, flops
 ("qkv ", "qkv fwd stock x@W.T", 6, 2*8192*256*768), ("wo ", "wo fwd stock x@W.T", 6, 2*8192*256*256),
 ("fc+gelu", "fc fwd stock x@W.T", 6, 2*8192*256*1024), ("proj ", "proj fwd stock x@W.T", 6, 2*8192*256*1024),
 ("head ", "head fwd stock x@W.T", 1, 2*8192*256*256),
 ("dxf", "head dX stock g@W", 1, 2*8192*256*256), ("dwte_head", "head dW stock g.T@x", 1, 2*8192*256*256),
 ("dh+gelu'", "proj dX stock g@W", 6, 2*8192*256*1024), ("dWproj", "proj dW stock g.T@x", 6, 2*8192*256*1024),
 ("dc ", "fc dX stock g@W", 6, 2*8192*256*1024), ("dWfc", "fc dW stock g.T@x", 6, 2*8192*256*1024),
 ("datt", "wo dX stock g@W", 6, 2*8192*256*256), ("dWo", "wo dW stock g.T@x", 6, 2*8192*256*256),
 ("da ", "qkv dX stock g@W", 6, 2*8192*256*768), ("dWqkv", "qkv dW stock g.T@x", 6, 2*8192*256*768)]
for on, mk, n, fl in mm:
    row(on.strip(), O(on), M(mk), n, fl)
afw = comb((O("attn_S"),1),(O("sm_fwd"),1),(O("attn_PV"),1))
row("attention fwd (S+softmax+PV)", afw, M("attn fwd sdpa"), 6)
abw = comb((O("attn_dP"),1),(O("sm_bwd"),1),(O("attn_dV"),1),(O("attn_dQ"),1),(O("attn_dK"),1))
fb = M("attn fwd+bwd sdpa"); f = M("attn fwd sdpa")
row("attention bwd (dP+softmax_bwd+dV+dQ+dK)", abw, tuple(fb[i]-f[i] for i in range(3)), 6)
row("LayerNorm fwd", O("ln_fwd"), M("ln fwd fast"), 13)
lf, lfb = M("ln fwd fast"), M("ln fwd+bwd fast")
row("LayerNorm bwd (ln_bwd + gamma/beta kernel)", comb((O("ln_bwd"),1),(O("ln_gb_bwd"),1)), tuple(lfb[i]-lf[i] for i in range(3)), 13)
ge1 = (O("fc+gelu")[0]-O("fc plain")[0],)*3
ge2 = (O("dh+gelu'")[0]-O("dh plain")[0],)*3
row("GELU fwd (ours: epilogue delta in fc)", ge1, M("gelu fwd custom [N,1024]"), 6)
row("GELU bwd (ours: epilogue delta in dh)", ge2, M("gelu bwd compiled [N,1024]"), 6)
row("residual adds fwd (ours fused in wo/proj)", (0,0,0), M("residual add [N,256]"), 12)
row("cross-entropy fwd+bwd (+loss_sum)", comb((O("ce fwd"),1),(O("loss_sum"),1)), M("ce fwd+bwd nn.losses"), 1)
row("embedding fwd+bwd", comb((O("emb_fwd"),1),(O("emb_bwd_wte"),1),(O("emb_bwd_wpe"),1)), M("emb fwd+bwd"), 1)
row("grad-norm+clip+AdamW", comb((O("gn_partial"),1),(O("gn_final"),1),(O("adamw"),1)), M("adamw+clip tree compiled"), 1)
print("| op (per call) | ours ms [min-max] | MLX ms [min-max] | ours/MLX | n/step | ours ms/step | MLX ms/step | ours TFLOP/s | MLX TFLOP/s |")
print("|---|---|---|---|---|---|---|---|---|")
to = tm = 0
sub = {}
for label, o, m, n, fl in rows:
    to += o[0]*n; tm += m[0]*n
    tf_o = f"{fl/o[0]/1e9:.2f}" if fl else ""
    tf_m = f"{fl/m[0]/1e9:.2f}" if fl else ""
    ratio = f"{o[0]/m[0]:.1f}x" if m[0] > 0 and o[0] > 0 else "-"
    print(f"| {label} | {o[0]:.3f} [{o[1]:.3f}-{o[2]:.3f}] | {m[0]:.3f} [{m[1]:.3f}-{m[2]:.3f}] | {ratio} | {n} | {o[0]*n:.1f} | {m[0]*n:.1f} | {tf_o} | {tf_m} |")
print(f"| **SUM** | | | {to/tm:.2f}x | | **{to:.1f}** | **{tm:.1f}** | | |")
mmo = sum(o[0]*n for (l,o,m,n,fl) in rows if fl); mmm = sum(m[0]*n for (l,o,m,n,fl) in rows if fl)
print(f"\nmatmul-only (15 weight matmuls): ours {mmo:.1f} ms/step, MLX {mmm:.1f} ms/step; non-matmul ours {to-mmo:.1f}, MLX {tm-mmm:.1f}")
# per-run sums of ours
print("ours full-kernel-list sum per run:", [round(sum(r['StepMs'] for r in run),1) for run in ours_runs])
print("\nOurs raw kernels (median of runs):")
print("| kernel | ms/dispatch [min-max] | TFLOP/s (nominal) | GB/s (nominal) | n/step | ms/step | % of our 4096^3 | % of MLX 4096^3 |")
print("|---|---|---|---|---|---|---|---|")
ref_o = 2*4096**3/O("REF our mm 4096")[0]/1e9; ref_m = 2*4096**3/M("REF mm 4096^3 NN")[0]/1e9
for r in ours_runs[0]:
    o = O(r["Name"])
    tf = r["Flops"]/o[0]/1e9; gb = r["Bytes"]/o[0]/1e6
    print(f"| {r['Name']} | {o[0]:.4f} [{o[1]:.4f}-{o[2]:.4f}] | {tf:.2f} | {gb:.0f} | {r['Count']} | {o[0]*r['Count']:.2f} | {100*tf/ref_o:.0f}% | {100*tf/ref_m:.0f}% |" if r["Flops"] else
          f"| {r['Name']} | {o[0]:.4f} [{o[1]:.4f}-{o[2]:.4f}] | | {gb:.0f} | {r['Count']} | {o[0]*r['Count']:.2f} | | |")
print("\nMLX raw (median of runs):")
for k in mlx_runs[0]:
    m = M(k); print(f"| {k} | {m[0]:.4f} [{m[1]:.4f}-{m[2]:.4f}] | {mlx_runs[0][k]['tflops']:.2f} TFLOP/s | {mlx_runs[0][k]['gbps']:.0f} GB/s |")
