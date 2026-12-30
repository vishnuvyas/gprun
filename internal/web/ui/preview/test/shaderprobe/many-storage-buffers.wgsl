// 12 storage buffers in one stage: fine when the device limit is raised to the adapter maximum, not on the default (8).
@group(0) @binding(0) var<storage, read_write> a0: array<f32>;
@group(0) @binding(1) var<storage, read_write> a1: array<f32>;
@group(0) @binding(2) var<storage, read_write> a2: array<f32>;
@group(0) @binding(3) var<storage, read_write> a3: array<f32>;
@group(0) @binding(4) var<storage, read_write> a4: array<f32>;
@group(0) @binding(5) var<storage, read_write> a5: array<f32>;
@group(0) @binding(6) var<storage, read_write> a6: array<f32>;
@group(0) @binding(7) var<storage, read_write> a7: array<f32>;
@group(0) @binding(8) var<storage, read_write> a8: array<f32>;
@group(0) @binding(9) var<storage, read_write> a9: array<f32>;
@group(0) @binding(10) var<storage, read_write> a10: array<f32>;
@group(0) @binding(11) var<storage, read_write> a11: array<f32>;
@compute @workgroup_size(1)
fn main() { a0[0] = a1[0] + a2[0] + a3[0] + a4[0] + a5[0] + a6[0] + a7[0] + a8[0] + a9[0] + a10[0] + a11[0]; }
