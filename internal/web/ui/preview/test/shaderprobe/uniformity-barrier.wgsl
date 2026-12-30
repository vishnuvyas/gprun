// WGSL uniformity analysis: a barrier must be in uniform control flow. Condition depends on the thread id.
@group(0) @binding(0) var<storage, read_write> d: array<f32>;
var<workgroup> t: array<f32, 64>;
@compute @workgroup_size(64)
fn main(@builtin(local_invocation_index) li: u32) {
    if (d[li] > 0.0) {
        workgroupBarrier();
    }
    t[li] = f32(li);
    d[li] = t[li];
}
