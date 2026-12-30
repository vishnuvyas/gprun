"""Custom Metal kernels (mx.fast.metal_kernel) + mx.custom_function wrappers.
All math in fp32 inside the kernels; I/O in the tensor dtype (T)."""
import mlx.core as mx

# ---------------------------------------------------------------- softmax cross-entropy (fused fwd, fused bwd)
# one threadgroup (256 threads) per row, V == 256 so one logit per thread.
_ce_fwd = mx.fast.metal_kernel(
    name="ce_fwd", input_names=["logits", "y"], output_names=["loss", "lse"],
    source="""
    uint row = threadgroup_position_in_grid.x;
    uint tid = thread_position_in_threadgroup.x;
    uint lane = thread_index_in_simdgroup;
    uint sg = simdgroup_index_in_threadgroup;
    threadgroup float red[8];
    float v = (float)logits[row * 256 + tid];
    float m = simd_max(v);
    if (lane == 0) red[sg] = m;
    threadgroup_barrier(mem_flags::mem_threadgroup);
    m = red[0];
    for (uint i = 1; i < 8; i++) m = max(m, red[i]);
    threadgroup_barrier(mem_flags::mem_threadgroup);
    float e = metal::fast::exp(v - m);
    float s = simd_sum(e);
    if (lane == 0) red[sg] = s;
    threadgroup_barrier(mem_flags::mem_threadgroup);
    s = 0.0f;
    for (uint i = 0; i < 8; i++) s += red[i];
    if (tid == 0) {
        float l = m + metal::log(s);
        lse[row] = l;
        loss[row] = l - (float)logits[row * 256 + (uint)y[row]];
    }
    """)
_ce_bwd = mx.fast.metal_kernel(
    name="ce_bwd", input_names=["logits", "y", "lse", "g"], output_names=["dlogits"],
    source="""
    uint row = threadgroup_position_in_grid.x;
    uint tid = thread_position_in_threadgroup.x;
    float p = metal::fast::exp((float)logits[row * 256 + tid] - lse[row]);
    p -= ((uint)y[row] == tid) ? 1.0f : 0.0f;
    dlogits[row * 256 + tid] = (T)(p * g[0]);
    """)


@mx.custom_function
def _ce(logits, y):
    n = logits.shape[0]
    loss, lse = _ce_fwd(inputs=[logits, y], template=[], grid=(n * 256, 1, 1), threadgroup=(256, 1, 1),
                        output_shapes=[(n,), (n,)], output_dtypes=[mx.float32, mx.float32])
    return mx.mean(loss)


@_ce.vjp
def _ce_vjp(primals, cotangent, output):
    logits, y = primals
    n = logits.shape[0]
    _, lse = _ce_fwd(inputs=[logits, y], grid=(n * 256, 1, 1), threadgroup=(256, 1, 1),
                     output_shapes=[(n,), (n,)], output_dtypes=[mx.float32, mx.float32])
    g = (cotangent / n).astype(mx.float32).reshape(1)
    (d,) = _ce_bwd(inputs=[logits, y, lse, g], template=[("T", logits.dtype)], grid=(n * 256, 1, 1),
                   threadgroup=(256, 1, 1), output_shapes=[logits.shape], output_dtypes=[logits.dtype])
    return d, mx.zeros_like(y)


def fused_ce(logits, y):
    return _ce(logits.reshape(-1, logits.shape[-1]), y.reshape(-1).astype(mx.int32))


