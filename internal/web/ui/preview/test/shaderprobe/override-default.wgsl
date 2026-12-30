override scale: f32 = 2.0;
@group(0) @binding(0) var<storage, read_write> d: array<f32>;
@compute @workgroup_size(1)
fn main() { d[0] = scale; }
