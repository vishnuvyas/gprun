// 64 KiB of workgroup memory exceeds maxComputeWorkgroupStorageSize (32 KiB on this device).
@group(0) @binding(0) var<storage, read_write> d: array<f32>;
var<workgroup> t: array<f32, 16384>;
@compute @workgroup_size(64)
fn main(@builtin(local_invocation_index) li: u32) { t[li] = 1.0; d[li] = t[(li + 1u) % 64u]; }