# ---------------------------------------------------------------- fused residual-add + LayerNorm (D == 256)
# one threadgroup of 256 threads per row. outputs s=x+d, y=LN(s)*w+b, mean, rstd
_aln_fwd = mx.fast.metal_kernel(
    name="aln_fwd", input_names=["x", "d", "w", "b"], output_names=["s", "y", "mean", "rstd"],
    source="""
    uint row = threadgroup_position_in_grid.x;
    uint tid = thread_position_in_threadgroup.x;
    uint lane = thread_index_in_simdgroup;
    uint sg = simdgroup_index_in_threadgroup;
    threadgroup float red[8];
    uint o = row * 256 + tid;
    T sv = (T)((float)x[o] + (float)d[o]);   // round the residual stream like the unfused graph does
    s[o] = sv;
    float v = (float)sv;
    float t = simd_sum(v);
    if (lane == 0) red[sg] = t;
    threadgroup_barrier(mem_flags::mem_threadgroup);
    float mu = 0.0f;
    for (uint i = 0; i < 8; i++) mu += red[i];
    mu *= (1.0f / 256.0f);
    threadgroup_barrier(mem_flags::mem_threadgroup);
    float c = v - mu;
    t = simd_sum(c * c);
    if (lane == 0) red[sg] = t;
    threadgroup_barrier(mem_flags::mem_threadgroup);
    float var = 0.0f;
    for (uint i = 0; i < 8; i++) var += red[i];
    float rs = metal::precise::rsqrt(var * (1.0f / 256.0f) + 1e-5f);
    y[o] = (T)(c * rs * (float)w[tid] + (float)b[tid]);
    if (tid == 0) { mean[row] = mu; rstd[row] = rs; }
    """)
# bwd: inputs s, w, mean, rstd, dy, ds -> dx = ds + LN_bwd(dy)
_aln_bwd = mx.fast.metal_kernel(
    name="aln_bwd", input_names=["s", "w", "mean", "rstd", "dy", "ds"], output_names=["dx"],
    source="""
    uint row = threadgroup_position_in_grid.x;
    uint tid = thread_position_in_threadgroup.x;
    uint lane = thread_index_in_simdgroup;
    uint sg = simdgroup_index_in_threadgroup;
    threadgroup float red[16];
    uint o = row * 256 + tid;
    float rs = rstd[row];
    float xh = ((float)s[o] - mean[row]) * rs;
    float g = (float)dy[o] * (float)w[tid];
    float a = simd_sum(g), bb = simd_sum(g * xh);
    if (lane == 0) { red[sg] = a; red[8 + sg] = bb; }
    threadgroup_barrier(mem_flags::mem_threadgroup);
    float ma = 0.0f, mb = 0.0f;
    for (uint i = 0; i < 8; i++) { ma += red[i]; mb += red[8 + i]; }
    ma *= (1.0f / 256.0f); mb *= (1.0f / 256.0f);
    dx[o] = (T)((float)ds[o] + rs * (g - ma - xh * mb));
    """)


def _aln_fwd_call(x, d, w, b):
    n = x.size // 256
    return _aln_fwd(inputs=[x, d, w, b], template=[("T", x.dtype)], grid=(n * 256, 1, 1), threadgroup=(256, 1, 1),
                    output_shapes=[x.shape, x.shape, (n,), (n,)],
                    output_dtypes=[x.dtype, x.dtype, mx.float32, mx.float32])


@mx.custom_function
def fused_add_ln(x, d, w, b):
    s, y, _, _ = _aln_fwd_call(x, d, w, b)
    return s, y


@fused_add_ln.vjp
def _aln_vjp(primals, cotangents, outputs):
    x, d, w, b = primals
    ds, dy = cotangents
    s, y = outputs
    n = x.size // 256
    # recompute mean/rstd from s (cheap) via the stats outputs of fwd kernel would need extra residuals; use fwd again
    _, _, mean, rstd = _aln_fwd_call(x, d, w, b)
    (dx,) = _aln_bwd(inputs=[s, w, mean, rstd, dy, ds], template=[("T", x.dtype)], grid=(n * 256, 1, 1),
                     threadgroup=(256, 1, 1), output_shapes=[x.shape], output_dtypes=[x.dtype])
    xh = (s - mean.reshape(x.shape[:-1] + (1,)).astype(s.dtype)) * rstd.reshape(x.shape[:-1] + (1,)).astype(s.dtype)
    dw = (dy * xh).reshape(-1, 256).astype(mx.float32).sum(0).astype(w.dtype)
    db = dy.reshape(-1, 256).astype(mx.float32).sum(0).astype(b.dtype)
    return dx, dx, dw, db


# ---------------------------------------------------------------- GELU (tanh) fwd / bwd; saves only the input
_gelu_fwd = mx.fast.metal_kernel(
    name="gelu_fwd", input_names=["h"], output_names=["y"],
    source="""
    uint i = thread_position_in_grid.x;
    float x = (float)h[i];
    float u = 0.7978845608028654f * (x + 0.044715f * x * x * x);
    y[i] = (T)(0.5f * x * (1.0f + metal::precise::tanh(u)));
    """)
