package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
	"github.com/tetratelabs/wazero/sys"

	"gpurun/internal/abi"
	"gpurun/internal/ctl"
	"gpurun/internal/events"
	"gpurun/internal/gpu"
	"gpurun/internal/pkg"
)

const (
	// DefaultHeartbeat is the host heartbeat interval when recording is on.
	DefaultHeartbeat = time.Minute
	// DefaultStallGrace is how long a stalled guest gets to stop after cancellation before
	// the whole process is exited (a guest blocked inside a GPU call cannot be cancelled).
	DefaultStallGrace = 10 * time.Second
	// ExitCodeHeartbeatStall is the exit code when the guest missed its heartbeat deadline.
	ExitCodeHeartbeatStall = 125
)

// RegisterGPU registers the "gpu" host module on r for dev. If dev is nil
// nothing is registered (guests importing "gpu" will fail to instantiate).
// The returned Host reports the GPU error that terminated the guest and live stats.
type RegisterGPU func(ctx context.Context, r wazero.Runtime, dev gpu.Device, opts ...abi.Option) (*abi.Host, error)

// DefaultRegister registers the fail-fast "gpu" module: the first failing GPU call
// terminates the guest, and the returned Host reports the captured error.
func DefaultRegister(ctx context.Context, r wazero.Runtime, dev gpu.Device, opts ...abi.Option) (*abi.Host, error) {
	return abi.InstantiateFailFast(ctx, r, dev, opts...)
}

// Config controls telemetry and the heartbeat watchdog. The zero value records nothing
// and uses the manifest's heartbeat timeout.
type Config struct {
	Rec       *events.Recorder // nil: no event log
	Heartbeat time.Duration    // host heartbeat interval; 0 = DefaultHeartbeat

	// HeartbeatTimeout overrides limits.heartbeat_timeout_seconds when > 0.
	HeartbeatTimeout time.Duration
	// StallGrace overrides DefaultStallGrace when > 0.
	StallGrace time.Duration
	// ForceExit ends the process when a stalled guest is stuck in a host call. Default os.Exit.
	ForceExit func(code int)
	// LogsPruned is how many old log files rotation removed at startup (recorded in run_start).
	LogsPruned int
	// SleepPrevented is recorded in run_start (the caller holds the power assertion).
	SleepPrevented bool
	// Slots, if set, is recorded in run_start as "slots": what the job holds on its worker
	// (cpu slot ids, gpu adapter index; see DIST.md section 10).
	Slots map[string]any
	// Register overrides how the gpu module is registered (tests). Default DefaultRegister.
	Register RegisterGPU
	// FS, if set, adds guest filesystem mounts (e.g. /in, /out, /job, /node) to the module
	// config, after the package is mounted read-only at /pkg. It must not mount /pkg.
	FS func(wazero.FSConfig) wazero.FSConfig
	// Liveness, if set, reports the last time something outside the guest made progress on its
	// behalf (e.g. bytes of a lazily loaded input arriving). The watchdog counts it like a guest
	// heartbeat or GPU progress, so a read that is slow but moving does not trip it while a stalled
	// one does. It must be cheap and goroutine-safe; the zero time means "never".
	Liveness func() time.Time
	// OnRunContext, if set, is called once with the run's context (it ends on timeout, watchdog
	// stall or cancellation) just before the guest starts. Host calls that can block (lazy input
	// reads) use it to give up when the run is being torn down.
	OnRunContext func(ctx context.Context)
	// OnGuestStart, if set, is called once when the module is compiled and the guest is about to run
	// (so the caller can time the guest without the compilation, which a warm cache makes free).
	OnGuestStart func()
	// OnProgress, if set, is called on the guest's goroutine for every heartbeat(step, total) call
	// (the event log coalesces them, this does not). It must return quickly. Used for the live ETA.
	OnProgress func(step, total int64)
	// NoOutputCapture stops the guest's stdout/stderr from being recorded in the event log
	// (it is still passed through to the terminal). Capture is on whenever Rec is set.
	NoOutputCapture bool
	// Control, if set, is the run's control plane (DIST.md section 14): pause/resume, the flags the guest polls
	// with control_poll and the checkpoint hook. While the guest is blocked in a pause the
	// timeout and watchdog clocks do not advance and the guest's monotonic clock stands still.
	// A checkpoint-capable package (manifest checkpoint.supported) on a run without a GPU
	// still gets the gpu module (with no device) so it can use these imports.
	Control *ctl.Control
	// CompilationCache, if set, persists wazero's compiled native code so repeat runs of the
	// same wasm skip the (hundreds of ms) compile. Nil compiles every run. The caller owns it.
	CompilationCache wazero.CompilationCache
}

