// Embedding, LayerNorm, softmax-cross-entropy, grad-norm, AdamW kernels.
const B: u32 = __B__;
const T: u32 = __T__;
const D: u32 = __D__;
const V: u32 = __V__;
const N: u32 = __N__;
const PN: u32 = __PN__;
const NDECAY: u32 = __NDECAY__;
const WTE: u32 = __WTE__;
const WPE: u32 = __WPE__;

struct U { p0: u32, p1: u32, p2: u32, p3: u32, p4: u32, p5: u32, p6: u32, p7: u32, p8: u32, p9: u32, p10: u32, p11: u32 }

// step buffer: [0]=lr(f32) [1]=1/(1-b1^t) [2]=1/(1-b2^t) [3]=loss slot, tokens (packed bytes) from word 8
@group(0) @binding(0) var<storage, read>       st: array<u32>;

fn tokbyte(i: u32) -> u32 { return (st[8u + (i >> 2u)] >> ((i & 3u) * 8u)) & 255u; }

var<workgroup> red: array<f32, __D__>;
fn block_sum(v: f32, li: u32) -> f32 {
  red[li] = v;
  workgroupBarrier();
  for (var s = D / 2u; s > 0u; s = s / 2u) {
    if (li < s) { red[li] += red[li + s]; }
    workgroupBarrier();
  }
  let r = red[0];
  workgroupBarrier();
  return r;
}
fn block_max(v: f32, li: u32) -> f32 {
  red[li] = v;
  workgroupBarrier();
  for (var s = D / 2u; s > 0u; s = s / 2u) {
    if (li < s) { red[li] = max(red[li], red[li + s]); }
    workgroupBarrier();
  }
  let r = red[0];
  workgroupBarrier();
  return r;
}

// ---- embedding ----
@group(0) @binding(1) var<storage, read>       e_P: array<f32>;
@group(0) @binding(2) var<storage, read_write> e_out: array<f32>;
@compute @workgroup_size(__D__)
fn emb_fwd(@builtin(workgroup_id) wg: vec3<u32>, @builtin(local_invocation_index) d: u32) {
  let n = wg.x;
  let b = n / T; let t = n % T;
  let tok = tokbyte(b * (T + 1u) + t);
  e_out[n * D + d] = e_P[WTE + tok * D + d] + e_P[WPE + t * D + d];
}

@group(0) @binding(1) var<storage, read>       eb_dx: array<f32>;
@group(0) @binding(2) var<storage, read_write> eb_G: array<f32>;
// one workgroup per vocab id; adds into G (head grad already written there)
@compute @workgroup_size(__D__)
fn emb_bwd_wte(@builtin(workgroup_id) wg: vec3<u32>, @builtin(local_invocation_index) d: u32) {
  let v = wg.x;
  var acc = 0.0;
  for (var n = 0u; n < N; n++) {
    let b = n / T; let t = n % T;
    if (tokbyte(b * (T + 1u) + t) == v) { acc += eb_dx[n * D + d]; }
  }
  eb_G[WTE + v * D + d] += acc;
}
@compute @workgroup_size(__D__)
fn emb_bwd_wpe(@builtin(workgroup_id) wg: vec3<u32>, @builtin(local_invocation_index) d: u32) {
  let t = wg.x;
  var acc = 0.0;
  for (var b = 0u; b < B; b++) { acc += eb_dx[(b * T + t) * D + d]; }
  eb_G[WPE + t * D + d] = acc;
}

