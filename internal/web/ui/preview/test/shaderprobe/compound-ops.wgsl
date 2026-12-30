// increment/decrement, compound assignment through pointers, phony assignment, const asserts
const N = 8;
const_assert N > 4;
@group(0) @binding(0) var<storage, read_write> d: array<u32>;
@compute @workgroup_size(1)
fn main() {
    var i = 0u;
    i++;
    _ = d[0];
    d[i] += 3u;
    d[i] <<= 1u;
}