// OpenCompilationCache opens an on-disk wazero compilation cache in dir ("" or "off" returns
// nil, meaning no caching). Failure is non-fatal: it returns nil and the error for a warning.
func OpenCompilationCache(dir string) (wazero.CompilationCache, error) {
	if dir == "" || dir == "off" {
		return nil, nil
	}
	c, err := wazero.NewCompilationCacheWithDir(dir)
	if err != nil {
		return nil, fmt.Errorf("wasm compilation cache %s: %w", dir, err)
	}
	return c, nil
}

// RunPackage runs p to completion with default settings (no telemetry, no extra mounts). dev may be nil (no gpu module). It does NOT
// close dev; the caller owns it. exitCode is the guest's exit code (124 on
// timeout, 125 on a missed heartbeat); err is non-nil for host-side failures.
func RunPackage(ctx context.Context, p *pkg.Package, dev gpu.Device, stdout, stderr io.Writer, extraArgs []string) (int, error) {
	return Run(ctx, p, dev, Config{}, stdout, stderr, extraArgs)
}

// Run runs p to completion under cfg. dev may be nil (no gpu module). It does NOT close dev;
// the caller owns it. The result is the guest's exit code (124 on timeout, 125 on a missed
// liveness deadline, 70 on a GPU error); err is non-nil for host-side failures.
func Run(ctx context.Context, p *pkg.Package, dev gpu.Device, cfg Config, stdout, stderr io.Writer, extraArgs []string) (code int, err error) {
	reg := cfg.Register
	if reg == nil {
		reg = DefaultRegister
	}
	lim := p.Manifest.Limits
	timeout := time.Duration(lim.TimeoutSeconds) * time.Second
	start := time.Now()
	rec := cfg.Rec

	hbTimeout := time.Duration(lim.HeartbeatTimeoutSeconds) * time.Second
	if cfg.HeartbeatTimeout > 0 {
		hbTimeout = cfg.HeartbeatTimeout
	}
	grace := cfg.StallGrace
	if grace <= 0 {
		grace = DefaultStallGrace
	}
	forceExit := cfg.ForceExit
	if forceExit == nil {
		forceExit = os.Exit
	}
	hb := cfg.Heartbeat
	if hb <= 0 {
		hb = DefaultHeartbeat
	}
	// The guest can only heartbeat through the gpu module, so no module means no watchdog.
	watchdog := dev != nil && reg != nil && hbTimeout > 0
	// A checkpointable CPU-only guest still needs the gpu module for control_poll/checkpoint_commit.
	regDev := dev
	if regDev == nil && cfg.Control != nil && p.Manifest.Checkpoint.Supported {
		regDev = gpu.NoDevice()
	}
	ctrl := cfg.Control

	args := append([]string{p.Manifest.Name}, p.Manifest.Args...)
	args = append(args, extraArgs...)
	sum := sha256.Sum256(p.Wasm)
	startEvent := map[string]any{
		"sleep_prevented": cfg.SleepPrevented,
		"logs_pruned":     cfg.LogsPruned,
		"package":         p.Manifest.Name,
		"version":         p.Manifest.Version,
		"wasm_bytes":      len(p.Wasm),
		"wasm_sha256":     hex.EncodeToString(sum[:]),
		"args":            args[1:],
		"limits":          map[string]any{"max_memory_pages": lim.MaxMemoryPages, "timeout_seconds": lim.TimeoutSeconds},
		"heartbeat_ms":    hb.Milliseconds(),
		"pid":             os.Getpid(),
		"go":              runtime.Version(),
		"gpu_attached":    dev != nil,
	}
	if p.Manifest.Checkpoint.Supported {
		startEvent["checkpoint_supported"] = true
	}
	if watchdog {
		startEvent["guest_heartbeat_timeout_ms"] = hbTimeout.Milliseconds()
	}
	if cfg.Slots != nil {
		startEvent["slots"] = cfg.Slots
	}
	rec.Emit("run_start", startEvent)

	// Guest stdout/stderr -> guest_output events (and unchanged passthrough). Host messages
	// (the forced-exit notice) must bypass the capture, so keep the real stderr.
	hostStderr := stderr
	var oc *outputCapture
	if rec != nil && !cfg.NoOutputCapture {
		oc = newOutputCapture(rec, stdout, stderr)
		stdout, stderr = oc.stdout, oc.stderr
	}

	var host atomic.Pointer[abi.Host]
	reason := "ok"
	var fatal *abi.FatalError

	// run_end is written exactly once: normally by the deferred call below, or by the
	// watchdog if it has to force the process to exit while the main goroutine is stuck.
	var endOnce sync.Once
	writeEnd := func(code int, reason string, err error, fatal *abi.FatalError, forced bool) {
		endOnce.Do(func() {
			oc.Flush() // record an unterminated last line (e.g. a panic message)
			f := map[string]any{
				"exit_code":  code,
				"reason":     reason,
				"elapsed_ms": float64(time.Since(start).Microseconds()) / 1e3,
			}
			if err != nil {
				f["error"] = err.Error()
			}
			if forced {
				f["forced_exit"] = true
			}
			if fatal != nil {
				f["gpu_error"] = map[string]any{"op": fatal.Op, "errno": int(fatal.Errno), "msg": fatal.Msg}
			}
			if h := host.Load(); h != nil {
				f["stats"] = h.Stats()
			}
			if d := rec.Dropped(); d > 0 {
				f["dropped_events"] = d
			}
			if d := oc.Dropped(); d > 0 {
				f["output_dropped_bytes"] = d
			}
			rec.Emit("run_end", f)
			rec.Flush()
		})
	}
	// Always record how the run ended, even on early host failures.
	defer func() { writeEnd(code, reason, err, fatal, false) }()

	// timeout_seconds 0 = no overall wall-clock limit (the default: jobs may run for hours;
	// the liveness watchdog is the guard against a stuck guest).
	// The cap is enforced by timeoutLoop rather than context.WithTimeout so that time the guest
	// spends paused does not count.
	var cancel context.CancelFunc
	ctx, cancel = context.WithCancel(ctx)
	defer cancel()
	var timedOut atomic.Bool
	if timeout > 0 {
		stopT, doneT := make(chan struct{}), make(chan struct{})
		defer func() { close(stopT); <-doneT }()
		go func() {
			defer close(doneT)
			timeoutLoop(ctx, ctrl, start, timeout, stopT, func() { timedOut.Store(true); cancel() })
		}()
	}
	if ctrl != nil && rec != nil {
		ctrl.Subscribe(func(e ctl.Event) { emitControlEvent(rec, e) })
	}
	if cfg.OnRunContext != nil {
		cfg.OnRunContext(ctx)
	}

	// guestStart is when the heartbeat clock starts (after compilation); nil = not started.
	// A time.Time keeps its monotonic reading, so wall-clock jumps cannot fake a stall.
	var guestStart atomic.Pointer[time.Time]
	// Liveness is the most recent of: guest start, a heartbeat call from the guest (CPU or GPU
	// phase alike), and GPU progress (a submitted chunk completing). GPU progress counts because a
	// guest blocked in one long wait on a big backlog cannot heartbeat, yet is clearly alive; a
	// hung GPU completes nothing, so it still runs out the clock.
	lastLiveness := func() (ref time.Time, ok bool) {
		gs, h := guestStart.Load(), host.Load()
		if !watchdog || gs == nil || h == nil {
			return time.Time{}, false
		}
		ref = *gs
		if lb := h.LastHeartbeat(); lb.After(ref) {
			ref = lb
		}
		if lp := dev.LastProgress(); lp.After(ref) {
			ref = lp
		}
		if cfg.Liveness != nil {
			if lp := cfg.Liveness(); lp.After(ref) {
				ref = lp
			}
		}
		return ref, true
	}
	// stallRemaining is the time left before the guest misses its liveness deadline.
	stallRemaining := func(now time.Time) (time.Duration, bool) {
		ref, ok := lastLiveness()
		if !ok {
			return 0, false
		}
		age := now.Sub(ref)
		if ctrl != nil {
			age -= ctrl.PausedSince(ref) // the clock stands still while the guest is paused
		}
		return hbTimeout - age, true
	}
	// gpuProgressAgeMs is how long ago the GPU last completed work (nil if it never has).
	gpuProgressAgeMs := func(now time.Time) any {
		if dev == nil {
			return nil
		}
		if lp := dev.LastProgress(); !lp.IsZero() {
			return float64(now.Sub(lp).Microseconds()) / 1e3
		}
		return nil
	}

	// Host heartbeat: proves the host is alive and shows where the guest is, in particular
	// "in_call": a guest blocked in sync/buffer_read for a long time points at a slow or hung GPU.
	if rec != nil {
		stop, done := make(chan struct{}), make(chan struct{})
		defer func() { close(stop); <-done }()
		go func() {
			defer close(done)
			t := time.NewTicker(hb)
			defer t.Stop()
			for {
				select {
				case <-stop:
					return
				case <-t.C:
					var ms runtime.MemStats
					runtime.ReadMemStats(&ms)
					elapsed := time.Since(start)
					f := map[string]any{
						"elapsed_ms":   float64(elapsed.Microseconds()) / 1e3,
						"host_heap_mb": float64(ms.HeapAlloc) / (1 << 20),
					}
					if ctrl != nil {
						if pt := ctrl.PausedTotal(); pt > 0 {
							f["paused_ms"] = pt.Milliseconds()
							elapsed -= pt
						}
						if st := ctrl.State(); st != ctl.Running {
							f["pause_state"] = st.String()
						}
					}
					if timeout > 0 {
						f["timeout_remaining_ms"] = (timeout - elapsed).Milliseconds()
					}
					if rem, ok := stallRemaining(time.Now()); ok {
						f["heartbeat_deadline_ms"] = rem.Milliseconds()
					}
					if age := gpuProgressAgeMs(time.Now()); age != nil {
						f["gpu_progress_age_ms"] = age
					}
					if h := host.Load(); h != nil {
						f["gpu"] = h.Stats()
					}
					rec.Emit("host_heartbeat", f)
					rec.Flush()
				}
			}
		}()
	}

	rcfg := wazero.NewRuntimeConfigCompiler().
		WithMemoryLimitPages(uint32(lim.MaxMemoryPages)).
		WithCloseOnContextDone(true)
	if cfg.CompilationCache != nil {
		rcfg = rcfg.WithCompilationCache(cfg.CompilationCache)
	}
	rt := wazero.NewRuntimeWithConfig(ctx, rcfg)
	defer rt.Close(context.Background())

	if _, err := wasi_snapshot_preview1.Instantiate(ctx, rt); err != nil {
		reason = "host_error"
		return 1, fmt.Errorf("instantiating WASI: %w", err)
	}
	if regDev != nil && reg != nil {
		var opts []abi.Option
		if rec != nil || cfg.OnProgress != nil {
			opts = append(opts, abi.WithObserver(&guestObserver{rec: rec, onProgress: cfg.OnProgress}))
		}
		if ctrl != nil {
			opts = append(opts, abi.WithControl(ctrl))
		}
		h, err := reg(ctx, rt, regDev, opts...)
		if err != nil {
			reason = "host_error"
			return 1, fmt.Errorf("registering gpu module: %w", err)
		}
		host.Store(h)
	}

	compiled, err := rt.CompileModule(ctx, p.Wasm)
	if err != nil {
		reason = "host_error"
		return 1, fmt.Errorf("compiling %s: %w", p.Manifest.Entry, err)
	}
	rec.Emit("guest_start", map[string]any{"compile_ms": float64(time.Since(start).Microseconds()) / 1e3})
	if cfg.OnGuestStart != nil {
		cfg.OnGuestStart()
	}

	if ctrl != nil {
		// A paused guest blocks at its next write, too.
		stdout, stderr = gatedWriter{ctx, ctrl, stdout}, gatedWriter{ctx, ctrl, stderr}
	}
	cfgMod := wazero.NewModuleConfig().
		WithName(p.Manifest.Name).
		WithStdin(strings.NewReader("")).
		WithStdout(stdout).
		WithStderr(stderr).
		WithArgs(args...).
		WithFSConfig(guestFS(p, cfg))
	if ctrl != nil {
		cfgMod = withPauseClocks(cfgMod, ctx, ctrl)
	} else {
		cfgMod = cfgMod.WithSysNanotime().WithSysWalltime()
	}

	// Heartbeat watchdog. Stage 1: cancel the run context; wazero closes a guest that is
	// executing wasm at its next safe point. Stage 2: a guest blocked inside a host call
	// (e.g. waiting on a hung GPU) cannot be cancelled, so after `grace` we record the end
	// of the run and exit the process; the OS then tears down the process's GPU contexts.
	var stalled atomic.Bool
	if watchdog {
		gs := time.Now()
		guestStart.Store(&gs)
		stop, done := make(chan struct{}), make(chan struct{})
		defer func() { close(stop); <-done }()
		go func() {
			defer close(done)
			tick := hbTimeout / 4
			if tick > time.Second {
				tick = time.Second
			}
			if tick < 5*time.Millisecond {
				tick = 5 * time.Millisecond
			}
			t := time.NewTicker(tick)
			defer t.Stop()
			for {
				select {
				case <-stop:
					return
				case <-t.C:
				}
				rem, ok := stallRemaining(time.Now())
				if !ok || rem > 0 {
					continue
				}
				h := host.Load()
				st := h.Stats()
				since := hbTimeout - rem
				msg := fmt.Sprintf("no guest heartbeat or GPU progress for %s (limit %s)", since.Round(time.Millisecond), hbTimeout)
				stalled.Store(true)
				rec.Emit("guest_stalled", map[string]any{
					"since_last_liveness_ms": since.Milliseconds(),
					"limit_ms":               hbTimeout.Milliseconds(),
					"in_call":                st.InCall,
					"in_call_ms":             st.InCallMs,
					"gpu_progress_age_ms":    gpuProgressAgeMs(time.Now()),
					"stats":                  st,
				})
				rec.Flush()
				cancel()
				select {
				case <-stop: // the guest stopped
					return
				case <-time.After(grace):
				}
				blocked := "wasm code"
				if st := h.Stats(); st.InCall != "" {
					blocked = fmt.Sprintf("gpu call %q for %.0f ms", st.InCall, st.InCallMs)
				}
				ferr := fmt.Errorf("%s; guest did not stop within %s (blocked in %s): forcing exit", msg, grace, blocked)
				writeEnd(ExitCodeHeartbeatStall, "heartbeat_timeout", ferr, nil, true)
				path := ""
				if rec != nil {
					path = rec.Path()
					rec.Close()
				}
				fmt.Fprintf(hostStderr, "gpurun: %v\n", ferr)
				if path != "" {
					fmt.Fprintf(hostStderr, "gpurun: event log: %s\n", path)
				}
				forceExit(ExitCodeHeartbeatStall)
				return
			}
		}()
	}

	mod, err := rt.InstantiateModule(ctx, compiled, cfgMod)
	if mod != nil {
		defer mod.Close(context.Background())
	}
	// A captured GPU error takes precedence over whatever the guest was doing when it
	// was stopped: the guest never saw the error and did not run any further.
	if h := host.Load(); h != nil {
		if fatal = h.Fatal(); fatal != nil {
			reason = "gpu_error"
			return abi.ExitCodeGPUError, fmt.Errorf("guest stopped: %w", fatal)
		}
	}
	if err == nil {
		return 0, nil
	}
	if stalled.Load() {
		reason = "heartbeat_timeout"
		return ExitCodeHeartbeatStall, fmt.Errorf("guest terminated: no heartbeat or GPU progress within %s", hbTimeout)
	}
	var ee *sys.ExitError
	if errors.As(err, &ee) {
		switch {
		case timedOut.Load() || ee.ExitCode() == sys.ExitCodeDeadlineExceeded || errors.Is(ctx.Err(), context.DeadlineExceeded):
			reason = "timeout"
			return 124, fmt.Errorf("timed out after %s", timeout)
		case ee.ExitCode() == sys.ExitCodeContextCanceled:
			reason = "interrupted"
			return 130, errors.New("interrupted")
		}
		reason = "guest_exit"
		if ee.ExitCode() == ctl.ExitStopped && ctrl != nil && ctrl.Flags()&ctl.FlagStopRequested != 0 {
			reason = "stopped" // the guest honored STOP_REQUESTED: exit 75 = stopped for migration/eviction
		}
		return int(ee.ExitCode()), nil
	}
	if timedOut.Load() || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		reason = "timeout"
		return 124, fmt.Errorf("timed out after %s", timeout)
	}
	reason = "guest_trap"
	return 1, fmt.Errorf("guest failed: %w", err)
}

// guestFS builds the guest's filesystem: the package read-only at /pkg, then cfg.FS mounts.
func guestFS(p *pkg.Package, cfg Config) wazero.FSConfig {
	fc := wazero.NewFSConfig().WithFSMount(p.FS, "/pkg")
	if cfg.FS != nil {
		fc = cfg.FS(fc)
	}
	return fc
}
