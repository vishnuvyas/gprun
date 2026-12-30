// Constant evaluation overflow: i32 literal out of range.
@group(0) @binding(0) var<storage, read_write> d: array<i32>;
@compute @workgroup_size(1)
fn main() { d[0] = 2147483648; }
