// std layout: vec3 + f32 packing in storage and uniform buffers
struct S { a: vec3<f32>, b: f32, c: vec2<f32>, d: array<vec4<f32>, 2> };
@group(0) @binding(0) var<uniform> u: S;
@group(0) @binding(1) var<storage, read_write> o: array<f32>;
@compute @workgroup_size(1)
fn main() { o[0] = u.a.x + u.b + u.c.y + u.d[1].w; }
