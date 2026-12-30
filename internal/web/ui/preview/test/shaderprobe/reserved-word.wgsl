// `target` is a reserved word in the WGSL spec.
@group(0) @binding(0) var<storage, read_write> d: array<f32>;
@compute @workgroup_size(1)
fn main() { let target = 1.0; d[0] = target; }
