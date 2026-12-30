// The fix for the early-return pattern: all threads reach the barrier, only the work is guarded.
struct P { n: u32 };
@group(0) @binding(0) var<storage, read_write> d: array<f32>;
@group(0) @binding(1) var<uniform> p: P;
var<workgroup> t: array<f32, 64>;
@compute @workgroup_size(64)
fn main(@builtin(global_invocation_id) g: vec3<u32>, @builtin(local_invocation_index) li: u32) {
    let ok = g.x < p.n;
    if (ok) { t[li] = d[g.x]; }
    workgroupBarrier();
    if (ok) { d[g.x] = t[(li + 1u) % 64u]; }
}
