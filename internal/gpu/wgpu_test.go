//go:build cgo

package gpu

import (
	"math"
	"math/rand"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"
)

const matmulWGSL = `
@group(0) @binding(0) var<storage, read> A : array<f32>;
@group(0) @binding(1) var<storage, read> B : array<f32>;
@group(0) @binding(2) var<storage, read_write> C : array<f32>;
@group(0) @binding(3) var<uniform> P : vec4<u32>;

const TILE : u32 = 16u;
var<workgroup> tA : array<f32, 256>;
var<workgroup> tB : array<f32, 256>;

@compute @workgroup_size(16, 16, 1)
fn main(@builtin(global_invocation_id) gid : vec3<u32>,
        @builtin(local_invocation_id) lid : vec3<u32>) {
  let N = P.x;
  let row = gid.y;
  let col = gid.x;
  var acc : f32 = 0.0;
  for (var t : u32 = 0u; t < N / TILE; t = t + 1u) {
    tA[lid.y * TILE + lid.x] = A[row * N + t * TILE + lid.x];
    tB[lid.y * TILE + lid.x] = B[(t * TILE + lid.y) * N + col];
    workgroupBarrier();
    for (var k : u32 = 0u; k < TILE; k = k + 1u) {
      acc = acc + tA[lid.y * TILE + k] * tB[k * TILE + lid.x];
    }
    workgroupBarrier();
  }
  C[row * N + col] = acc;
}
`

func f32bytes(f []float32) []byte {
	if len(f) == 0 {
		return nil
	}
	return unsafe.Slice((*byte)(unsafe.Pointer(&f[0])), len(f)*4)
}

func newDev(tb testing.TB) Device {
	tb.Helper()
	d, err := NewWGPU()
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(d.Close)
	return d
}

func mustBuf(tb testing.TB, d Device, size uint64, usage uint32) Handle {
	tb.Helper()
	h, e := d.BufferCreate(size, usage)
	if e != OK || h == 0 {
		tb.Fatalf("BufferCreate: %v %s", e, d.LastError())
	}
	return h
}

func ok(tb testing.TB, d Device, e Errno) {
	tb.Helper()
	if e != OK {
		tb.Fatalf("errno %d: %s", e, d.LastError())
	}
}

type mm struct {
	a, b, c, p Handle
	pipe       Handle
	n          int
}

func setupMatmul(tb testing.TB, d Device, n int) *mm {
	tb.Helper()
	m := &mm{n: n}
	m.a = mustBuf(tb, d, uint64(n*n*4), UsageStorage)
	m.b = mustBuf(tb, d, uint64(n*n*4), UsageStorage)
	m.c = mustBuf(tb, d, uint64(n*n*4), UsageStorage)
	m.p = mustBuf(tb, d, 16, UsageUniform)
	ok(tb, d, d.BufferWrite(m.p, 0, f32bytes([]float32{math.Float32frombits(uint32(n)), 0, 0, 0})))
	sh, e := d.ShaderCreate(matmulWGSL)
	ok(tb, d, e)
	m.pipe, e = d.PipelineCreate(sh, "main")
	ok(tb, d, e)
	return m
}

func (m *mm) dispatch(d Device) Errno {
	return d.Dispatch(m.pipe, []Binding{{0, m.a}, {1, m.b}, {2, m.c}, {3, m.p}}, uint32(m.n/16), uint32(m.n/16), 1)
}

func cpuMatmul(a, b []float32, n int) []float32 {
	c := make([]float32, n*n)
	for i := 0; i < n; i++ {
		for k := 0; k < n; k++ {
			aik := a[i*n+k]
			for j := 0; j < n; j++ {
				c[i*n+j] += aik * b[k*n+j]
			}
		}
	}
	return c
}

func randF(n int, seed int64) []float32 {
	r := rand.New(rand.NewSource(seed))
	f := make([]float32, n)
	for i := range f {
		f[i] = r.Float32() - 0.5
	}
	return f
}

