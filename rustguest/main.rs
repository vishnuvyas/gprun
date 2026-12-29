// A guest written in Rust (no crates) for the gpurun GPU ABI.
// Build: see build.sh (rustc --target wasm32-wasip1).
//
// Modes (first CLI arg, default "run"):
//   run        heat-diffusion stencil: verify vs CPU, then a big benchmark run
//   badshader  load a shader that does not compile (host must stop us: fail-fast)
//   panic      Rust panic -> wasm trap
use std::process::exit;
use std::time::Instant;

#[repr(C)]
#[derive(Clone, Copy)]
struct Bind {
    slot: u32,
    buffer: u32,
}

#[link(wasm_import_module = "gpu")]
extern "C" {
    fn buffer_create(size: u64, usage: u32) -> u32;
    fn buffer_write(buf: u32, offset: u64, ptr: *const u8, len: u32) -> u32;
    fn buffer_read(buf: u32, offset: u64, ptr: *mut u8, len: u32) -> u32;
    fn shader_create(ptr: *const u8, len: u32) -> u32;
    fn pipeline_create(shader: u32, ptr: *const u8, len: u32) -> u32;
    fn dispatch(pipeline: u32, binds: *const Bind, n: u32, x: u32, y: u32, z: u32) -> u32;
    fn sync() -> u32;
    fn log(level: i32, msg: *const u8, msg_len: u32, fields: *const u8, fields_len: u32) -> u32;
    fn heartbeat(step: i64, total: i64) -> u32;
}

const INFO: i32 = 1;
const WARN: i32 = 2;

/// Structured log: `fields` is a JSON object formatted by the caller (any language can do this).
fn glog(level: i32, msg: &str, fields: &str) {
    unsafe { log(level, msg.as_ptr(), msg.len() as u32, fields.as_ptr(), fields.len() as u32) };
}

const USAGE_UNIFORM: u32 = 1;

// Under gpurun's fail-fast policy none of these ever return an error to us;
// the checks are here so the guest is also correct under a non-fatal host.
fn die(op: &str, code: u32) -> ! {
    eprintln!("guest: gpu {op} failed (errno {code})");
    exit(1)
}
fn new_buffer(size: u64, usage: u32) -> u32 {
    let h = unsafe { buffer_create(size, usage) };
    if h == 0 {
        die("buffer_create", 0)
    }
    h
}
fn write_bytes(buf: u32, data: &[u8]) {
    let e = unsafe { buffer_write(buf, 0, data.as_ptr(), data.len() as u32) };
    if e != 0 {
        die("buffer_write", e)
    }
}
fn write_f32(buf: u32, data: &[f32]) {
    let b = unsafe { std::slice::from_raw_parts(data.as_ptr() as *const u8, data.len() * 4) };
    write_bytes(buf, b)
}
fn read_f32(buf: u32, n: usize) -> Vec<f32> {
    let mut v = vec![0f32; n];
    let e = unsafe { buffer_read(buf, 0, v.as_mut_ptr() as *mut u8, (n * 4) as u32) };
    if e != 0 {
        die("buffer_read", e)
    }
    v
}
fn make_pipeline(src: &str, entry: &str) -> u32 {
    let sh = unsafe { shader_create(src.as_ptr(), src.len() as u32) };
    if sh == 0 {
        die("shader_create", 0)
    }
    let pl = unsafe { pipeline_create(sh, entry.as_ptr(), entry.len() as u32) };
    if pl == 0 {
        die("pipeline_create", 0)
    }
    pl
}

fn init_field(n: usize) -> Vec<f32> {
    let mut s: u32 = 12345;
    (0..n)
        .map(|_| {
            s = s.wrapping_mul(1664525).wrapping_add(1013904223);
            (s >> 8) as f32 / 16777216.0
        })
        .collect()
}

fn cpu_steps(mut a: Vec<f32>, steps: usize, alpha: f32) -> Vec<f32> {
    let n = a.len();
    let mut b = vec![0f32; n];
    for step in 0..steps {
        unsafe { heartbeat(step as i64 + 1, steps as i64) }; // CPU-side heartbeat, same API as GPU phases
        for i in 0..n {
            let l = if i == 0 { n - 1 } else { i - 1 };
            let r = if i + 1 == n { 0 } else { i + 1 };
            b[i] = a[i] + alpha * (a[l] - 2.0 * a[i] + a[r]);
        }
        std::mem::swap(&mut a, &mut b);
    }
    a
}

