package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gpurun/internal/ckpt"
	"gpurun/internal/gpu"
	"gpurun/internal/pkg"
)

var (
	ckptDemoOnce sync.Once
	ckptDemoTar  string
	ckptDemoErr  string
)

// ckptDemoPackage builds guest/examples/ckptdemo (once per test binary) into a package tar.
func ckptDemoPackage(t testing.TB) string {
	t.Helper()
	ckptDemoOnce.Do(func() {
		work, err := os.MkdirTemp("", "ckptdemo-*")
		if err != nil {
			ckptDemoErr = err.Error()
			return
		}
		pk := filepath.Join(work, "pkg")
		os.MkdirAll(pk, 0o755)
		for _, f := range []string{"manifest.json"} {
			b, _ := os.ReadFile(filepath.Join("../../guest/examples/ckptdemo", f))
			os.WriteFile(filepath.Join(pk, f), b, 0o644)
		}
		os.MkdirAll(filepath.Join(pk, "shaders"), 0o755)
		sh, _ := os.ReadFile("../../guest/examples/ckptdemo/shaders/step.wgsl")
		os.WriteFile(filepath.Join(pk, "shaders", "step.wgsl"), sh, 0o644)
		cache := os.Getenv("GOCACHE")
		if cache == "" {
			cache = filepath.Join(os.TempDir(), "gocache")
		}
		cmd := exec.Command("go", "build", "-o", filepath.Join(pk, "main.wasm"), "./guest/examples/ckptdemo")
		cmd.Dir = "../.."
		cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "CGO_ENABLED=0", "GOCACHE="+cache)
		if out, err := cmd.CombinedOutput(); err != nil {
			ckptDemoErr = "cannot build the ckptdemo guest: " + err.Error() + "\n" + string(out)
			return
		}
		ckptDemoTar = filepath.Join(work, "ckptdemo.tar")
		if err := pkg.Pack(pk, ckptDemoTar); err != nil {
			ckptDemoErr = err.Error()
		}
	})
	if ckptDemoErr != "" {
		t.Skip(ckptDemoErr)
	}
	return ckptDemoTar
}