func maxErr(a, b []float32) float64 {
	var m float64
	for i := range a {
		m = math.Max(m, math.Abs(float64(a[i]-b[i])))
	}
	return m
}

func TestRoundtripSizes(t *testing.T) {
	d := newDev(t)
	for _, size := range []int{1, 2, 3, 4, 5, 7, 8, 13, 100, 1023, 4096, 100003} {
		h := mustBuf(t, d, uint64(size), UsageStorage)
		data := make([]byte, size)
		for i := range data {
			data[i] = byte(i*7 + 1)
		}
		ok(t, d, d.BufferWrite(h, 0, data))
		got := make([]byte, size)
		ok(t, d, d.BufferRead(h, 0, got))
		if string(got) != string(data) {
			t.Fatalf("size %d mismatch", size)
		}
	}
}

func TestUnalignedPartialWrites(t *testing.T) {
	d := newDev(t)
	h := mustBuf(t, d, 32, UsageStorage)
	ref := make([]byte, 32)
	for i := range ref {
		ref[i] = byte(0xA0 + i)
	}
	ok(t, d, d.BufferWrite(h, 0, ref))
	r := rand.New(rand.NewSource(3))
	for it := 0; it < 200; it++ {
		off := r.Intn(32)
		n := r.Intn(32 - off + 1)
		patch := make([]byte, n)
		r.Read(patch)
		copy(ref[off:], patch)
		ok(t, d, d.BufferWrite(h, uint64(off), patch))
		// read an unaligned window too
		ro := r.Intn(32)
		rn := r.Intn(32 - ro + 1)
		got := make([]byte, rn)
		ok(t, d, d.BufferRead(h, uint64(ro), got))
		if string(got) != string(ref[ro:ro+rn]) {
			t.Fatalf("iter %d: window [%d,+%d) mismatch after write [%d,+%d)", it, ro, rn, off, n)
		}
	}
	all := make([]byte, 32)
	ok(t, d, d.BufferRead(h, 0, all))
	if string(all) != string(ref) {
		t.Fatal("full mismatch")
	}
}

func TestMatmul(t *testing.T) {
	d := newDev(t)
	n := 256
	m := setupMatmul(t, d, n)
	a, b := randF(n*n, 1), randF(n*n, 2)
	ok(t, d, d.BufferWrite(m.a, 0, f32bytes(a)))
	ok(t, d, d.BufferWrite(m.b, 0, f32bytes(b)))
	ok(t, d, m.dispatch(d))
	got := make([]float32, n*n)
	ok(t, d, d.BufferRead(m.c, 0, f32bytes(got)))
	if e := maxErr(got, cpuMatmul(a, b, n)); e > 1e-3 {
		t.Fatalf("max err %g", e)
	}
}

func TestOrdering(t *testing.T) {
	d := newDev(t)
	n := 64
	m := setupMatmul(t, d, n)
	for round := 0; round < 3; round++ {
		a, b := randF(n*n, int64(10+round)), randF(n*n, int64(20+round))
		ok(t, d, d.BufferWrite(m.a, 0, f32bytes(a)))
		ok(t, d, d.BufferWrite(m.b, 0, f32bytes(b)))
		ok(t, d, m.dispatch(d))
		got := make([]float32, n*n)
		ok(t, d, d.BufferRead(m.c, 0, f32bytes(got)))
		if e := maxErr(got, cpuMatmul(a, b, n)); e > 1e-4 {
			t.Fatalf("round %d err %g", round, e)
		}
	}
	// write between two queued dispatches must not reorder: dispatch(A,B) ; write A ; dispatch ; read
	a, b := randF(n*n, 40), randF(n*n, 41)
	ok(t, d, d.BufferWrite(m.a, 0, f32bytes(a)))
	ok(t, d, d.BufferWrite(m.b, 0, f32bytes(b)))
	ok(t, d, m.dispatch(d))
	ok(t, d, m.dispatch(d))
	a2 := randF(n*n, 42)
	ok(t, d, d.BufferWrite(m.a, 0, f32bytes(a2)))
	ok(t, d, m.dispatch(d))
	got := make([]float32, n*n)
	ok(t, d, d.BufferRead(m.c, 0, f32bytes(got)))
	if e := maxErr(got, cpuMatmul(a2, b, n)); e > 1e-4 {
		t.Fatalf("err %g", e)
	}
	ok(t, d, d.Sync())
}

