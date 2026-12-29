package abi

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
	"github.com/tetratelabs/wazero/sys"

	"gpurun/internal/gpu"
)

func buildFailFastGuest(t *testing.T) []byte {
	t.Helper()
	out := filepath.Join(t.TempDir(), "failfast.wasm")
	cmd := exec.Command("go", "build", "-o", out, "./testdata/failfast")
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building guest: %v\n%s", err, b)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// runFailFast runs the guest in fail-fast mode with the given case.
func runFailFast(t *testing.T, wasm []byte, kind string) (stdout string, fatal *FatalError, runErr error) {
	t.Helper()
	ctx := context.Background()
	r := wazero.NewRuntime(ctx)
	defer r.Close(ctx)
	wasi_snapshot_preview1.MustInstantiate(ctx, r)
	host, err := InstantiateFailFast(ctx, r, gpu.NewFake())
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	cfg := wazero.NewModuleConfig().WithStdout(&out).WithStderr(&out).
		WithArgs("guest", kind).WithName("guest")
	_, runErr = r.InstantiateWithConfig(ctx, wasm, cfg)
	return out.String(), host.Fatal(), runErr
}

func TestFailFastStopsGuest(t *testing.T) {
	wasm := buildFailFastGuest(t)
	cases := []struct {
		kind string
		op   string
		errn gpu.Errno
	}{
		{"badhandle", "buffer_write", gpu.ErrInvalid},
		{"badptr", "buffer_write", gpu.ErrRange},
		{"range", "buffer_read", gpu.ErrRange},
		{"emptyshader", "shader_create", gpu.ErrValidation},
		{"badpipeline", "pipeline_create", gpu.ErrInvalid},
		{"badbuffer", "buffer_create", 0}, // errno class is the fake's choice; checked below
		{"dispatch", "dispatch", gpu.ErrInvalid},
	}
	for _, c := range cases {
		t.Run(c.kind, func(t *testing.T) {
			stdout, fatal, runErr := runFailFast(t, wasm, c.kind)
			if stdout != "before\n" {
				t.Fatalf("guest continued past the failing call; stdout=%q", stdout)
			}
			if fatal == nil {
				t.Fatal("no FatalError captured")
			}
			if fatal.Op != c.op {
				t.Errorf("Op = %q, want %q", fatal.Op, c.op)
			}
			if c.errn != 0 && fatal.Errno != c.errn {
				t.Errorf("Errno = %d, want %d", fatal.Errno, c.errn)
			}
			if fatal.Errno == gpu.OK {
				t.Errorf("Errno must be non-zero")
			}
			if fatal.Msg == "" {
				t.Errorf("empty message in %v", fatal)
			}
			var ee *sys.ExitError
			if !errors.As(runErr, &ee) || ee.ExitCode() != ExitCodeGPUError {
				t.Errorf("run error = %v, want exit code %d", runErr, ExitCodeGPUError)
			}
		})
	}
}

func TestFailFastLeavesSuccessAlone(t *testing.T) {
	wasm := buildFailFastGuest(t)
	stdout, fatal, runErr := runFailFast(t, wasm, "ok")
	if runErr != nil || fatal != nil {
		t.Fatalf("unexpected failure: err=%v fatal=%v", runErr, fatal)
	}
	if stdout != "before\nafter\n" {
		t.Fatalf("stdout = %q", stdout)
	}
}