// ---- LayerNorm ----  (one workgroup per row)
@group(0) @binding(1) var<storage, read>       lf_x: array<f32>;
@group(0) @binding(2) var<storage, read>       lf_P: array<f32>;
@group(0) @binding(3) var<storage, read_write> lf_y: array<f32>;
@group(0) @binding(4) var<storage, read_write> lf_stats: array<f32>;
@group(0) @binding(5) var<uniform>             lf_u: U; // p0 = gamma offset (beta at +D)
@compute @workgroup_size(__D__)
fn ln_fwd(@builtin(workgroup_id) wg: vec3<u32>, @builtin(local_invocation_index) d: u32) {
  let n = wg.x;
  let x = lf_x[n * D + d];
  let mean = block_sum(x, d) / f32(D);
  let xc = x - mean;
  let var_ = block_sum(xc * xc, d) / f32(D);
  let rstd = inverseSqrt(var_ + 1e-5);
  lf_y[n * D + d] = xc * rstd * lf_P[lf_u.p0 + d] + lf_P[lf_u.p0 + D + d];
  if (d == 0u) { lf_stats[2u * n] = mean; lf_stats[2u * n + 1u] = rstd; }
}

@group(0) @binding(1) var<storage, read>       lb_dy: array<f32>;
@group(0) @binding(2) var<storage, read>       lb_x: array<f32>;
@group(0) @binding(3) var<storage, read>       lb_P: array<f32>;
@group(0) @binding(4) var<storage, read>       lb_stats: array<f32>;
@group(0) @binding(5) var<storage, read>       lb_dres: array<f32>;
@group(0) @binding(6) var<storage, read_write> lb_dx: array<f32>;
@group(0) @binding(7) var<uniform>             lb_u: U; // p0 = gamma offset, p1 = has_res
@compute @workgroup_size(__D__)
fn ln_bwd(@builtin(workgroup_id) wg: vec3<u32>, @builtin(local_invocation_index) d: u32) {
  let n = wg.x;
  let mean = lb_stats[2u * n]; let rstd = lb_stats[2u * n + 1u];
  let xhat = (lb_x[n * D + d] - mean) * rstd;
  let dyg = lb_dy[n * D + d] * lb_P[lb_u.p0 + d];
  let m1 = block_sum(dyg, d) / f32(D);
  let m2 = block_sum(dyg * xhat, d) / f32(D);
  var dx = rstd * (dyg - m1 - xhat * m2);
  if (lb_u.p1 != 0u) { dx += lb_dres[n * D + d]; }
  lb_dx[n * D + d] = dx;
}

@group(0) @binding(1) var<storage, read>       lg_dy: array<f32>;
@group(0) @binding(2) var<storage, read>       lg_x: array<f32>;
@group(0) @binding(3) var<storage, read>       lg_stats: array<f32>;
@group(0) @binding(4) var<storage, read_write> lg_G: array<f32>;
@group(0) @binding(5) var<uniform>             lg_u: U; // p0 = gamma grad offset (beta at +D)
var<workgroup> sa: array<f32, 256>;
var<workgroup> sb: array<f32, 256>;
// 16 columns x 16 row lanes per workgroup
@compute @workgroup_size(256)
fn ln_gb_bwd(@builtin(workgroup_id) wg: vec3<u32>, @builtin(local_invocation_index) li: u32) {
  let col = wg.x * 16u + li % 16u;
  let lane = li / 16u;
  var ag = 0.0; var ab = 0.0;
  for (var n = lane; n < N; n += 16u) {
    let dy = lg_dy[n * D + col];
    let xhat = (lg_x[n * D + col] - lg_stats[2u * n]) * lg_stats[2u * n + 1u];
    ag += dy * xhat; ab += dy;
  }
  sa[li] = ag; sb[li] = ab;
  workgroupBarrier();
  if (li < 16u) {
    var tg = 0.0; var tb = 0.0;
    for (var l = 0u; l < 16u; l++) { tg += sa[l * 16u + li]; tb += sb[l * 16u + li]; }
    lg_G[lg_u.p0 + wg.x * 16u + li] = tg;
    lg_G[lg_u.p0 + D + wg.x * 16u + li] = tb;
  }
}

