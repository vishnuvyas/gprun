package abi

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"

	"gpurun/internal/gpu"
)

func buildGuest(t *testing.T) []byte {
	t.Helper()
	out := filepath.Join(t.TempDir(), "guest.wasm")
	cmd := exec.Command("go", "build", "-o", out, "./testdata/guest")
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

func runGuest(t *testing.T, dev gpu.Device) map[string]string {
	t.Helper()
	wasm := buildGuest(t)
	ctx := context.Background()
	r := wazero.NewRuntime(ctx)
	defer r.Close(ctx)
	wasi_snapshot_preview1.MustInstantiate(ctx, r)
	if err := Instantiate(ctx, r, dev); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	cfg := wazero.NewModuleConfig().WithStdout(&stdout).WithStderr(&stderr).WithName("guest")
	if _, err := r.InstantiateWithConfig(ctx, wasm, cfg); err != nil {
		t.Fatalf("run: %v\nstderr: %s", err, stderr.String())
	}
	res := map[string]string{}
	for _, l := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		k, v, _ := strings.Cut(l, " ")
		res[k] = v
	}
	return res
}

func TestGuestAgainstFake(t *testing.T) {
	dev := gpu.NewFake()
	res := runGuest(t, dev)
	want := map[string]string{
		"buf_nonzero":       "true",
		"write":             "0",
		"read":              "0 456789ab",
		"read_range":        "2",
		"write_badhandle":   "1",
		"write_badptr":      "2",
		"read_badptr":       "2",
		"write_hugelen":     "2",
		"read_hugelen":      "2",
		"write_offoverflow": "2",
		"shader_nonzero":    "true",
		"shader_empty":      "0",
		"shader_badptr":     "0",
		"pipe_nonzero":      "true",
		"pipe_badshader":    "0",
		"pipe_badptr":       "0",
		"dispatch":          "0",
		"dispatch_badpipe":  "1",
		"dispatch_badbuf":   "1",
		"dispatch_badptr":   "2",
		"dispatch_64":       "0",
		"dispatch_65":       "2",
		"dispatch_hugen":    "2",
		"sync":              "0",
		"lasterr_trunc":     "4",
		"lasterr_badptr":    "0",
		"destroy":           "0",
		"destroy_again":     "1",
		"create_zero":       "0",
	}
	for k, v := range want {
		if res[k] != v {
			t.Errorf("%s = %q, want %q", k, res[k], v)
		}
	}
	// error messages
	for k, sub := range map[string]string{
		"read_range_msg":   "exceeds",
		"badhandle_msg":    "invalid buffer handle",
		"badptr_msg":       "out of range",
		"shader_empty_msg": "empty",
		"dispatch_65_msg":  "too many binds",
	} {
		if !strings.Contains(res[k], sub) {
			t.Errorf("%s = %q, want substring %q", k, res[k], sub)
		}
	}
	d := dev.Dispatches()
	if len(d) != 2 {
		t.Fatalf("dispatches = %d, want 2 (one 2-bind, one 64-bind)", len(d))
	}
	if d[0].X != 4 || d[0].Y != 5 || d[0].Z != 6 || len(d[0].Binds) != 2 ||
		d[0].Binds[1].Slot != 3 || d[0].Binds[1].Buffer != 1 || d[0].Binds[0].Slot != 0 {
		t.Errorf("unexpected dispatch record: %+v", d[0])
	}
	if len(d[1].Binds) != 64 {
		t.Errorf("second dispatch binds = %d", len(d[1].Binds))
	}
	if dev.Pending() != 0 {
		t.Errorf("pending = %d after sync", dev.Pending())
	}
}

func TestFakeOrdering(t *testing.T) {
	f := gpu.NewFake()
	b, _ := f.BufferCreate(8, 0)
	sh, _ := f.ShaderCreate("x")
	pl, _ := f.PipelineCreate(sh, "main")
	if e := f.Dispatch(pl, []gpu.Binding{{Slot: 0, Buffer: b}}, 1, 1, 1); e != gpu.OK {
		t.Fatal(e)
	}
	if f.Pending() != 1 {
		t.Fatal("dispatch should stay pending")
	}
	if e := f.BufferRead(b, 0, make([]byte, 4)); e != gpu.OK || f.Pending() != 0 {
		t.Fatalf("read should flush: e=%d pending=%d", e, f.Pending())
	}
}
