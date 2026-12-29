package runner

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"gpurun/internal/events"
	"gpurun/internal/gpu"
)

// blockingDevice stands in for a hung GPU: Sync blocks until released.
type blockingDevice struct {
	*gpu.Fake
	release chan struct{}
	once    sync.Once
}

func (d *blockingDevice) Sync() gpu.Errno {
	<-d.release
	return gpu.OK
}
func (d *blockingDevice) unblock() { d.once.Do(func() { close(d.release) }) }

func runWD(t *testing.T, mode string, dev gpu.Device, cfg Config) (code int, errMsg string, ev []map[string]any, stdout, stderr string) {
	t.Helper()
	p := guestPackage(t, "beater", `{"name":"wd","entry":"main.wasm","args":["`+mode+`"],"limits":{"timeout_seconds":60}}`)
	rec, err := events.Open(t.TempDir(), "wd")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Rec = rec
	var so, se bytes.Buffer
	code, rerr := Run(context.Background(), p, dev, cfg, &so, &se, nil)
	rec.Close()
	events.Read(rec.Path(), func(line []byte) bool { ev = append(ev, parseLine(t, line)); return true })
	if rerr != nil {
		errMsg = rerr.Error()
	}
	return code, errMsg, ev, so.String(), se.String()
}

func TestWatchdogLeavesHeartbeatingGuestAlone(t *testing.T) {
	// The guest runs ~1.2s but heartbeats every 100ms, well inside a 500ms limit.
	code, errMsg, ev, out, _ := runWD(t, "beat", gpu.NewFake(), Config{HeartbeatTimeout: 500 * time.Millisecond})
	if code != 0 || !strings.Contains(out, "done") {
		t.Fatalf("code=%d err=%q out=%q", code, errMsg, out)
	}
	if len(find(ev, "guest_stalled")) != 0 {
		t.Errorf("unexpected stall: %v", types(ev))
	}
}

func TestWatchdogKillsSilentGuest(t *testing.T) {
	start := time.Now()
	code, errMsg, ev, out, _ := runWD(t, "silent", gpu.NewFake(), Config{HeartbeatTimeout: 400 * time.Millisecond})
	if code != ExitCodeHeartbeatStall {
		t.Fatalf("code=%d err=%q", code, errMsg)
	}
	if took := time.Since(start); took > 20*time.Second {
		t.Errorf("took %v", took)
	}
	if !strings.Contains(out, "start silent") {
		t.Errorf("stdout=%q", out)
	}
	if st := find(ev, "guest_stalled"); len(st) != 1 || st[0]["limit_ms"].(float64) != 400 {
		t.Errorf("guest_stalled: %v", st)
	}
	end := ev[len(ev)-1]
	if end["type"] != "run_end" || end["reason"] != "heartbeat_timeout" || end["forced_exit"] != nil {
		t.Errorf("run_end: %v", end) // a guest running wasm code stops gracefully, no forced exit
	}
}

func TestWatchdogCountsFromLastHeartbeat(t *testing.T) {
	// 3 heartbeats (~300ms) then silence: terminated ~limit after the last one, not after start.
	_, _, ev, _, _ := runWD(t, "beat-then-spin", gpu.NewFake(), Config{HeartbeatTimeout: 600 * time.Millisecond})
	st := find(ev, "guest_stalled")
	if len(st) != 1 {
		t.Fatalf("guest_stalled: %v (%v)", st, types(ev))
	}
	if since := st[0]["since_last_liveness_ms"].(float64); since < 600 || since > 5000 {
		t.Errorf("since_last_liveness_ms = %v", since)
	}
	end := ev[len(ev)-1]["stats"].(map[string]any)
	if end["guest_heartbeats"].(float64) != 3 {
		t.Errorf("stats: %v", end)
	}
}

func TestWatchdogForcesExitWhenBlockedInHostCall(t *testing.T) {
	dev := &blockingDevice{Fake: gpu.NewFake(), release: make(chan struct{})}
	defer dev.unblock()
	forced := make(chan int, 1)
	cfg := Config{
		HeartbeatTimeout: 300 * time.Millisecond,
		StallGrace:       300 * time.Millisecond,
		// A real run exits the process here; the test records the call and releases the
		// "GPU" so the blocked goroutine can finish.
		ForceExit: func(code int) { forced <- code; dev.unblock() },
	}
	code, _, ev, _, errOut := runWD(t, "sync", dev, cfg)
	select {
	case c := <-forced:
		if c != ExitCodeHeartbeatStall {
			t.Errorf("forced exit code %d", c)
		}
	default:
		t.Fatal("ForceExit was never called although the guest was stuck in a host call")
	}
	_ = code
	if !strings.Contains(errOut, "forcing exit") || !strings.Contains(errOut, `"sync"`) {
		t.Errorf("stderr should say where it was blocked: %q", errOut)
	}
	ends := find(ev, "run_end")
	if len(ends) != 1 {
		t.Fatalf("exactly one run_end expected, got %d", len(ends))
	}
	if ends[0]["forced_exit"] != true || ends[0]["reason"] != "heartbeat_timeout" {
		t.Errorf("run_end: %v", ends[0])
	}
	st := find(ev, "guest_stalled")
	if len(st) != 1 || st[0]["in_call"] != "sync" {
		t.Errorf("guest_stalled should name the blocking call: %v", st)
	}
}