// ---- softmax cross-entropy (fwd + bwd fused); one workgroup of V=256 threads per row ----
@group(0) @binding(1) var<storage, read_write> ce_logits: array<f32>;
@group(0) @binding(2) var<storage, read_write> ce_rowloss: array<f32>;
var<workgroup> red2: array<f32, 256>;
fn red256(v: f32, li: u32, is_max: bool) -> f32 {
  red2[li] = v;
  workgroupBarrier();
  for (var s = 128u; s > 0u; s = s / 2u) {
    if (li < s) {
      if (is_max) { red2[li] = max(red2[li], red2[li + s]); } else { red2[li] += red2[li + s]; }
    }
    workgroupBarrier();
  }
  let r = red2[0];
  workgroupBarrier();
  return r;
}
@compute @workgroup_size(256)
fn ce(@builtin(workgroup_id) wg: vec3<u32>, @builtin(local_invocation_index) v: u32) {
  let n = wg.x;
  let b = n / T; let t = n % T;
  let target_ = tokbyte(b * (T + 1u) + t + 1u);
  let l = ce_logits[n * V + v];
  let mx = red256(l, v, true);
  let e = exp(l - mx);
  let s = red256(e, v, false);
  let p = e / s;
  var g = p;
  if (v == target_) { g = p - 1.0; ce_rowloss[n] = (mx + log(s)) - l; }
  ce_logits[n * V + v] = g / f32(N);
}

@group(0) @binding(1) var<storage, read>       ls_rowloss: array<f32>;
@group(0) @binding(2) var<storage, read_write> ls_hist: array<f32>;
@compute @workgroup_size(__D__)
fn loss_sum(@builtin(local_invocation_index) li: u32) {
  var a = 0.0;
  for (var n = li; n < N; n += D) { a += ls_rowloss[n]; }
  let s = block_sum(a, li);
  if (li == 0u) { ls_hist[st[3]] = s / f32(N); }
}

// ---- grad norm + AdamW ----
@group(0) @binding(1) var<storage, read>       gn_G: array<f32>;
@group(0) @binding(2) var<storage, read_write> gn_part: array<f32>;
@compute @workgroup_size(__D__)
fn gn_partial(@builtin(workgroup_id) wg: vec3<u32>, @builtin(local_invocation_index) li: u32) {
  var a = 0.0;
  let stride = 256u * D;
  for (var i = wg.x * D + li; i < PN; i += stride) { let g = gn_G[i]; a += g * g; }
  let s = block_sum(a, li);
  if (li == 0u) { gn_part[wg.x] = s; }
}

@group(0) @binding(1) var<storage, read>       gf_part: array<f32>;
@group(0) @binding(2) var<storage, read_write> gf_scal: array<f32>;
@compute @workgroup_size(__D__)
fn gn_final(@builtin(local_invocation_index) li: u32) {
  var a = 0.0;
  for (var i = li; i < 256u; i += D) { a += gf_part[i]; }
  let s = block_sum(a, li);
  if (li == 0u) {
    let norm = sqrt(s);
    gf_scal[0] = min(1.0, 1.0 / (norm + 1e-6));
    gf_scal[1] = norm;
  }
}

@group(0) @binding(1) var<storage, read_write> ad_P: array<f32>;
@group(0) @binding(2) var<storage, read>       ad_G: array<f32>;
@group(0) @binding(3) var<storage, read_write> ad_M: array<f32>;
@group(0) @binding(4) var<storage, read_write> ad_V: array<f32>;
@group(0) @binding(5) var<storage, read>       ad_scal: array<f32>;
@compute @workgroup_size(256)
fn adamw(@builtin(global_invocation_id) gid: vec3<u32>, @builtin(num_workgroups) nw: vec3<u32>) {
  let i = gid.x;
  if (i >= PN) { return; }
  let lr = bitcast<f32>(st[0]);
  let bc1 = bitcast<f32>(st[1]);
  let bc2 = bitcast<f32>(st[2]);
  let g = ad_G[i] * ad_scal[0];
  let m = 0.9 * ad_M[i] + 0.1 * g;
  let v = 0.95 * ad_V[i] + 0.05 * g * g;
  ad_M[i] = m; ad_V[i] = v;
  var p = ad_P[i];
  if (i < NDECAY) { p = p * (1.0 - lr * 0.1); }
  p = p - lr * (m * bc1) / (sqrt(v * bc2) + 1e-8);
  ad_P[i] = p;
}
