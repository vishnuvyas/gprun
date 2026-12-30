// builtins as i32-typed inputs are invalid (must be u32 / vec3<u32>)
@group(0) @binding(0) var<storage, read_write> d: array<i32>;
@compute @workgroup_size(1)
fn main(@builtin(local_invocation_index) li: i32) { d[0] = li; }