/// Runs `steps` stencil steps on the GPU, ping-ponging two buffers, with a single
/// readback at the end. Returns (final field, seconds for dispatch+sync).
fn gpu_steps(pl: u32, init: &[f32], steps: usize, alpha: f32) -> (Vec<f32>, f64) {
    let n = init.len();
    let params = new_buffer(16, USAGE_UNIFORM);
    let mut p = [0u8; 16];
    p[0..4].copy_from_slice(&(n as u32).to_le_bytes());
    p[4..8].copy_from_slice(&alpha.to_le_bytes());
    write_bytes(params, &p);
    let a = new_buffer((n * 4) as u64, 0);
    let b = new_buffer((n * 4) as u64, 0);
    write_f32(a, init);

    let ping = [Bind { slot: 0, buffer: params }, Bind { slot: 1, buffer: a }, Bind { slot: 2, buffer: b }];
    let pong = [Bind { slot: 0, buffer: params }, Bind { slot: 1, buffer: b }, Bind { slot: 2, buffer: a }];
    let groups = ((n + 255) / 256) as u32;

    let t = Instant::now();
    for i in 0..steps {
        let binds = if i % 2 == 0 { &ping } else { &pong };
        let e = unsafe { dispatch(pl, binds.as_ptr(), 3, groups, 1, 1) };
        if e != 0 {
            die("dispatch", e)
        }
        if i % 25 == 0 {
            unsafe { heartbeat(i as i64 + 1, steps as i64) };
        }
    }
    let e = unsafe { sync() };
    if e != 0 {
        die("sync", e)
    }
    let secs = t.elapsed().as_secs_f64();
    let out = read_f32(if steps % 2 == 0 { a } else { b }, n);
    (out, secs)
}

fn run() -> bool {
    let src = std::fs::read_to_string("/pkg/shaders/heat.wgsl").expect("read /pkg/shaders/heat.wgsl");
    let pl = make_pipeline(&src, "step");
    let alpha = 0.25f32;
    let mut ok = true;
    glog(INFO, "rust heat start", &format!("{{\"alpha\":{alpha}}}"));

    // 1) correctness against a CPU reference
    let (n, steps) = (4096usize, 200usize);
    let init = init_field(n);
    let (gpu, _) = gpu_steps(pl, &init, steps, alpha);
    let t = Instant::now();
    let cpu = cpu_steps(init, steps, alpha);
    let max_err = gpu.iter().zip(&cpu).map(|(g, c)| (g - c).abs()).fold(0f32, f32::max);
    println!("verify n={n} steps={steps}: max |gpu-cpu| = {max_err:.3e} (cpu {:?})", t.elapsed());
    glog(INFO, "verification done", &format!("{{\"n\":{n},\"steps\":{steps},\"max_err\":{max_err}}}"));
    if !(max_err < 1e-4) {
        println!("FAIL: GPU result differs from CPU reference");
        ok = false;
    }

    // 2) large run + conservation check (periodic domain conserves the sum)
    let (n, steps) = (1usize << 20, 500usize);
    let init = init_field(n);
    let sum0: f64 = init.iter().map(|&x| x as f64).sum();
    let (out, secs) = gpu_steps(pl, &init, steps, alpha);
    let sum1: f64 = out.iter().map(|&x| x as f64).sum();
    let drift = ((sum1 - sum0) / sum0).abs();
    let gupdates = (n * steps) as f64 / secs / 1e9;
    println!("bench  n={n} steps={steps}: {:.1} ms total, {:.1} us/step, {gupdates:.2} G cell-updates/s", secs * 1e3, secs * 1e6 / steps as f64);
    println!("       sum0={sum0:.3} sum1={sum1:.3} relative drift={drift:.2e}");
    glog(
        INFO,
        "bench done",
        &format!("{{\"n\":{n},\"steps\":{steps},\"total_ms\":{:.3},\"drift\":{drift:e}}}", secs * 1e3),
    );
    if drift > 1e-7 {
        glog(WARN, "conservation drift above 1e-7", &format!("{{\"drift\":{drift:e}}}"));
    }
    let (mn, mx) = out.iter().fold((f32::MAX, f32::MIN), |(a, b), &x| (a.min(x), b.max(x)));
    println!("       field range after diffusion: [{mn:.4}, {mx:.4}] (initial [0,1))");
    if !(drift < 1e-5) {
        println!("FAIL: conservation drift too large");
        ok = false;
    }
    ok
}

fn main() {
    let mode = std::env::args().nth(1).unwrap_or_else(|| "run".to_string());
    println!("rust guest: mode={mode}");
    match mode.as_str() {
        "run" => {
            if run() {
                println!("PASS");
            } else {
                exit(1)
            }
        }
        "badshader" => {
            let src = std::fs::read_to_string("/pkg/shaders/broken.wgsl").unwrap();
            let _ = make_pipeline(&src, "step");
            println!("UNREACHABLE: host should have stopped this guest");
        }
        "panic" => {
            let v: Vec<u32> = Vec::new();
            let i = std::env::args().count() + 10;
            println!("about to index out of bounds");
            println!("{}", v[i]);
        }
        other => {
            eprintln!("unknown mode {other:?}");
            exit(2)
        }
    }
}