func TestDestroyInvalidatesBindGroups(t *testing.T) {
	d := newDev(t)
	n := 32
	m := setupMatmul(t, d, n)
	a, b := randF(n*n, 1), randF(n*n, 2)
	ok(t, d, d.BufferWrite(m.a, 0, f32bytes(a)))
	ok(t, d, d.BufferWrite(m.b, 0, f32bytes(b)))
	ok(t, d, m.dispatch(d))
	ok(t, d, d.BufferDestroy(m.c))
	if e := m.dispatch(d); e != ErrInvalid {
		t.Fatalf("dispatch with destroyed buffer: %d", e)
	}
	m.c = mustBuf(t, d, uint64(n*n*4), UsageStorage)
	ok(t, d, m.dispatch(d))
	got := make([]float32, n*n)
	ok(t, d, d.BufferRead(m.c, 0, f32bytes(got)))
	if e := maxErr(got, cpuMatmul(a, b, n)); e > 1e-4 {
		t.Fatalf("err %g", e)
	}
}

func TestErrors(t *testing.T) {
	d := newDev(t)
	buf := mustBuf(t, d, 10, UsageStorage)

	// bad handles
	if e := d.BufferWrite(999, 0, []byte{1}); e != ErrInvalid {
		t.Fatalf("write bad handle: %d", e)
	}
	if e := d.BufferRead(0, 0, make([]byte, 1)); e != ErrInvalid {
		t.Fatalf("read handle 0: %d", e)
	}
	if e := d.BufferDestroy(999); e != ErrInvalid {
		t.Fatalf("destroy bad: %d", e)
	}
	if _, e := d.PipelineCreate(999, "main"); e != ErrInvalid {
		t.Fatalf("pipeline bad shader: %d", e)
	}
	if e := d.Dispatch(999, nil, 1, 1, 1); e != ErrInvalid {
		t.Fatalf("dispatch bad pipeline: %d", e)
	}

	// range
	if e := d.BufferWrite(buf, 8, make([]byte, 3)); e != ErrRange {
		t.Fatalf("write range: %d", e)
	}
	if e := d.BufferRead(buf, 11, make([]byte, 1)); e != ErrRange {
		t.Fatalf("read range: %d", e)
	}
	if e := d.BufferRead(buf, ^uint64(0), make([]byte, 4)); e != ErrRange {
		t.Fatalf("read huge offset: %d", e)
	}

	// bad WGSL
	h, e := d.ShaderCreate("this is not wgsl @@@")
	if e != ErrValidation || h != 0 {
		t.Fatalf("bad wgsl: h=%d e=%d", h, e)
	}
	if d.LastError() == "" {
		t.Fatal("expected message")
	}
	t.Logf("bad wgsl message: %s", d.LastError())

	// good shader, bad entry
	sh, e := d.ShaderCreate(matmulWGSL)
	ok(t, d, e)
	if h, e := d.PipelineCreate(sh, "nope"); e != ErrValidation || h != 0 {
		t.Fatalf("bad entry: h=%d e=%d", h, e)
	}
	t.Logf("bad entry message: %s", d.LastError())

	// bad bindings: missing, wrong slot, usage mismatch
	pipe, e := d.PipelineCreate(sh, "main")
	ok(t, d, e)
	big := mustBuf(t, d, 1024, UsageStorage)
	if e := d.Dispatch(pipe, []Binding{{0, big}}, 1, 1, 1); e != ErrValidation {
		t.Fatalf("missing bindings: %d", e)
	}
	t.Logf("missing binding message: %s", d.LastError())
	if e := d.Dispatch(pipe, []Binding{{0, big}, {1, big}, {2, big}, {9, big}}, 1, 1, 1); e != ErrValidation {
		t.Fatalf("wrong slot: %d", e)
	}
	// uniform slot bound to a storage-only buffer
	if e := d.Dispatch(pipe, []Binding{{0, big}, {1, big}, {2, big}, {3, big}}, 1, 1, 1); e != ErrValidation {
		t.Fatalf("usage mismatch: %d", e)
	}
	t.Logf("usage mismatch message: %s", d.LastError())
	if e := d.Dispatch(pipe, []Binding{{0, 12345}}, 1, 1, 1); e != ErrInvalid {
		t.Fatalf("bad buffer handle in binds: %d", e)
	}

	// device still works afterwards
	ok(t, d, d.BufferWrite(buf, 0, []byte{1, 2, 3}))
	got := make([]byte, 3)
	ok(t, d, d.BufferRead(buf, 0, got))
	if string(got) != "\x01\x02\x03" {
		t.Fatal("device broken after errors")
	}
	ok(t, d, d.Sync())
	if !strings.Contains(strings.ToLower(d.LastError()), "") {
		t.Fatal()
	}
}

