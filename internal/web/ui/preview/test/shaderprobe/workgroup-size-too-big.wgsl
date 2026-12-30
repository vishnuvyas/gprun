// 2048 invocations per workgroup exceeds every device's maxComputeInvocationsPerWorkgroup.
@group(0) @binding(0) var<storage, read_write> d: array<f32>;
@compute @workgroup_size(2048)
fn main(@builtin(local_invocation_index) li: u32) { d[li] = 1.0; }
