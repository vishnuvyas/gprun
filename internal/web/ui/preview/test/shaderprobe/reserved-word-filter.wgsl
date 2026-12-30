@group(0) @binding(0) var<storage, read_write> d: array<f32>;
@compute @workgroup_size(1)
fn main() { var filter = 2.0; filter += 1.0; d[0] = filter; }