// localRun runs `gpurun run` in-process against a fake device.
func localRun(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	old := newDevice
	newDevice = func() (gpu.Device, error) { return gpu.NewFake(), nil }
	defer func() { newDevice = old }()
	var so, se bytes.Buffer
	code = realMain(append([]string{"run", "--no-log", "--wasm-cache", "off"}, args...), &so, &se)
	return code, so.String(), se.String()
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The headline property: a run that is crashed and resumed produces BIT-IDENTICAL output to one that
// ran straight through.
func TestLocalCrashAndResumeIsBitIdentical(t *testing.T) {
	tar := ckptDemoPackage(t)
	d := t.TempDir()
	args := []string{"-steps", "90", "-every", "20", "-n", "2048"}

	code, so, se := localRun(t, append([]string{"--ckpt-dir", filepath.Join(d, "ck-base"), "--out", filepath.Join(d, "out-base"), tar, "--"}, args...)...)
	if code != 0 || !strings.Contains(so, "starting from step 0") || !strings.Contains(so, "done, digest") {
		t.Fatalf("baseline: %d\n%s\n%s", code, so, se)
	}
	want := readFile(t, filepath.Join(d, "out-base", "digest.txt"))

	// crash at step 70 (checkpoints exist at 20, 40, 60; none is taken at the crash)
	ck := filepath.Join(d, "ck")
	code, so, se = localRun(t, "--ckpt-dir", ck, "--out", filepath.Join(d, "out-crash"), tar, "--", "-steps", "90", "-every", "20", "-n", "2048", "-crash-at", "70")
	if code != 9 || !strings.Contains(so, "crashing") {
		t.Fatalf("crash run: %d\n%s\n%s", code, so, se)
	}
	if _, err := os.Stat(filepath.Join(d, "out-crash", "digest.txt")); err == nil {
		t.Fatal("the crashed run must not have produced the final output")
	}
	ms, _ := ckpt.List(filepath.Join(ck, "manifests"))
	if len(ms) != 2 || ms[1].Step != 60 || ms[0].Step != 40 {
		t.Fatalf("expected the newest 2 of 3 checkpoints (40, 60) to be kept, got %+v", ms)
	}
	if !strings.Contains(se, "checkpoint 3 committed (step 60") {
		t.Errorf("stderr should report commits: %q", se)
	}

	// resume: continues from step 60, not from scratch
	code, so, se = localRun(t, "--ckpt-dir", ck, "--resume", "--out", filepath.Join(d, "out-resume"), tar, "--", "-steps", "90", "-every", "20", "-n", "2048", "-crash-at", "70")
	if code != 0 {
		t.Fatalf("resume: %d\n%s\n%s", code, so, se)
	}
	if !strings.Contains(so, "resumed from checkpoint 3 at step 60") || strings.Contains(so, "step 1\n") || !strings.Contains(so, "step 61\n") {
		t.Errorf("did not resume from step 60:\n%s", so)
	}
	if got := readFile(t, filepath.Join(d, "out-resume", "digest.txt")); got != want {
		t.Fatalf("resumed output differs from the uninterrupted run:\n got %s want %s", got, want)
	}
	if a, b := readFile(t, filepath.Join(d, "out-base", "x.f32")), readFile(t, filepath.Join(d, "out-resume", "x.f32")); a != b {
		t.Fatal("x.f32 differs byte for byte")
	}
	if a, b := readFile(t, filepath.Join(d, "out-base", "result.json")), readFile(t, filepath.Join(d, "out-resume", "result.json")); a != b {
		t.Fatalf("result.json differs:\n%s\n%s", a, b)
	}
}

func TestLocalStopRequestCheckpointsAndExits75(t *testing.T) {
	tar := ckptDemoPackage(t)
	d := t.TempDir()
	ck := filepath.Join(d, "ck")
	ctlf := filepath.Join(d, "control")
	os.WriteFile(ctlf, nil, 0o644)

	// baseline
	if code, so, se := localRun(t, "--ckpt-dir", filepath.Join(d, "ck0"), "--out", filepath.Join(d, "o0"), tar, "--", "-steps", "60", "-every", "0", "-n", "512"); code != 0 {
		t.Fatalf("%d %s %s", code, so, se)
	}
	want := readFile(t, filepath.Join(d, "o0", "digest.txt"))

	go func() {
		time.Sleep(700 * time.Millisecond)
		os.WriteFile(ctlf, []byte("stop\n"), 0o644)
	}()
	code, so, se := localRun(t, "--ckpt-dir", ck, "--control-file", ctlf, "--out", filepath.Join(d, "o1"), tar, "--", "-steps", "60", "-every", "0", "-n", "512", "-delay", "40ms")
	if code != 75 {
		t.Fatalf("exit %d, want 75 (stopped)\n%s\n%s", code, so, se)
	}
	if !strings.Contains(so, "stopping at the host's request") || !strings.Contains(se, "stop requested") {
		t.Errorf("%s\n%s", so, se)
	}
	m, err := ckpt.Latest(filepath.Join(ck, "manifests"), nil)
	if err != nil || m.Step == 0 || m.Step >= 60 {
		t.Fatalf("stop must leave a checkpoint mid-run: %v %+v", err, m)
	}
	code, so, se = localRun(t, "--ckpt-dir", ck, "--resume", "--out", filepath.Join(d, "o2"), tar, "--", "-steps", "60", "-every", "0", "-n", "512")
	if code != 0 {
		t.Fatalf("resume %d\n%s\n%s", code, so, se)
	}
	if got := readFile(t, filepath.Join(d, "o2", "digest.txt")); got != want {
		t.Fatalf("stop+resume differs from the straight run: %s vs %s", got, want)
	}
}

// A checkpoint request from the control file is honored at the guest's next safe point, and pause
// stops progress without losing anything.
func TestLocalControlFilePauseAndCheckpoint(t *testing.T) {
	tar := ckptDemoPackage(t)
	d := t.TempDir()
	ctlf := filepath.Join(d, "control")
	os.WriteFile(ctlf, nil, 0o644)
	ck := filepath.Join(d, "ck")
	go func() {
		time.Sleep(500 * time.Millisecond)
		os.WriteFile(ctlf, []byte("checkpoint\n"), 0o644)
		time.Sleep(600 * time.Millisecond)
		os.WriteFile(ctlf, []byte("pause\n"), 0o644)
		time.Sleep(900 * time.Millisecond)
		os.WriteFile(ctlf, []byte("resume\n"), 0o644)
	}()
	code, so, se := localRun(t, "--ckpt-dir", ck, "--control-file", ctlf, "--out", filepath.Join(d, "o"), tar, "--", "-steps", "70", "-every", "0", "-n", "256", "-delay", "30ms")
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, so, se)
	}
	if !strings.Contains(se, "checkpoint requested") || !strings.Contains(se, "pausing") || !strings.Contains(se, "resuming") {
		t.Errorf("stderr: %s", se)
	}
	ms, _ := ckpt.List(filepath.Join(ck, "manifests"))
	if len(ms) == 0 {
		t.Fatalf("no checkpoint taken after the request\n%s", so)
	}
}

