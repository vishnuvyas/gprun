// MLP kernels. Layout: X [B,I] row-major, W [I,O] row-major, b [O], Y [B,O].
struct Dims { batch: u32, in_dim: u32, out_dim: u32, pad: u32 }

@group(0) @binding(0) var<storage, read>       X: array<f32>;
@group(0) @binding(1) var<storage, read>       W: array<f32>;
@group(0) @binding(2) var<storage, read>       bias: array<f32>;
@group(0) @binding(3) var<storage, read_write> Y: array<f32>;
@group(0) @binding(4) var<uniform>             dims: Dims;

var<workgroup> tx: array<f32, 256>;
var<workgroup> tw: array<f32, 256>;

// Y = act(X*W + bias); relu applied if dims.pad == 1. Dispatch (ceil(O/16), ceil(B/16)).
@compute @workgroup_size(16, 16, 1)
fn linear(@builtin(global_invocation_id) gid: vec3<u32>, @builtin(local_invocation_id) lid: vec3<u32>) {
    let row = gid.y;
    let col = gid.x;
    var acc: f32 = 0.0;
    let tiles = (dims.in_dim + 15u) / 16u;
    for (var t: u32 = 0u; t < tiles; t = t + 1u) {
        let xc = t * 16u + lid.x;
        let wr = t * 16u + lid.y;
        var xv: f32 = 0.0;
        if (row < dims.batch && xc < dims.in_dim) { xv = X[row * dims.in_dim + xc]; }
        var wv: f32 = 0.0;
        if (wr < dims.in_dim && col < dims.out_dim) { wv = W[wr * dims.out_dim + col]; }
        tx[lid.y * 16u + lid.x] = xv;
        tw[lid.y * 16u + lid.x] = wv;
        workgroupBarrier();
        for (var k: u32 = 0u; k < 16u; k = k + 1u) {
            acc = acc + tx[lid.y * 16u + k] * tw[k * 16u + lid.x];
        }
        workgroupBarrier();
    }
    if (row < dims.batch && col < dims.out_dim) {
        var v = acc + bias[col];
        if (dims.pad == 1u) { v = max(v, 0.0); }
        Y[row * dims.out_dim + col] = v;
    }
}

// Row-wise softmax in place on Y [B,O] (out_dim <= 256). One workgroup per row.
var<workgroup> red: array<f32, 256>;

@compute @workgroup_size(256, 1, 1)
fn softmax(@builtin(workgroup_id) wid: vec3<u32>, @builtin(local_invocation_id) lid: vec3<u32>) {
    let row = wid.x;
    let o = dims.out_dim;
    var v: f32 = -3.0e38;
    if (lid.x < o) { v = Y[row * o + lid.x]; }
    red[lid.x] = v;
    workgroupBarrier();
    for (var s: u32 = 128u; s > 0u; s = s >> 1u) {
        if (lid.x < s) { red[lid.x] = max(red[lid.x], red[lid.x + s]); }
        workgroupBarrier();
    }
    let m = red[0];
    workgroupBarrier();
    var e: f32 = 0.0;
    if (lid.x < o) { e = exp(v - m); }
    red[lid.x] = e;
    workgroupBarrier();
    for (var s: u32 = 128u; s > 0u; s = s >> 1u) {
        if (lid.x < s) { red[lid.x] = red[lid.x] + red[lid.x + s]; }
        workgroupBarrier();
    }
    let total = red[0];
    if (lid.x < o) { Y[row * o + lid.x] = e / total; }
}