func TestZeroSizeBuffer(t *testing.T) {
	d := newDev(t)
	h := mustBuf(t, d, 0, UsageStorage)
	ok(t, d, d.BufferWrite(h, 0, nil))
	ok(t, d, d.BufferRead(h, 0, nil))
	ok(t, d, d.BufferDestroy(h))
}

func BenchmarkDispatchSync1024(b *testing.B) {
	d := newDev(b)
	n := 1024
	m := setupMatmul(b, d, n)
	ok(b, d, d.BufferWrite(m.a, 0, f32bytes(randF(n*n, 1))))
	ok(b, d, d.BufferWrite(m.b, 0, f32bytes(randF(n*n, 2))))
	ok(b, d, m.dispatch(d))
	ok(b, d, d.Sync())
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ok(b, d, m.dispatch(d))
		ok(b, d, d.Sync())
	}
	b.ReportMetric(2*float64(n)*float64(n)*float64(n)*float64(b.N)/b.Elapsed().Seconds()/1e9, "GFLOP/s")
}

// Chunked submission makes a long wait on a backlog show steady progress: while the guest is
// blocked inside Device calls (Submit applies backpressure once the GPU has a deep queue, and
// the final Sync waits for the rest), LastProgress, read from another goroutine as the run
// watchdog does, keeps advancing as chunks complete.
func TestProgressVisibleWhileBlocked(t *testing.T) {
	d := newDev(t)
	defer d.Close()
	m := setupMatmul(t, d, 1024)
	if !d.LastProgress().IsZero() {
		t.Fatal("no progress expected before any work completed")
	}

	var mu sync.Mutex
	seen := map[int64]bool{}
	var maxGap time.Duration
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if p := d.LastProgress(); !p.IsZero() {
				mu.Lock()
				seen[p.UnixNano()] = true
				if g := time.Since(p); g > maxGap {
					maxGap = g
				}
				mu.Unlock()
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()

	// Queue work by wall-clock target rather than a fixed dispatch count: per-dispatch speed
	// varies widely across GPUs, and completion updates are batched at roughly queueAge cadence,
	// so a fixed count can finish in too few cadence periods to observe steady progress.
	const target = 3 * time.Second
	start := time.Now()
	dispatches := 0
	for time.Since(start) < target {
		ok(t, d, m.dispatch(d))
		dispatches++
	}
	ok(t, d, d.Sync())
	total := time.Since(start)
	close(stop)
	<-done

	mu.Lock()
	defer mu.Unlock()
	t.Logf("%d dispatches, dispatch+sync took %v; %d distinct progress stamps; max staleness %v",
		dispatches, total, len(seen), maxGap)
	// Completions are observed in batches at roughly queueAge cadence. Require at least half
	// the cadence-implied updates (with a floor of 8) so the test still detects progress that
	// only appears at the very start/end, without being tied to a particular GPU's speed.
	wantUpdates := max(8, int(total/(2*queueAge)))
	if len(seen) < wantUpdates {
		t.Errorf("only %d progress updates during %v of GPU work (want >= %d)", len(seen), total, wantUpdates)
	}
	if maxGap > time.Second {
		t.Errorf("progress went stale for %v while work was flowing", maxGap)
	}
}

// Results must be correct regardless of how dispatches are chunked, including chunk
// boundaries that fall between dependent dispatches. Ping-pong: X <- X*B, 70 times.
func TestChunkingPreservesOrderAndResults(t *testing.T) {
	d := newDev(t)
	defer d.Close()
	const n = 32
	m := setupMatmul(t, d, n)
	x0 := make([]float32, n*n)
	for i := 0; i < n; i++ {
		x0[i*n+i] = 1 // identity
	}
	b := randF(n*n, 3)
	for i := range b {
		b[i] *= 0.1 // keep B^k bounded
	}
	ok(t, d, d.BufferWrite(m.a, 0, f32bytes(x0)))
	ok(t, d, d.BufferWrite(m.b, 0, f32bytes(b)))

	ping := []Binding{{0, m.a}, {1, m.b}, {2, m.c}, {3, m.p}} // c = a*b
	pong := []Binding{{0, m.c}, {1, m.b}, {2, m.a}, {3, m.p}} // a = c*b
	want := x0
	const rounds = 70 // crosses several chunk boundaries (16 passes, then adaptive)
	for i := 0; i < rounds; i++ {
		binds := ping
		if i%2 == 1 {
			binds = pong
		}
		ok(t, d, d.Dispatch(m.pipe, binds, n/16, n/16, 1))
		want = cpuMatmul(want, b, n)
	}
	ok(t, d, d.Sync())
	res := m.c // rounds is even: last write went to a (pong), so read a
	if rounds%2 == 0 {
		res = m.a
	}
	got := make([]float32, n*n)
	ok(t, d, d.BufferRead(res, 0, f32bytes(got)))
	if e := maxErr(got, want); e > 1e-4 {
		t.Fatalf("max err %g after %d chained dispatches", e, rounds)
	}
}

// Liveness timestamps must carry Go's monotonic clock reading so that wall-clock jumps
// (NTP step, sleep/wake) cannot masquerade as a stalled GPU.
func TestProgressTimestampIsMonotonic(t *testing.T) {
	f := NewFake()
	f.MarkProgress()
	if s := f.LastProgress().String(); !strings.Contains(s, "m=") {
		t.Errorf("fake progress time lost its monotonic reading: %s", s)
	}
	d := newDev(t)
	defer d.Close()
	m := setupMatmul(t, d, 64)
	ok(t, d, m.dispatch(d))
	ok(t, d, d.Sync())
	if s := d.LastProgress().String(); !strings.Contains(s, "m=") {
		t.Errorf("backend progress time lost its monotonic reading: %s", s)
	}
}

func TestInfoHasRealAdapterName(t *testing.T) {
	d := newDev(t)
	defer d.Close()
	in := d.Info()
	t.Logf("Info: %+v", in)
	if in.Name == "" || strings.HasPrefix(in.Name, "0x") {
		t.Errorf("Info().Name = %q, want a real adapter name", in.Name)
	}
	if in.Backend == "" || in.MaxBufferSize == 0 {
		t.Errorf("incomplete info: %+v", in)
	}
}
