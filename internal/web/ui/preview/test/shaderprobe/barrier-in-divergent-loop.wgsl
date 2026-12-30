// Barrier inside a loop whose trip count depends on the thread id.
@group(0) @binding(0) var<storage, read_write> d: array<f32>;
var<workgroup> t: array<f32, 64>;
@compute @workgroup_size(64)
fn main(@builtin(local_invocation_index) li: u32) {
    for (var i = 0u; i < li; i++) {
        t[li] += 1.0;
        workgroupBarrier();
    }
    d[li] = t[li];
}
