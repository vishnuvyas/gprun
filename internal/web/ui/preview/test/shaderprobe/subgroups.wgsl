// subgroup operations need `enable subgroups;` and the subgroups device feature.
enable subgroups;
@group(0) @binding(0) var<storage, read_write> d: array<f32>;
@compute @workgroup_size(32)
fn main(@builtin(local_invocation_index) li: u32) { d[li] = subgroupAdd(f32(li)); }