func TestNoWatchdogWithoutGPU(t *testing.T) {
	// dev == nil: the guest has no way to heartbeat, so it must not be killed for silence.
	p := buildPackage(t, `{"name":"nogpu","entry":"main.wasm","limits":{"timeout_seconds":20,"heartbeat_timeout_seconds":1}}`)
	var so, se bytes.Buffer
	code, err := Run(context.Background(), p, nil, Config{HeartbeatTimeout: time.Millisecond}, &so, &se, []string{"0"})
	if code != 0 || err != nil {
		t.Fatalf("code=%d err=%v", code, err)
	}
}

// A CPU-bound guest (no GPU calls at all) stays alive purely through heartbeat calls: the
// same API a GPU-phase guest uses. 1.5s of work under a 400ms limit.
func TestWatchdogCPUBoundGuestHeartbeats(t *testing.T) {
	code, errMsg, ev, out, _ := runWD(t, "cpu-beat", gpu.NewFake(), Config{HeartbeatTimeout: 400 * time.Millisecond})
	if code != 0 || !strings.Contains(out, "done beats true") {
		t.Fatalf("code=%d err=%q out=%q", code, errMsg, out)
	}
	if len(find(ev, "guest_stalled")) != 0 {
		t.Errorf("CPU-side heartbeats must keep the guest alive: %v", types(ev))
	}
	end := ev[len(ev)-1]["stats"].(map[string]any)
	if ops := end["ops"].(map[string]any); ops["sync"] != nil || ops["dispatch"] != nil {
		t.Errorf("this guest must not have made GPU calls: %v", ops)
	}
}

// Heartbeats from either phase reset the same deadline; the guest is killed only when both
// the CPU side and the GPU side have gone silent.
func TestWatchdogEitherSideKeepsAlive(t *testing.T) {
	start := time.Now()
	code, _, ev, out, _ := runWD(t, "mixed", gpu.NewFake(), Config{HeartbeatTimeout: 400 * time.Millisecond})
	if code != ExitCodeHeartbeatStall {
		t.Fatalf("code=%d", code)
	}
	// It survived 0.5s of CPU phase + 0.5s of GPU phase (together > the 400ms limit), then
	// was killed ~400ms after the last heartbeat, in the silent phase.
	if !strings.Contains(out, "phase2 gpu") || !strings.Contains(out, "phase3 silent") {
		t.Errorf("guest did not reach the silent phase: %q", out)
	}
	if time.Since(start) < 1400*time.Millisecond {
		t.Errorf("killed too early: %v", time.Since(start))
	}
	st := find(ev, "guest_stalled")
	if len(st) != 1 {
		t.Fatalf("guest_stalled: %v", st)
	}
	stats := ev[len(ev)-1]["stats"].(map[string]any)
	if stats["guest_heartbeats"].(float64) < 15 || stats["ops"].(map[string]any)["sync"] == nil {
		t.Errorf("stats: %v", stats)
	}
}

// noProgressDevice answers calls instantly but never reports GPU progress (a GPU that is
// accepting calls yet completing nothing).
type noProgressDevice struct{ *gpu.Fake }

func (noProgressDevice) LastProgress() time.Time { return time.Time{} }

// GPU progress is liveness: a guest that only ever calls into a GPU that keeps completing work
// is never killed, even though it never calls heartbeat.
func TestWatchdogGPUProgressCountsAsLiveness(t *testing.T) {
	code, errMsg, ev, out, _ := runWD(t, "gpu-busy", gpu.NewFake(), Config{HeartbeatTimeout: 400 * time.Millisecond})
	if code != 0 || !strings.Contains(out, "done") {
		t.Fatalf("code=%d err=%q out=%q", code, errMsg, out)
	}
	stats := ev[len(ev)-1]["stats"].(map[string]any)
	if stats["guest_heartbeats"].(float64) != 0 || len(find(ev, "guest_stalled")) != 0 {
		t.Errorf("stats=%v events=%v", stats, types(ev))
	}
}

