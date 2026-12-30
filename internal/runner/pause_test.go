package runner

import (
	"bytes"
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tetratelabs/wazero"

	"gpurun/internal/ctl"
	"gpurun/internal/events"
	"gpurun/internal/gpu"
	"gpurun/internal/pkg"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }
func (s *syncBuf) ticks() int                  { return strings.Count(s.String(), "tick ") }

type pausableRun struct {
	t      *testing.T
	c      *ctl.Control
	out    *syncBuf
	done   chan struct{}
	code   int
	err    error
	events []map[string]any
	rec    *events.Recorder
}

// startPausable runs the pausable guest (internal/abi/testdata/pausable) under Run with a Control.
func startPausable(t *testing.T, p *pkg.Package, dev gpu.Device, cfg Config, ctx context.Context, args ...string) *pausableRun {
	t.Helper()
	r := &pausableRun{t: t, c: ctl.New(), out: &syncBuf{}, done: make(chan struct{})}
	rec, err := events.Open(t.TempDir(), "pause")
	if err != nil {
		t.Fatal(err)
	}
	r.rec = rec
	cfg.Rec, cfg.Control, cfg.CompilationCache = rec, r.c, warmCache
	go func() {
		defer close(r.done)
		r.code, r.err = Run(ctx, p, dev, cfg, r.out, r.out, args)
	}()
	return r
}

func (r *pausableRun) wait(d time.Duration) {
	r.t.Helper()
	select {
	case <-r.done:
	case <-time.After(d):
		r.t.Fatalf("run did not finish within %v; output: %q", d, r.out.String())
	}
	r.rec.Close()
	events.Read(r.rec.Path(), func(line []byte) bool { r.events = append(r.events, parseLine(r.t, line)); return true })
}

func (r *pausableRun) waitTicks(n int) {
	r.t.Helper()
	for end := time.Now().Add(15 * time.Second); r.out.ticks() < n; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			r.t.Fatalf("guest never reached %d ticks (output %q)", n, r.out.String())
		}
	}
}

func (r *pausableRun) pause() {
	r.t.Helper()
	r.c.Pause()
	if !r.c.WaitState(context.Background(), ctl.Paused, 10*time.Second) {
		r.t.Fatal("guest never reached a pause point")
	}
}

var (
	warmOnce  sync.Once
	warmCache = wazero.NewCompilationCache()
)

// pausablePkg builds the guest and compiles it once into the shared cache, so tests that set a
// short timeout (which counts compilation) are not racing the compiler.
func pausablePkg(t *testing.T, manifest string) *pkg.Package {
	p := guestPackage(t, "pausable", manifest)
	warmOnce.Do(func() {
		Run(context.Background(), p, gpu.NewFake(), Config{CompilationCache: warmCache}, io.Discard, io.Discard, []string{"count", "1"})
	})
	return p
}

// A cap of 2 s on a run that is paused for 3 s in the middle must not fire: paused time is excluded.
func TestPauseExcludesTimeoutClock(t *testing.T) {
	p := pausablePkg(t, `{"name":"pz","entry":"main.wasm","limits":{"timeout_seconds":2,"heartbeat_timeout_seconds":30}}`)
	r := startPausable(t, p, gpu.NewFake(), Config{}, context.Background(), "count", "60") // ~1.3 s of work
	r.waitTicks(5)
	r.pause()
	n := r.out.ticks()
	time.Sleep(3 * time.Second) // longer than the whole cap
	if got := r.out.ticks(); got != n {
		t.Fatalf("progress while paused: %d -> %d", n, got)
	}
	r.c.Resume()
	r.wait(20 * time.Second)
	if r.code != 0 || !strings.Contains(r.out.String(), "done") {
		t.Fatalf("code %d err %v: a paused run must not time out\n%s", r.code, r.err, r.out.String())
	}
	end := find(r.events, "run_end")[0]
	if end["reason"] != "ok" {
		t.Errorf("run_end %v", end)
	}
}

// The cap still fires for time the guest spends running.
func TestTimeoutStillFiresWhenNotPaused(t *testing.T) {
	p := pausablePkg(t, `{"name":"pz","entry":"main.wasm","limits":{"timeout_seconds":1,"heartbeat_timeout_seconds":30}}`)
	r := startPausable(t, p, gpu.NewFake(), Config{}, context.Background(), "count", "100000")
	r.waitTicks(3)
	r.pause()
	time.Sleep(1500 * time.Millisecond) // paused: the clock is stopped
	if r.c.State() != ctl.Paused {
		t.Fatal("expected still paused (no timeout while paused)")
	}
	r.c.Resume()
	r.wait(20 * time.Second)
	if r.code != 124 {
		t.Fatalf("code %d err %v", r.code, r.err)
	}
	if end := find(r.events, "run_end")[0]; end["reason"] != "timeout" {
		t.Errorf("run_end %v", end)
	}
}