_gelu_bwd = mx.fast.metal_kernel(
    name="gelu_bwd", input_names=["h", "dy"], output_names=["dh"],
    source="""
    uint i = thread_position_in_grid.x;
    float x = (float)h[i];
    float u = 0.7978845608028654f * (x + 0.044715f * x * x * x);
    float t = metal::precise::tanh(u);
    float du = 0.7978845608028654f * (1.0f + 3.0f * 0.044715f * x * x);
    dh[i] = (T)((float)dy[i] * (0.5f * (1.0f + t) + 0.5f * x * (1.0f - t * t) * du));
    """)


@mx.custom_function
def fused_gelu(h):
    (y,) = _gelu_fwd(inputs=[h], template=[("T", h.dtype)], grid=(h.size, 1, 1), threadgroup=(256, 1, 1),
                     output_shapes=[h.shape], output_dtypes=[h.dtype])
    return y


@fused_gelu.vjp
def _gelu_vjp(primals, cotangent, output):
    h = primals[0] if isinstance(primals, (tuple, list)) else primals
    (dh,) = _gelu_bwd(inputs=[h, cotangent], template=[("T", h.dtype)], grid=(h.size, 1, 1), threadgroup=(256, 1, 1),
                      output_shapes=[h.shape], output_dtypes=[h.dtype])
    return dh


