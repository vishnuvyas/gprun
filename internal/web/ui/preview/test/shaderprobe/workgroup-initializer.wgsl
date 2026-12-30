// Workgroup variables cannot have initializers.
@group(0) @binding(0) var<storage, read_write> d: array<f32>;
var<workgroup> t: f32 = 1.0;
@compute @workgroup_size(1)
fn main() { d[0] = t; }
