// dot4U8Packed needs the packed_4x8_integer_dot_product language feature.
@group(0) @binding(0) var<storage, read_write> d: array<u32>;
@compute @workgroup_size(1)
fn main() { d[0] = dot4U8Packed(0x01020304u, 0x01010101u); }
