// Row-wise causal softmax kernels for attention. S/P layout [B*H, T, T]; one workgroup (256 threads) per row.
const T: u32 = __T__;
const NROWS: u32 = __NROWS__; // B*H*T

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

@group(0) @binding(0) var<storage, read_write> S: array<f32>;
// in place: S (raw scaled scores, only j<=i valid) -> P (zeros for j>i)
@compute @workgroup_size(256)
fn sm_fwd(@builtin(workgroup_id) wg: vec3<u32>, @builtin(local_invocation_index) li: u32) {
  let r = wg.x;
  let i = r % T;
  var mx = -1e30;
  for (var j = li; j < T; j += 256u) { if (j <= i) { mx = max(mx, S[r * T + j]); } }
  mx = red256(mx, li, true);
  var sm = 0.0;
  for (var j = li; j < T; j += 256u) { if (j <= i) { sm += exp(S[r * T + j] - mx); } }
  sm = red256(sm, li, false);
  let inv = 1.0 / sm;
  for (var j = li; j < T; j += 256u) {
    var p = 0.0;
    if (j <= i) { p = exp(S[r * T + j] - mx) * inv; }
    S[r * T + j] = p;
  }
}

@group(0) @binding(1) var<storage, read>       Pm: array<f32>;
@group(0) @binding(2) var<storage, read_write> dP: array<f32>;
// dP (in place) -> dS_raw = 0.125 * P * (dP - sum_j P*dP), masked j>i -> 0
@compute @workgroup_size(256)
fn sm_bwd(@builtin(workgroup_id) wg: vec3<u32>, @builtin(local_invocation_index) li: u32) {
  let r = wg.x;
  let i = r % T;
  var a = 0.0;
  for (var j = li; j < T; j += 256u) { if (j <= i) { a += Pm[r * T + j] * dP[r * T + j]; } }
  a = red256(a, li, false);
  for (var j = li; j < T; j += 256u) {
    var d = 0.0;
    if (j <= i) { d = 0.125 * Pm[r * T + j] * (dP[r * T + j] - a); }
    dP[r * T + j] = d;
  }
}