# ---------------------------------------------------------------- causal attention backward (flash-style, simdgroup_matrix)
# shapes fixed: T=256, HD=64. Q,K,V,dO: (B,H,T,64). Compute in fp32 fragments, I/O in T dtype.
# kernel 1 (dq): threadgroup = 32 queries (4 simdgroups x 8 rows) x one (b,h); pass1 -> logsumexp L, pass2 -> dQ
# kernel 2 (dkv): threadgroup = 32 keys x one (b,h); loops over 16-query tiles >= key block; accumulates dK,dV
_ATT_HDR = """
#include <metal_simdgroup_matrix>
using namespace metal;
"""
_ATT_DQ = """
    const float scale = 0.125f;
    uint tid = thread_position_in_threadgroup.x;
    uint sg = simdgroup_index_in_threadgroup;
    uint lane = thread_index_in_simdgroup;
    uint qb = threadgroup_position_in_grid.x;
    uint bh = threadgroup_position_in_grid.y;
    size_t base = (size_t)bh * 256 * 64;
    threadgroup float Qs[32 * 64];
    threadgroup float dOs[32 * 64];
    threadgroup float Ks[16 * 64];
    threadgroup float Vs[16 * 64];
    threadgroup float Sc[4 * 128];
    threadgroup float Sd[4 * 128];
    for (uint i = tid; i < 2048; i += 128) {
        Qs[i] = (float)q[base + qb * 32 * 64 + i];
        dOs[i] = (float)dO[base + qb * 32 * 64 + i];
    }
    uint r = lane >> 2;                 // row within this simdgroup's 8 rows
    uint cb = (lane & 3) * 4;           // first of 4 columns handled by this lane
    uint qrow = qb * 32 + sg * 8 + r;   // global query index
    float m = -INFINITY, l = 0.0f;
    uint ntile = 2 * qb + 2;            // 16-key tiles covering keys <= qb*32+31
    // ---- pass 1: row max / sum
    for (uint t = 0; t < ntile; t++) {
        threadgroup_barrier(mem_flags::mem_threadgroup);
        for (uint i = tid; i < 1024; i += 128) Ks[i] = (float)k[base + t * 16 * 64 + i];
        threadgroup_barrier(mem_flags::mem_threadgroup);
        simdgroup_float8x8 s0 = make_filled_simdgroup_matrix<float, 8, 8>(0.f);
        simdgroup_float8x8 s1 = make_filled_simdgroup_matrix<float, 8, 8>(0.f);
        for (uint kk = 0; kk < 8; kk++) {
            simdgroup_float8x8 a, b0, b1;
            simdgroup_load(a, Qs + sg * 8 * 64 + kk * 8, 64);
            simdgroup_load(b0, Ks + kk * 8, 64, ulong2(0, 0), true);
            simdgroup_load(b1, Ks + 8 * 64 + kk * 8, 64, ulong2(0, 0), true);
            simdgroup_multiply_accumulate(s0, a, b0, s0);
            simdgroup_multiply_accumulate(s1, a, b1, s1);
        }
        simdgroup_store(s0, Sc + sg * 128, 16);
        simdgroup_store(s1, Sc + sg * 128 + 8, 16);
        simdgroup_barrier(mem_flags::mem_threadgroup);
        float v[4]; float ml = -INFINITY;
        for (uint e = 0; e < 4; e++) {
            uint key = t * 16 + cb + e;
            v[e] = (key <= qrow) ? Sc[sg * 128 + r * 16 + cb + e] * scale : -INFINITY;
            ml = max(ml, v[e]);
        }
        ml = max(ml, simd_shuffle_xor(ml, 1)); ml = max(ml, simd_shuffle_xor(ml, 2));
        float mn = max(m, ml);
        float ps = 0.0f;
        for (uint e = 0; e < 4; e++) ps += exp(v[e] - mn);
        ps += simd_shuffle_xor(ps, 1); ps += simd_shuffle_xor(ps, 2);
        l = l * exp(m - mn) + ps; m = mn;
        simdgroup_barrier(mem_flags::mem_threadgroup);
    }
    float Lr = m + log(l);
    if ((lane & 3) == 0) Lout[(size_t)bh * 256 + qrow] = Lr;
    float Dr = Dv[(size_t)bh * 256 + qrow];
    simdgroup_float8x8 dQa[8];
    for (uint j = 0; j < 8; j++) dQa[j] = make_filled_simdgroup_matrix<float, 8, 8>(0.f);
    // ---- pass 2
    for (uint t = 0; t < ntile; t++) {
        threadgroup_barrier(mem_flags::mem_threadgroup);
        for (uint i = tid; i < 1024; i += 128) {
            Ks[i] = (float)k[base + t * 16 * 64 + i];
            Vs[i] = (float)v[base + t * 16 * 64 + i];
        }
        threadgroup_barrier(mem_flags::mem_threadgroup);
        simdgroup_float8x8 s0 = make_filled_simdgroup_matrix<float, 8, 8>(0.f);
        simdgroup_float8x8 s1 = make_filled_simdgroup_matrix<float, 8, 8>(0.f);
        simdgroup_float8x8 d0 = make_filled_simdgroup_matrix<float, 8, 8>(0.f);
        simdgroup_float8x8 d1 = make_filled_simdgroup_matrix<float, 8, 8>(0.f);
        for (uint kk = 0; kk < 8; kk++) {
            simdgroup_float8x8 a, b0, b1, c, e0, e1;
            simdgroup_load(a, Qs + sg * 8 * 64 + kk * 8, 64);
            simdgroup_load(b0, Ks + kk * 8, 64, ulong2(0, 0), true);
            simdgroup_load(b1, Ks + 8 * 64 + kk * 8, 64, ulong2(0, 0), true);
            simdgroup_multiply_accumulate(s0, a, b0, s0);
            simdgroup_multiply_accumulate(s1, a, b1, s1);
            simdgroup_load(c, dOs + sg * 8 * 64 + kk * 8, 64);
            simdgroup_load(e0, Vs + kk * 8, 64, ulong2(0, 0), true);
            simdgroup_load(e1, Vs + 8 * 64 + kk * 8, 64, ulong2(0, 0), true);
            simdgroup_multiply_accumulate(d0, c, e0, d0);
            simdgroup_multiply_accumulate(d1, c, e1, d1);
        }
        simdgroup_store(s0, Sc + sg * 128, 16);
        simdgroup_store(s1, Sc + sg * 128 + 8, 16);
        simdgroup_store(d0, Sd + sg * 128, 16);
        simdgroup_store(d1, Sd + sg * 128 + 8, 16);
        simdgroup_barrier(mem_flags::mem_threadgroup);
        for (uint e = 0; e < 4; e++) {
            uint idx = r * 16 + cb + e;
            uint key = t * 16 + cb + e;
            float p = (key <= qrow) ? exp(Sc[sg * 128 + idx] * scale - Lr) : 0.0f;
            Sd[sg * 128 + idx] = p * (Sd[sg * 128 + idx] - Dr);
        }
        simdgroup_barrier(mem_flags::mem_threadgroup);
        for (uint kk = 0; kk < 2; kk++) {
            simdgroup_float8x8 ds;
            simdgroup_load(ds, Sd + sg * 128 + kk * 8, 16);
            for (uint j = 0; j < 8; j++) {
                simdgroup_float8x8 bk;
                simdgroup_load(bk, Ks + kk * 8 * 64 + j * 8, 64);
                simdgroup_multiply_accumulate(dQa[j], ds, bk, dQa[j]);
            }
        }
    }
    // write dQ
    for (uint j = 0; j < 8; j++) {
        simdgroup_store(dQa[j], Sc + sg * 128, 8);
        simdgroup_barrier(mem_flags::mem_threadgroup);
        for (uint e = 0; e < 2; e++) {
            uint idx = lane * 2 + e; uint rr = idx >> 3, cc = idx & 7;
            dq[base + (size_t)(qb * 32 + sg * 8 + rr) * 64 + j * 8 + cc] = (T)(Sc[sg * 128 + idx] * scale);
        }
        simdgroup_barrier(mem_flags::mem_threadgroup);
    }
"""
_ATT_DKV = """
    const float scale = 0.125f;
    uint tid = thread_position_in_threadgroup.x;
    uint sg = simdgroup_index_in_threadgroup;
    uint lane = thread_index_in_simdgroup;
    uint kb = threadgroup_position_in_grid.x;
    uint bh = threadgroup_position_in_grid.y;
    size_t base = (size_t)bh * 256 * 64;
    threadgroup float Ks[32 * 64];
    threadgroup float Vs[32 * 64];
    threadgroup float Qs[16 * 64];
    threadgroup float dOs[16 * 64];
    threadgroup float Sc[4 * 128];
    threadgroup float Sd[4 * 128];
    for (uint i = tid; i < 2048; i += 128) {
        Ks[i] = (float)k[base + kb * 32 * 64 + i];
        Vs[i] = (float)v[base + kb * 32 * 64 + i];
    }
    simdgroup_float8x8 dKa[8], dVa[8];
    for (uint j = 0; j < 8; j++) {
        dKa[j] = make_filled_simdgroup_matrix<float, 8, 8>(0.f);
        dVa[j] = make_filled_simdgroup_matrix<float, 8, 8>(0.f);
    }
    for (uint q0 = kb * 32; q0 < 256; q0 += 16) {
        threadgroup_barrier(mem_flags::mem_threadgroup);
        for (uint i = tid; i < 1024; i += 128) {
            Qs[i] = (float)q[base + q0 * 64 + i];
            dOs[i] = (float)dO[base + q0 * 64 + i];
        }
        threadgroup_barrier(mem_flags::mem_threadgroup);
        simdgroup_float8x8 s0 = make_filled_simdgroup_matrix<float, 8, 8>(0.f);
        simdgroup_float8x8 s1 = make_filled_simdgroup_matrix<float, 8, 8>(0.f);
        simdgroup_float8x8 d0 = make_filled_simdgroup_matrix<float, 8, 8>(0.f);
        simdgroup_float8x8 d1 = make_filled_simdgroup_matrix<float, 8, 8>(0.f);
        for (uint kk = 0; kk < 8; kk++) {
            simdgroup_float8x8 a, b0, b1, c, e0, e1;
            simdgroup_load(a, Ks + sg * 8 * 64 + kk * 8, 64);
            simdgroup_load(b0, Qs + kk * 8, 64, ulong2(0, 0), true);
            simdgroup_load(b1, Qs + 8 * 64 + kk * 8, 64, ulong2(0, 0), true);
            simdgroup_multiply_accumulate(s0, a, b0, s0);
            simdgroup_multiply_accumulate(s1, a, b1, s1);
            simdgroup_load(c, Vs + sg * 8 * 64 + kk * 8, 64);
            simdgroup_load(e0, dOs + kk * 8, 64, ulong2(0, 0), true);
            simdgroup_load(e1, dOs + 8 * 64 + kk * 8, 64, ulong2(0, 0), true);
            simdgroup_multiply_accumulate(d0, c, e0, d0);
            simdgroup_multiply_accumulate(d1, c, e1, d1);
        }
        simdgroup_store(s0, Sc + sg * 128, 16);
        simdgroup_store(s1, Sc + sg * 128 + 8, 16);
        simdgroup_store(d0, Sd + sg * 128, 16);
        simdgroup_store(d1, Sd + sg * 128 + 8, 16);
        simdgroup_barrier(mem_flags::mem_threadgroup);
        for (uint e = 0; e < 4; e++) {
            uint idx = lane + 32 * e;
            uint r = idx >> 4, c = idx & 15;
            uint key = kb * 32 + sg * 8 + r, qi = q0 + c;
            float p = (qi >= key) ? exp(Sc[sg * 128 + idx] * scale - Lin[(size_t)bh * 256 + qi]) : 0.0f;
            Sc[sg * 128 + idx] = p;
            Sd[sg * 128 + idx] = p * (Sd[sg * 128 + idx] - Dv[(size_t)bh * 256 + qi]);
        }
        simdgroup_barrier(mem_flags::mem_threadgroup);
        for (uint kk = 0; kk < 2; kk++) {
            simdgroup_float8x8 pf, dsf;
            simdgroup_load(pf, Sc + sg * 128 + kk * 8, 16);
            simdgroup_load(dsf, Sd + sg * 128 + kk * 8, 16);
            for (uint j = 0; j < 8; j++) {
                simdgroup_float8x8 bo, bq;
                simdgroup_load(bo, dOs + kk * 8 * 64 + j * 8, 64);
                simdgroup_load(bq, Qs + kk * 8 * 64 + j * 8, 64);
                simdgroup_multiply_accumulate(dVa[j], pf, bo, dVa[j]);
                simdgroup_multiply_accumulate(dKa[j], dsf, bq, dKa[j]);
            }
        }
    }
    for (uint j = 0; j < 8; j++) {
        for (uint w = 0; w < 2; w++) {
            simdgroup_store(w == 0 ? dKa[j] : dVa[j], Sc + sg * 128, 8);
            simdgroup_barrier(mem_flags::mem_threadgroup);
            for (uint e = 0; e < 2; e++) {
                uint idx = lane * 2 + e; uint rr = idx >> 3, cc = idx & 7;
                size_t o = base + (size_t)(kb * 32 + sg * 8 + rr) * 64 + j * 8 + cc;
                if (w == 0) dk[o] = (T)(Sc[sg * 128 + idx] * scale); else dv[o] = (T)Sc[sg * 128 + idx];
            }
            simdgroup_barrier(mem_flags::mem_threadgroup);
        }
    }
"""
_att_dq = mx.fast.metal_kernel(name="att_dq", input_names=["q", "k", "v", "dO", "Dv"],
                               output_names=["dq", "Lout"], source=_ATT_DQ, header=_ATT_HDR)
