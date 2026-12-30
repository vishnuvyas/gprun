// Causal multi-head attention fwd/bwd. qkv layout [N, 3D]: q | k | v, head h at h*64. hd = 64.
// 64 threads per workgroup: one query (or key) per thread; K/V (or Q/dO) tiles of 32 rows in workgroup memory.
const B: u32 = __B__;
const T: u32 = __T__;
const D: u32 = __D__;
const H: u32 = __H__;
const N: u32 = __N__;
const SCALE: f32 = 0.125;

@group(0) @binding(0) var<storage, read>       qkv: array<f32>;

var<workgroup> Ks: array<f32, 2048>;
var<workgroup> Vs: array<f32, 2048>;

@group(0) @binding(1) var<storage, read_write> f_O: array<f32>;
@group(0) @binding(2) var<storage, read_write> f_lse: array<f32>;
@compute @workgroup_size(64)
fn attn_fwd(@builtin(workgroup_id) wg: vec3<u32>, @builtin(local_invocation_index) li: u32) {
  let bh = wg.y; let b = bh / H; let h = bh % H;
  let qb = wg.x;
  let i = qb * 64u + li;
  let row = b * T + i;
  var q: array<f32, 64>;
  var o: array<f32, 64>;
  for (var d = 0u; d < 64u; d++) { q[d] = qkv[row * 3u * D + h * 64u + d] * SCALE; o[d] = 0.0; }
  var m = -1e30; var l = 0.0;
  let ntiles = qb * 2u + 2u;
  for (var kt = 0u; kt < ntiles; kt++) {
    for (var e = 0u; e < 32u; e++) {
      let idx = li + 64u * e;
      let kk = idx / 64u; let d = idx % 64u;
      let r = b * T + kt * 32u + kk;
      Ks[idx] = qkv[r * 3u * D + D + h * 64u + d];
      Vs[idx] = qkv[r * 3u * D + 2u * D + h * 64u + d];
    }
    workgroupBarrier();
    var s: array<f32, 32>;
    var tmax = -1e30;
    for (var kk = 0u; kk < 32u; kk++) {
      var a = 0.0;
      for (var d = 0u; d < 64u; d++) { a += q[d] * Ks[kk * 64u + d]; }
      if (kt * 32u + kk > i) { a = -1e30; }
      s[kk] = a;
      tmax = max(tmax, a);
    }
    let mnew = max(m, tmax);
    let corr = exp(m - mnew);
    l = l * corr;
    for (var d = 0u; d < 64u; d++) { o[d] = o[d] * corr; }
    for (var kk = 0u; kk < 32u; kk++) {
      let p = exp(s[kk] - mnew);
      l += p;
      for (var d = 0u; d < 64u; d++) { o[d] += p * Vs[kk * 64u + d]; }
    }
    m = mnew;
    workgroupBarrier();
  }
  let inv = 1.0 / l;
  for (var d = 0u; d < 64u; d++) { f_O[row * D + h * 64u + d] = o[d] * inv; }
  f_lse[bh * T + i] = m + log(l);
}

// Dvec[bh,t] = sum_d dO * O
@group(0) @binding(1) var<storage, read>       dv_dO: array<f32>;
@group(0) @binding(2) var<storage, read>       dv_O: array<f32>;
@group(0) @binding(3) var<storage, read_write> dv_out: array<f32>;
@compute @workgroup_size(64)
fn attn_dvec(@builtin(global_invocation_id) gid: vec3<u32>) {
  let id = gid.x;               // id = row*H + h
  let row = id / H; let h = id % H;
  var a = 0.0;
  for (var d = 0u; d < 64u; d++) { a += dv_dO[row * D + h * 64u + d] * dv_O[row * D + h * 64u + d]; }
  let b = row / T; let t = row % T;
  dv_out[(b * H + h) * T + t] = a;
}