func TestLocalCkptFlagErrors(t *testing.T) {
	tar := ckptDemoPackage(t)
	d := t.TempDir()
	if code, _, se := localRun(t, "--resume", tar); code != 2 || !strings.Contains(se, "--resume needs --ckpt-dir") {
		t.Errorf("--resume alone: %d %q", code, se)
	}
	if code, _, se := localRun(t, "--ckpt-dir", filepath.Join(d, "empty"), "--resume", tar); code != 2 || !strings.Contains(se, "no usable checkpoint") {
		t.Errorf("--resume with nothing to resume: %d %q", code, se)
	}
	// a package that does not declare support
	plain := guestPackage(t)
	if code, _, se := localRun(t, "--ckpt-dir", filepath.Join(d, "x"), plain); code != 2 || !strings.Contains(se, "does not declare checkpoint support") {
		t.Errorf("unsupported package: %d %q", code, se)
	}
}

// The GPU variant of ckptdemo against the fake device (which stores buffers but does not run
// shaders): this checks the plumbing only (SaveBuffer reads the buffer back into /ckpt, LoadBuffer
// restores it, the run resumes and finishes); the bit-identical claim for real shaders needs a real GPU.
func TestLocalGPUVariantPlumbing(t *testing.T) {
	tar := ckptDemoPackage(t)
	d := t.TempDir()
	ck := filepath.Join(d, "ck")
	args := []string{"-gpu", "-steps", "40", "-every", "10", "-n", "300"}
	code, so, se := localRun(t, append([]string{"--ckpt-dir", filepath.Join(d, "ck0"), "--out", filepath.Join(d, "o0"), tar, "--"}, args...)...)
	if code != 0 {
		t.Fatalf("baseline: %d\n%s\n%s", code, so, se)
	}
	want := readFile(t, filepath.Join(d, "o0", "digest.txt"))
	code, so, se = localRun(t, append([]string{"--ckpt-dir", ck, "--out", filepath.Join(d, "o1"), tar, "--"}, append(args, "-crash-at", "25")...)...)
	if code != 9 {
		t.Fatalf("crash run: %d\n%s\n%s", code, so, se)
	}
	m, err := ckpt.Latest(filepath.Join(ck, "manifests"), nil)
	if err != nil || m.Step != 20 || len(m.Files) != 2 {
		t.Fatalf("checkpoint after the crash: %v %+v", err, m)
	}
	for _, f := range m.Files {
		if f.Path == "x.f32" && f.Size != 300*4 {
			t.Errorf("SaveBuffer wrote %d bytes, want %d", f.Size, 300*4)
		}
	}
	code, so, se = localRun(t, append([]string{"--ckpt-dir", ck, "--resume", "--out", filepath.Join(d, "o2"), tar, "--"}, append(args, "-crash-at", "25")...)...)
	if code != 0 || !strings.Contains(so, "resumed from checkpoint 2 at step 20") {
		t.Fatalf("resume: %d\n%s\n%s", code, so, se)
	}
	if got := readFile(t, filepath.Join(d, "o2", "digest.txt")); got != want {
		t.Fatalf("digest %s vs %s", got, want)
	}
}
