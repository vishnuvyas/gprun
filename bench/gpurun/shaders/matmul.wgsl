// Generic tiled matmul: C[M,N] (op)= A[M,K] * B[K,N] with arbitrary element strides.
// 64x64 output tile / workgroup, 16x16 threads, 4x4 outputs per thread, BK=16.
// M,N multiples of 64 and K a multiple of 16 (asserted on the host).
// mode 0: C = acc            mode 1: C += acc
// mode 2: C = R + acc        mode 3: C = acc, R = gelu(acc)
// mode 4: C = acc * gelu'(R)    mode 5: C = acc * 0.125
// Batched (grid z = b*H + h): offsets += b*x_b + h*x_h.  causal: 0 none; 1 skip output tiles above the diagonal;
// 2 K loop limited to < m0+64 (A = causal P/dS, k = key idx); 3 K loop starts at m0 (A^T, k = query idx).
struct U {
  M: u32, N: u32, K: u32, mode: u32,
  a_off: u32, a_sm: u32, a_sk: u32, b_off: u32,
  b_sk: u32, b_sn: u32, c_off: u32, c_ld: u32,
  a_b: u32, a_h: u32, b_b: u32, b_h: u32,
  c_b: u32, c_h: u32, causal: u32, pad: u32,
}
const H: u32 = __H__;
@group(0) @binding(0) var<storage, read>       A: array<f32>;
@group(0) @binding(1) var<storage, read>       Bm: array<f32>;
@group(0) @binding(2) var<storage, read_write> C: array<f32>;
@group(0) @binding(3) var<storage, read_write> R: array<f32>;
@group(0) @binding(4) var<uniform>             u: U;

var<workgroup> As: array<f32, 1024>;
var<workgroup> Bs: array<f32, 1024>;

fn gelu(x: f32) -> f32 {
  let t = tanh(clamp(0.7978845608028654 * (x + 0.044715 * x * x * x), -15.0, 15.0));
  return 0.5 * x * (1.0 + t);
}
fn gelu_grad(x: f32) -> f32 {
  let x2 = x * x;
  let t = tanh(clamp(0.7978845608028654 * (x + 0.044715 * x2 * x), -15.0, 15.0));
  return 0.5 * (1.0 + t) + 0.5 * x * (1.0 - t * t) * 0.7978845608028654 * (1.0 + 3.0 * 0.044715 * x2);
}

@compute @workgroup_size(16, 16, 1)
fn mm(@builtin(workgroup_id) wg: vec3<u32>, @builtin(local_invocation_index) li: u32) {
  let tx = li % 16u;
  let ty = li / 16u;
  let m0 = wg.y * 64u;
  let n0 = wg.x * 64u;
  let zb = wg.z / H; let zh = wg.z % H;
  let a_base = u.a_off + zb * u.a_b + zh * u.a_h;
  let b_base = u.b_off + zb * u.b_b + zh * u.b_h;
  let c_base = u.c_off + zb * u.c_b + zh * u.c_h;
  var kstart = 0u; var kend = u.K;
  if (u.causal == 1u && n0 > m0 + 63u) { return; }
  if (u.causal == 2u) { kend = min(kend, m0 + 64u); }
  if (u.causal == 3u) { kstart = m0; }
  var acc: array<f32, 16>;
  for (var i = 0u; i < 16u; i++) { acc[i] = 0.0; }
  let a_fast = u.a_sk == 1u;
  let b_fast = u.b_sn == 1u;
  for (var k0 = kstart; k0 < kend; k0 += 16u) {
    for (var j = 0u; j < 4u; j++) {
      let idx = li + 256u * j;
      var am: u32; var ak: u32;
      if (a_fast) { ak = idx % 16u; am = idx / 16u; } else { am = idx % 64u; ak = idx / 64u; }
      As[ak * 64u + am] = A[a_base + (m0 + am) * u.a_sm + (k0 + ak) * u.a_sk];
      var bn: u32; var bk: u32;
      if (b_fast) { bn = idx % 64u; bk = idx / 64u; } else { bk = idx % 16u; bn = idx / 16u; }
      Bs[bk * 64u + bn] = Bm[b_base + (k0 + bk) * u.b_sk + (n0 + bn) * u.b_sn];
    }
    workgroupBarrier();
    for (var k = 0u; k < 16u; k++) {
      var a: array<f32, 4>;
      var b: array<f32, 4>;
      for (var i = 0u; i < 4u; i++) {
        a[i] = As[k * 64u + ty * 4u + i];
        b[i] = Bs[k * 64u + tx * 4u + i];
      }
      for (var i = 0u; i < 4u; i++) {
        for (var j = 0u; j < 4u; j++) { acc[i * 4u + j] += a[i] * b[j]; }
      }
    }
    workgroupBarrier();
  }
  for (var i = 0u; i < 4u; i++) {
    for (var j = 0u; j < 4u; j++) {
      let idx = c_base + (m0 + ty * 4u + i) * u.c_ld + n0 + tx * 4u + j;
      let v = acc[i * 4u + j];
      switch (u.mode) {
        case 0u: { C[idx] = v; }
        case 1u: { C[idx] = C[idx] + v; }
        case 2u: { C[idx] = R[idx] + v; }
        case 3u: { C[idx] = v; R[idx] = gelu(v); }
        case 4u: { C[idx] = v * gelu_grad(R[idx]); }
        default: { C[idx] = v * 0.125; }
      }
    }
  }
}