@group(0) @binding(1) var<storage, read>       q_dO: array<f32>;
@group(0) @binding(2) var<storage, read>       q_lse: array<f32>;
@group(0) @binding(3) var<storage, read>       q_Dv: array<f32>;
@group(0) @binding(4) var<storage, read_write> q_dqkv: array<f32>;
@compute @workgroup_size(64)
fn attn_bwd_q(@builtin(workgroup_id) wg: vec3<u32>, @builtin(local_invocation_index) li: u32) {
  let bh = wg.y; let b = bh / H; let h = bh % H;
  let qb = wg.x;
  let i = qb * 64u + li;
  let row = b * T + i;
  var q: array<f32, 64>;
  var dO: array<f32, 64>;
  var dq: array<f32, 64>;
  for (var d = 0u; d < 64u; d++) {
    q[d] = qkv[row * 3u * D + h * 64u + d] * SCALE;
    dO[d] = q_dO[row * D + h * 64u + d];
    dq[d] = 0.0;
  }
  let lse = q_lse[bh * T + i];
  let Dv = q_Dv[bh * T + i];
  let ntiles = qb * 2u + 2u;
  for (var kt = 0u; kt < ntiles; kt++) {
    for (var e = 0u; e < 32u; e++) {
      let idx = li + 64u * e;
      let kk = idx / 64u; let d = idx % 64u;
      let r = b * T + kt * 32u + kk;
      Ks[idx] = qkv[r * 3u * D + D + h * 64u + d];
      Vs[idx] = qkv[r * 3u * D + 2u * D + h * 64u + d];
    }
    workgroupBarrier();
    for (var kk = 0u; kk < 32u; kk++) {
      var s = 0.0; var dp = 0.0;
      for (var d = 0u; d < 64u; d++) { s += q[d] * Ks[kk * 64u + d]; dp += dO[d] * Vs[kk * 64u + d]; }
      var p = exp(s - lse);
      if (kt * 32u + kk > i) { p = 0.0; }
      let ds = p * (dp - Dv);
      for (var d = 0u; d < 64u; d++) { dq[d] += ds * Ks[kk * 64u + d]; }
    }
    workgroupBarrier();
  }
  for (var d = 0u; d < 64u; d++) { q_dqkv[row * 3u * D + h * 64u + d] = dq[d] * SCALE; }
}

@group(0) @binding(1) var<storage, read>       k_dO: array<f32>;
@group(0) @binding(2) var<storage, read>       k_lse: array<f32>;
@group(0) @binding(3) var<storage, read>       k_Dv: array<f32>;
@group(0) @binding(4) var<storage, read_write> k_dqkv: array<f32>;
var<workgroup> Qs: array<f32, 2048>;
var<workgroup> dOs: array<f32, 2048>;
var<workgroup> Ls: array<f32, 32>;
var<workgroup> Ds: array<f32, 32>;
@compute @workgroup_size(64)
fn attn_bwd_kv(@builtin(workgroup_id) wg: vec3<u32>, @builtin(local_invocation_index) li: u32) {
  let bh = wg.y; let b = bh / H; let h = bh % H;
  let kb = wg.x;
  let j = kb * 64u + li;
  let row = b * T + j;
  var k: array<f32, 64>;
  var v: array<f32, 64>;
  var dk: array<f32, 64>;
  var dv: array<f32, 64>;
  for (var d = 0u; d < 64u; d++) {
    k[d] = qkv[row * 3u * D + D + h * 64u + d];
    v[d] = qkv[row * 3u * D + 2u * D + h * 64u + d];
    dk[d] = 0.0; dv[d] = 0.0;
  }
  for (var qt = kb * 2u; qt < T / 32u; qt++) {
    for (var e = 0u; e < 32u; e++) {
      let idx = li + 64u * e;
      let qq = idx / 64u; let d = idx % 64u;
      let r = b * T + qt * 32u + qq;
      Qs[idx] = qkv[r * 3u * D + h * 64u + d] * SCALE;
      dOs[idx] = k_dO[r * D + h * 64u + d];
    }
    if (li < 32u) {
      Ls[li] = k_lse[bh * T + qt * 32u + li];
      Ds[li] = k_Dv[bh * T + qt * 32u + li];
    }
    workgroupBarrier();
    for (var qq = 0u; qq < 32u; qq++) {
      var s = 0.0; var dp = 0.0;
      for (var d = 0u; d < 64u; d++) { s += k[d] * Qs[qq * 64u + d]; dp += v[d] * dOs[qq * 64u + d]; }
      var p = exp(s - Ls[qq]);
      if (qt * 32u + qq < j) { p = 0.0; }
      let ds = p * (dp - Ds[qq]);
      for (var d = 0u; d < 64u; d++) {
        dv[d] += p * dOs[qq * 64u + d];
        dk[d] += ds * Qs[qq * 64u + d];      // Qs already holds q*SCALE, so dk = ds * q * SCALE
      }
    }
    workgroupBarrier();
  }
  for (var d = 0u; d < 64u; d++) {
    k_dqkv[row * 3u * D + D + h * 64u + d] = dk[d];
    k_dqkv[row * 3u * D + 2u * D + h * 64u + d] = dv[d];
  }
}