// ...but GPU calls that make no progress are not liveness.
func TestWatchdogGPUCallsWithoutProgressDoNotCount(t *testing.T) {
	code, _, ev, _, _ := runWD(t, "gpu-silent", noProgressDevice{gpu.NewFake()}, Config{HeartbeatTimeout: 400 * time.Millisecond})
	if code != ExitCodeHeartbeatStall {
		t.Fatalf("code=%d", code)
	}
	stats := ev[len(ev)-1]["stats"].(map[string]any)
	if n := stats["ops"].(map[string]any)["sync"].(map[string]any)["calls"].(float64); n < 100 {
		t.Errorf("expected a busy GPU-calling guest, got %v sync calls", n)
	}
	if stats["guest_heartbeats"].(float64) != 0 {
		t.Errorf("stats: %v", stats)
	}
}

// A guest blocked in one long GPU wait cannot heartbeat. If the GPU keeps completing chunks
// of its backlog the whole time, it must not be killed (no graceful stop, no forced exit).
func TestWatchdogLongBlockedWaitWithProgressSurvives(t *testing.T) {
	dev := &blockingDevice{Fake: gpu.NewFake(), release: make(chan struct{})}
	defer dev.unblock()
	stopProg := make(chan struct{})
	go func() { // the "GPU": completes a chunk every 100ms for 1.5s, then the wait ends
		defer dev.unblock()
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()
		deadline := time.After(1500 * time.Millisecond)
		for {
			select {
			case <-t.C:
				dev.MarkProgress()
			case <-deadline:
				return
			case <-stopProg:
				return
			}
		}
	}()
	defer close(stopProg)
	forced := make(chan int, 1)
	cfg := Config{
		HeartbeatTimeout: 400 * time.Millisecond,
		StallGrace:       200 * time.Millisecond,
		ForceExit:        func(code int) { forced <- code },
	}
	code, errMsg, ev, out, _ := runWD(t, "sync", dev, cfg)
	if code != 0 || !strings.Contains(out, "done") {
		t.Fatalf("a progressing GPU wait was killed: code=%d err=%q events=%v", code, errMsg, types(ev))
	}
	select {
	case c := <-forced:
		t.Fatalf("ForceExit(%d) called although the GPU was making progress", c)
	default:
	}
	if len(find(ev, "guest_stalled")) != 0 {
		t.Errorf("unexpected stall: %v", types(ev))
	}
}

// With no timeout_seconds (the default) a run has no overall wall-clock limit: only the
// liveness watchdog guards it.
func TestNoOverallTimeoutByDefault(t *testing.T) {
	p := guestPackage(t, "beater", `{"name":"long","entry":"main.wasm","args":["beat"]}`)
	if p.Manifest.Limits.TimeoutSeconds != 0 {
		t.Fatalf("default timeout = %d, want 0 (unlimited)", p.Manifest.Limits.TimeoutSeconds)
	}
	rec, _ := events.Open(t.TempDir(), "long")
	var so, se bytes.Buffer
	code, err := Run(context.Background(), p, gpu.NewFake(), Config{Rec: rec, Heartbeat: 100 * time.Millisecond}, &so, &se, nil)
	rec.Close()
	if code != 0 || err != nil || !strings.Contains(so.String(), "done") {
		t.Fatalf("code=%d err=%v out=%q", code, err, so.String())
	}
	var sawHB bool
	events.Read(rec.Path(), func(line []byte) bool {
		m := parseLine(t, line)
		if m["type"] == "host_heartbeat" {
			sawHB = true
			if _, has := m["timeout_remaining_ms"]; has {
				t.Errorf("unlimited runs must not report timeout_remaining_ms: %v", m)
			}
		}
		return true
	})
	if !sawHB {
		t.Error("no host heartbeat seen")
	}
}

// Config.Liveness (lazy input bytes arriving) keeps a guest alive exactly while it reports progress:
// a guest that calls the GPU but never beats is spared for the 1.2 s the external source is
// "moving", then killed a heartbeat-timeout after it goes quiet.
func TestWatchdogExternalLivenessCounts(t *testing.T) {
	until := time.Now().Add(1200 * time.Millisecond)
	var runCtx context.Context
	cfg := Config{
		HeartbeatTimeout: 400 * time.Millisecond,
		Liveness: func() time.Time {
			if n := time.Now(); n.Before(until) {
				return n
			}
			return until
		},
		OnRunContext: func(ctx context.Context) { runCtx = ctx },
	}
	start := time.Now()
	code, _, ev, _, _ := runWD(t, "gpu-silent", noProgressDevice{gpu.NewFake()}, cfg)
	if code != ExitCodeHeartbeatStall {
		t.Fatalf("code=%d", code)
	}
	if el := time.Since(start); el < 1500*time.Millisecond {
		t.Errorf("killed after %v although external progress lasted 1.2s (+0.4s limit)", el)
	}
	if len(find(ev, "guest_stalled")) != 1 {
		t.Errorf("events: %v", types(ev))
	}
	if runCtx == nil || runCtx.Err() == nil {
		t.Error("OnRunContext was not given the run context (or it is still live after Run)")
	}
}