// A 400 ms liveness limit survives a 1.5 s pause and still catches a stall afterwards.
func TestPauseExcludesWatchdogClock(t *testing.T) {
	p := pausablePkg(t, `{"name":"pz","entry":"main.wasm"}`)
	r := startPausable(t, p, gpu.NewFake(), Config{HeartbeatTimeout: 400 * time.Millisecond}, context.Background(), "count", "150")
	r.waitTicks(5)
	r.pause()
	time.Sleep(1500 * time.Millisecond)
	r.c.Resume()
	r.wait(20 * time.Second)
	if r.code != 0 {
		t.Fatalf("code %d err %v\n%s", r.code, r.err, r.out.String())
	}
	if len(find(r.events, "guest_stalled")) != 0 {
		t.Errorf("a paused guest was reported stalled: %v", types(r.events))
	}
	for _, typ := range []string{"pause_requested", "paused", "resumed"} {
		if len(find(r.events, typ)) != 1 {
			t.Errorf("want one %s event, events: %v", typ, types(r.events))
		}
	}
	if res := find(r.events, "resumed")[0]; res["paused_ms"].(float64) < 1400 {
		t.Errorf("resumed %v", res)
	}
}

// While only *requested* (the guest is in CPU code), the watchdog keeps running and kills it.
func TestPausingGuestStillWatchdogged(t *testing.T) {
	p := pausablePkg(t, `{"name":"pz","entry":"main.wasm"}`)
	r := startPausable(t, p, gpu.NewFake(), Config{HeartbeatTimeout: 300 * time.Millisecond}, context.Background(), "spin")
	for end := time.Now().Add(20 * time.Second); !strings.Contains(r.out.String(), "spinning"); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("guest never started")
		}
	}
	r.c.Pause() // the guest is in a pure CPU loop: the pause cannot take effect, so the watchdog must still act
	r.wait(20 * time.Second)
	if r.code != ExitCodeHeartbeatStall {
		t.Fatalf("code %d err %v", r.code, r.err)
	}
}

func TestCancelDuringPause(t *testing.T) {
	p := pausablePkg(t, `{"name":"pz","entry":"main.wasm","limits":{"heartbeat_timeout_seconds":30}}`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := startPausable(t, p, gpu.NewFake(), Config{}, ctx, "count", "100000")
	r.waitTicks(3)
	r.pause()
	start := time.Now()
	cancel()
	r.wait(10 * time.Second)
	if r.code != 130 {
		t.Fatalf("code %d err %v", r.code, r.err)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("cancel took %v", time.Since(start))
	}
	if end := find(r.events, "run_end")[0]; end["reason"] != "interrupted" {
		t.Errorf("run_end %v", end)
	}
}

// The guest's monotonic clock does not see the pause.
func TestGuestClockExcludesPause(t *testing.T) {
	p := pausablePkg(t, `{"name":"pz","entry":"main.wasm"}`)
	r := startPausable(t, p, gpu.NewFake(), Config{}, context.Background(), "clock")
	r.waitTicks(1)
	r.pause()
	time.Sleep(700 * time.Millisecond)
	r.c.Resume()
	r.wait(20 * time.Second)
	if r.code != 0 {
		t.Fatalf("code %d err %v\n%s", r.code, r.err, r.out.String())
	}
	if !strings.Contains(r.out.String(), "monotonic-excludes-pause") {
		t.Errorf("guest saw the pause in its monotonic clock:\n%s", r.out.String())
	}
}

// A checkpoint-capable package without a GPU slot still gets the gpu module (no device), so a
// CPU-only guest can heartbeat, poll and checkpoint; the GPU is simply not there.
func TestCheckpointCapableGuestRunsWithoutGPU(t *testing.T) {
	p := pausablePkg(t, `{"name":"pz","entry":"main.wasm","checkpoint":{"supported":true}}`)
	r := startPausable(t, p, nil, Config{}, context.Background(), "count", "5")
	r.wait(20 * time.Second)
	if r.code != 0 || !strings.Contains(r.out.String(), "done") {
		t.Fatalf("code %d err %v\n%s", r.code, r.err, r.out.String())
	}
	// ... but a package that does not declare checkpoint support does not (it traps at instantiation).
	p2 := pausablePkg(t, `{"name":"pz","entry":"main.wasm"}`)
	r2 := startPausable(t, p2, nil, Config{}, context.Background(), "count", "5")
	r2.wait(20 * time.Second)
	if r2.code == 0 {
		t.Error("an undeclared guest must not get the gpu module without a device")
	}
}

func TestStopRequestedExitIsStopped(t *testing.T) {
	p := pausablePkg(t, `{"name":"pz","entry":"main.wasm","checkpoint":{"supported":true}}`)
	r := startPausable(t, p, gpu.NewFake(), Config{}, context.Background(), "poll")
	time.Sleep(100 * time.Millisecond)
	r.c.RequestStop()
	r.wait(20 * time.Second)
	if r.code != 75 {
		t.Fatalf("code %d err %v\n%s", r.code, r.err, r.out.String())
	}
	if end := find(r.events, "run_end")[0]; end["reason"] != "stopped" {
		t.Errorf("run_end %v", end)
	}
}
