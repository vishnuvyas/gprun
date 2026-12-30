//go:build cgo

package gpu

import (
	"encoding/binary"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// Regression tests for silent loss of queued GPU work.
//
// wgpu-native's blocking device.Poll(wait=true, ...) gives up after 5 s, returns "queue empty"
// while the GPU is still working, and wgpu then treats those submissions as finished; work that
// depends on Queue.WriteBuffer staging memory is silently dropped (a training loop that queued
// ~40 steps of 170 dispatches + an 8 KB write each lost every step after the 40th, with no
// error). The backend therefore only ever polls non-blockingly, bounds the work it lets queue
// up, and verifies an epoch canary at readbacks. These tests need more than 5 s of GPU work
// to be meaningful; the work is sized by calibration so a fast GPU still crosses the 5 s mark.

const burnWGSLTemplate = `
@group(0) @binding(0) var<storage, read> hdr : array<u32>;
@group(0) @binding(1) var<storage, read_write> cnt : array<atomic<u32>>;
@group(0) @binding(2) var<storage, read_write> junk : array<f32>;
@compute @workgroup_size(64)
fn main(@builtin(global_invocation_id) gid : vec3<u32>) {
  let s = hdr[0];
  var a : f32 = f32(gid.x);
  for (var i = 0u; i < BURN; i = i + 1u) { a = a * 1.0001 + 0.5; }
  junk[gid.x] = a;
  if (gid.x != 0u) { return; }
  atomicAdd(&cnt[2000u], 1u);                  // dispatches executed
  atomicAdd(&cnt[s], 1u);                      // dispatches executed for step s
  if (hdr[2047] != s * 3u + 2047u) {           // step header must have arrived intact
    atomicAdd(&cnt[1024u + s], 1u);
  }
}
`

const rigHdrBytes = 8192

type burnRig struct {
	d              Device
	hdr, cnt, junk Handle
	pipe           Handle
	binds          []Binding
	heavy          int
	hdrData        []byte
}

func newBurnRig(t testing.TB, d Device, burn, heavy int) *burnRig {
	t.Helper()
	r := &burnRig{d: d, heavy: heavy, hdrData: make([]byte, rigHdrBytes)}
	r.hdr = mustBuf(t, d, rigHdrBytes, UsageStorage)
	r.cnt = mustBuf(t, d, 8192, UsageStorage)
	r.junk = mustBuf(t, d, 4<<20, UsageStorage)
	sh, e := d.ShaderCreate(strings.Replace(burnWGSLTemplate, "BURN", fmt.Sprintf("%du", burn), 1))
	ok(t, d, e)
	r.pipe, e = d.PipelineCreate(sh, "main")
	ok(t, d, e)
	r.binds = []Binding{{0, r.hdr}, {1, r.cnt}, {2, r.junk}}
	return r
}

// step queues one training-step-like unit: an 8 KB header write plus nd dispatches.
func (r *burnRig) step(t testing.TB, s, nd int) {
	t.Helper()
	for i := 0; i < rigHdrBytes/4; i++ {
		binary.LittleEndian.PutUint32(r.hdrData[i*4:], uint32(s*3+i))
	}
	binary.LittleEndian.PutUint32(r.hdrData, uint32(s))
	ok(t, r.d, r.d.BufferWrite(r.hdr, 0, r.hdrData))
	for j := 0; j < nd; j++ {
		ok(t, r.d, r.d.Dispatch(r.pipe, r.binds, uint32(r.heavy), 1, 1))
	}
}

// result reads the counters back: steps with all nd dispatches and an intact header, and the
// total number of dispatches executed.
func (r *burnRig) result(t testing.TB, steps, nd int) (good int, total uint32) {
	t.Helper()
	b := make([]byte, 8192)
	ok(t, r.d, r.d.BufferRead(r.cnt, 0, b))
	for s := 0; s < steps; s++ {
		if int(binary.LittleEndian.Uint32(b[s*4:])) == nd && binary.LittleEndian.Uint32(b[4096+s*4:]) == 0 {
			good++
		}
	}
	return good, binary.LittleEndian.Uint32(b[8000:])
}

// calibrate returns a burn count making one burnRig dispatch take about `target`.
func calibrate(t testing.TB, d Device, heavy int, nd int, perStep time.Duration) int {
	t.Helper()
	const probe = 20000
	r := newBurnRig(t, d, probe, heavy)
	r.step(t, 0, nd)
	ok(t, d, d.Sync())
	start := time.Now()
	for s := 1; s <= 3; s++ {
		r.step(t, s, nd)
	}
	ok(t, d, d.Sync())
	got := time.Since(start) / 3
	burn := int(float64(probe) * float64(perStep) / float64(got))
	return max(burn, 100)
}

// The original failure pattern: many steps of (queue write + ~170 dispatches), no sync, more
// than 5 s of GPU work in total.
func TestUnsyncedStepsWithQueueWritesSurvive5sWait(t *testing.T) {
	if testing.Short() {
		t.Skip("needs ~7 s of GPU work")
	}
	d := newDev(t)
	const nd, heavy = 170, 256
	perStep := 50 * time.Millisecond
	burn := calibrate(t, d, heavy, nd, perStep)
	r := newBurnRig(t, d, burn, heavy)
	steps := int((7 * time.Second) / perStep)
	start := time.Now()
	for s := 0; s < steps; s++ {
		r.step(t, s, nd)
	}
	good, total := r.result(t, steps, nd)
	t.Logf("%d steps x %d dispatches, burn %d: %v wall, %d good, %d/%d dispatches executed", steps, nd, burn, time.Since(start), good, total, steps*nd)
	if good != steps || int(total) != steps*nd {
		t.Fatalf("work lost: %d of %d steps intact, %d of %d dispatches executed", good, steps, total, steps*nd)
	}
	if time.Since(d.LastProgress()) > 5*time.Second {
		t.Error("LastProgress is stale after a long run")
	}
}

// longChunk queues one chunk of GPU work that takes ~7 s and then Syncs. It returns how long
// Sync took, how long a read right after it took, and the dispatches the GPU executed.
func longChunk(t testing.TB, d Device) (syncDur, readDur time.Duration, exec uint32) {
	t.Helper()
	const heavy = 256
	// One dispatch at 1M iterations, to scale from.
	probe := newBurnRig(t, d, 1_000_000, heavy)
	probe.step(t, 0, 1)
	start := time.Now()
	ok(t, d, d.Sync())
	one := time.Since(start)
	burn := int(float64(1_000_000) * float64(900*time.Millisecond) / float64(one))
	const n = initialChunk // exactly one first chunk: ~7 s inside a single submission
	r := newBurnRig(t, d, burn, heavy)
	r.step(t, 0, n)
	start = time.Now()
	ok(t, d, d.Sync())
	syncDur = time.Since(start)
	start = time.Now()
	_, exec = r.result(t, 1, n)
	readDur = time.Since(start)
	return syncDur, readDur, exec
}

// A single submission that outlasts 5 s: Sync must return only when the GPU is really done.
func TestSyncWaitsOutSubmissionLongerThan5s(t *testing.T) {
	if testing.Short() {
		t.Skip("needs ~8 s of GPU work")
	}
	d := newDev(t)
	syncDur, readDur, exec := longChunk(t, d)
	t.Logf("Sync took %v, the read right after took %v, %d dispatches executed", syncDur, readDur, exec)
	if syncDur < 5500*time.Millisecond {
		t.Skipf("GPU too fast to exceed the 5 s wait cap (%v)", syncDur)
	}
	if readDur > 500*time.Millisecond {
		t.Errorf("Sync returned while the GPU was still working: a read right after still waited %v", readDur)
	}
	if exec != initialChunk {
		t.Errorf("%d of %d dispatches executed", exec, initialChunk)
	}
}

// If a submission is ever lost, the next readback must fail the device loudly, not return
// zeros, and the failure must be sticky.
func TestCanaryDetectsLostSubmission(t *testing.T) {
	d := newDev(t)
	w := d.(*wgpuDevice)
	m := setupMatmul(t, d, 64)
	ok(t, d, m.dispatch(d))
	ok(t, d, d.Sync())
	got := make([]byte, 16)
	ok(t, d, d.BufferRead(m.p, 0, got)) // healthy: passes the check

	w.canaryWant++ // as if a submitted chunk never executed
	if e := d.BufferRead(m.p, 0, got); e != ErrDevice || !strings.Contains(d.LastError(), "GPU work was lost") {
		t.Fatalf("lost submission not reported: errno %d, %q", e, d.LastError())
	}
	for name, e := range map[string]Errno{
		"dispatch": m.dispatch(d),
		"sync":     d.Sync(),
		"write":    d.BufferWrite(m.p, 0, got),
		"read":     d.BufferRead(m.p, 0, got),
	} {
		if e != ErrDevice {
			t.Errorf("%s after failure: errno %d, want ErrDevice", name, e)
		}
	}
	if !strings.Contains(d.LastError(), "GPU work was lost") {
		t.Errorf("LastError lost the cause: %q", d.LastError())
	}
}

// A guest that only writes (no dispatches) must not pin unbounded staging memory: queue
// writes are pushed out with submissions of their own.
func TestQueueWritesAloneAreFlushedAndBounded(t *testing.T) {
	d := newDev(t)
	w := d.(*wgpuDevice)
	const sz = 4 << 20
	h := mustBuf(t, d, sz, UsageStorage)
	data := make([]byte, sz)
	const writes = 40 // 160 MB of queue writes
	for i := 0; i < writes; i++ {
		for j := range data {
			data[j] = byte(i + j)
		}
		ok(t, d, d.BufferWrite(h, 0, data))
	}
	w.mon.mu.Lock()
	subs := w.mon.submitted
	w.mon.mu.Unlock()
	if subs == 0 {
		t.Error("160 MB of queue writes were never flushed with a submission")
	}
	got := make([]byte, sz)
	ok(t, d, d.BufferRead(h, 0, got))
	for j := range got {
		if got[j] != byte(writes-1+j) {
			t.Fatalf("byte %d = %d, want %d", j, got[j], byte(writes-1+j))
		}
	}
}

// Opt-in (GPURUN_REPRO=1) demonstration of how the legacy blocking wait behaves behind the
// Device API. The device lock serializes host calls behind the blocked wait, so at this level
// the symptom is a host stall of ~5 s per long submission rather than lost work; the lost work
// shows with raw wgpu (TestReproRawWgpuWaitCap).
func TestReproLegacyBlockingWait(t *testing.T) {
	if os.Getenv("GPURUN_REPRO") == "" {
		t.Skip("set GPURUN_REPRO=1 to run the legacy-behavior demonstration")
	}
	legacyBlockingWait = true
	defer func() { legacyBlockingWait = false }()
	d := newDev(t)
	syncDur, readDur, exec := longChunk(t, d)
	t.Logf("LEGACY: Sync took %v, the read right after took %v, %d dispatches executed", syncDur, readDur, exec)
}