_att_dkv = mx.fast.metal_kernel(name="att_dkv", input_names=["q", "k", "v", "dO", "Dv", "Lin"],
                                output_names=["dk", "dv"], source=_ATT_DKV, header=_ATT_HDR)


@mx.custom_function
def fused_attn(q, k, v):
    return mx.fast.scaled_dot_product_attention(q, k, v, scale=0.125, mask="causal")


@fused_attn.vjp
def _attn_vjp(primals, cotangent, output):
    q, k, v = primals
    B_, H_ = q.shape[0], q.shape[1]
    do = cotangent
    Dv = (do.astype(mx.float32) * output.astype(mx.float32)).sum(-1)  # (B,H,T)
    grid = (128 * 8, B_ * H_, 1)
    dq, L = _att_dq(inputs=[q, k, v, do, Dv], template=[("T", q.dtype)], grid=grid, threadgroup=(128, 1, 1),
                    output_shapes=[q.shape, (B_, H_, 256)], output_dtypes=[q.dtype, mx.float32])
    dk, dv = _att_dkv(inputs=[q, k, v, do, Dv, L], template=[("T", q.dtype)], grid=grid, threadgroup=(128, 1, 1),
                      output_shapes=[q.shape, q.shape], output_dtypes=[q.dtype, q.dtype])
    return dq, dk, dv
