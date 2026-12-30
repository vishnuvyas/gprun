package abi

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
	"github.com/tetratelabs/wazero/sys"

	"gpurun/internal/blobs"
	"gpurun/internal/ckpt"
	"gpurun/internal/ctl"
	"gpurun/internal/gpu"
)

// pausableCache shares the compiled guest between tests (compiling it under -race takes many seconds).
var pausableCache = wazero.NewCompilationCache()

var (
	pausableOnce sync.Once
	pausableWasm []byte
	pausableErr  error
)

func buildPausable(t *testing.T) []byte {
	t.Helper()
	pausableOnce.Do(func() {
		dir, err := os.MkdirTemp("", "pausable")
		if err != nil {
			pausableErr = err
			return
		}
		out := filepath.Join(dir, "g.wasm")
		cmd := exec.Command("go", "build", "-o", out, "./testdata/pausable")
		cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm")
		if b, err := cmd.CombinedOutput(); err != nil {
			pausableErr = errors.New(string(b))
			return
		}
		pausableWasm, pausableErr = os.ReadFile(out)
	})
	if pausableErr != nil {
		t.Skipf("cannot build wasip1 guest: %v", pausableErr)
	}
	return pausableWasm
}

// lockedBuf is a bytes.Buffer that can be read while the guest writes.
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuf) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }
func (l *lockedBuf) ticks() int     { return strings.Count(l.String(), "tick ") }

// startPausable runs the guest in the background against a fake device with c attached.
func startPausable(t *testing.T, ctx context.Context, c *ctl.Control, ckptDir string, args ...string) (out *lockedBuf, done chan error) {
	t.Helper()
	wasm := buildPausable(t)
	ctx, cancel := context.WithCancel(ctx)
	rt := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfigCompiler().WithCloseOnContextDone(true).WithCompilationCache(pausableCache))
	finished := make(chan struct{})
	// The guest goroutine must be over before the runtime goes away, whatever the test did.
	t.Cleanup(func() { cancel(); <-finished; rt.Close(context.Background()) })
	wasi_snapshot_preview1.MustInstantiate(ctx, rt)
	var opts []Option
	if c != nil {
		opts = append(opts, WithControl(c))
	}
	if _, err := InstantiateFailFast(ctx, rt, gpu.NewFake(), opts...); err != nil {
		t.Fatal(err)
	}
	out = &lockedBuf{}
	cfg := wazero.NewModuleConfig().WithStdout(out).WithStderr(out).WithName("g").WithArgs(append([]string{"g"}, args...)...)
	if ckptDir != "" {
		cfg = cfg.WithFSConfig(wazero.NewFSConfig().WithDirMount(ckptDir, "/ckpt"))
	}
	done = make(chan error, 1)
	go func() {
		defer close(finished)
		_, err := rt.InstantiateWithConfig(ctx, wasm, cfg)
		done <- err
	}()
	return out, done
}

func waitFor(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestControlPollFlagsAndStop(t *testing.T) {
	c := ctl.New()
	out, done := startPausable(t, context.Background(), c, "", "poll")
	waitFor(t, "initial flags", func() bool { return strings.Contains(out.String(), "flags 0") })
	c.RequestCheckpoint()
	waitFor(t, "checkpoint flag", func() bool { return strings.Contains(out.String(), "flags 2") })
	c.RequestStop()
	err := <-done
	var ee *sys.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != ctl.ExitStopped {
		t.Fatalf("want exit 75, got %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "flags 6") {
		t.Errorf("stop flag not seen: %q", out.String())
	}
}

func TestPauseBlocksHostCallsAndResumeContinues(t *testing.T) {
	c := ctl.New()
	out, done := startPausable(t, context.Background(), c, "", "count", "300")
	waitFor(t, "first ticks", func() bool { return out.ticks() >= 3 })
	c.Pause()
	if !c.WaitState(context.Background(), ctl.Paused, 5*time.Second) {
		t.Fatal("guest never reached a pause point")
	}
	n := out.ticks()
	time.Sleep(250 * time.Millisecond)
	if got := out.ticks(); got != n {
		t.Fatalf("guest made progress while paused: %d -> %d ticks", n, got)
	}
	c.Resume()
	waitFor(t, "progress after resume", func() bool { return out.ticks() > n+3 })
	c.RequestStop() // irrelevant to this guest; just must not matter
	if err := <-done; err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out.String(), "done") {
		t.Errorf("guest did not finish: %q", out.String()[max(0, len(out.String())-80):])
	}
	if c.PausedTotal() < 200*time.Millisecond {
		t.Errorf("paused total %v", c.PausedTotal())
	}
}

func TestCancelWhilePausedEndsTheGuest(t *testing.T) {
	c := ctl.New()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out, done := startPausable(t, ctx, c, "", "count", "1000")
	waitFor(t, "ticks", func() bool { return out.ticks() >= 2 })
	c.Pause()
	if !c.WaitState(ctx, ctl.Paused, 5*time.Second) {
		t.Fatal("never paused")
	}
	start := time.Now()
	cancel()
	select {
	case err := <-done:
		var ee *sys.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != sys.ExitCodeContextCanceled {
			t.Fatalf("want a context-cancelled exit, got %v", err)
		}
		if time.Since(start) > 3*time.Second {
			t.Errorf("cancel took %v", time.Since(start))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a paused guest ignored cancellation")
	}
}

func TestCPUGuestCannotBePausedPromptly(t *testing.T) {
	c := ctl.New()
	ctx, cancel := context.WithCancel(context.Background())
	out, done := startPausable(t, ctx, c, "", "spin")
	waitFor(t, "guest start", func() bool { return strings.Contains(out.String(), "spinning") })
	c.Pause()
	if c.WaitState(ctx, ctl.Paused, 300*time.Millisecond) {
		t.Fatal("a guest that never calls the host cannot reach a pause point")
	}
	if c.State() != ctl.Pausing {
		t.Errorf("state %v, want Pausing (honest: requested, not effective)", c.State())
	}
	cancel()
	<-done
}

func TestCheckpointCommitErrnosAndLimits(t *testing.T) {
	root := t.TempDir()
	st, _ := blobs.Open(filepath.Join(root, "blobs"))
	ckdir := filepath.Join(root, "ckpt")
	os.MkdirAll(ckdir, 0o755)
	cm := &ckpt.Committer{Dir: ckdir, Store: st, ManifestDir: filepath.Join(root, "m"), JobID: "j", Attempt: 1, MaxBytes: 4000}
	c := ctl.New()
	c.SetCommitter(cm.Commit)
	out, done := startPausable(t, context.Background(), c, ckdir, "errs")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"badmeta 3 ", "ok 0", "nometa 0", "toolarge 7 "} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if !strings.Contains(got, "exceeds the size limit") {
		t.Errorf("last_error should explain the limit:\n%s", got)
	}
	ms, _ := ckpt.List(filepath.Join(root, "m"))
	if len(ms) != 2 || ms[0].Step != 2 || ms[1].Step != 3 || string(ms[0].Meta) != `{"x":1}` {
		t.Errorf("only the two successful commits may exist: %+v", ms)
	}
}

func TestCheckpointDisabledWithoutControl(t *testing.T) {
	root := t.TempDir()
	out, done := startPausable(t, context.Background(), nil, root, "errs")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "ok 6") || !strings.Contains(out.String(), "not enabled") {
		t.Errorf("want errno 6 with an explanation:\n%s", out.String())
	}
}
