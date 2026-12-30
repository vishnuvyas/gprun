// The most common real-world pattern: threads past the end of the data return early, the rest hit a barrier.
// WGSL's uniformity analysis rejects the barrier (the early return depends on the thread id).
struct P { n: u32 };
@group(0) @binding(0) var<storage, read_write> d: array<f32>;
@group(0) @binding(1) var<uniform> p: P;
var<workgroup> t: array<f32, 64>;
@compute @workgroup_size(64)
fn main(@builtin(global_invocation_id) g: vec3<u32>, @builtin(local_invocation_index) li: u32) {
    if (g.x >= p.n) { return; }
    t[li] = d[g.x];
    workgroupBarrier();
    d[g.x] = t[(li + 1u) % 64u];
}
