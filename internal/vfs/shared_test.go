package vfs

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gpurun/internal/gpu"
	"gpurun/internal/runner"
)

// A shared input is exposed with a symlink (no copy); a guest can read it (whole, seeking, stat)
// but not write, truncate, replace or escape through it, and the share file is left untouched.
func TestSharedInputSymlinkGuest(t *testing.T) {
	p := buildGuestPackageFrom(t, "testdata/sharedguest/main.go")
	share := t.TempDir()
	big := filepath.Join(share, "deep", "big.bin")
	os.MkdirAll(filepath.Dir(big), 0o755)
	content := "01234" + strings.Repeat("x", 1<<20)
	os.WriteFile(big, []byte(content), 0o644)
	os.WriteFile(filepath.Join(share, "deep", "sibling.bin"), []byte("sib"), 0o644)
	st0, _ := os.Stat(big)

	l, err := Prepare(Spec{
		Dir:    filepath.Join(t.TempDir(), "job"),
		Job:    JobDoc{JobID: "j"},
		Inputs: []Input{{Path: "data/big.bin", Source: big}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if len(l.Staged) != 1 || l.Staged[0].Mode != "symlink" || l.Staged[0].Bytes != 0 {
		t.Fatalf("staged: %+v", l.Staged)
	}
	if fi, err := os.Lstat(filepath.Join(filepath.Dir(l.OutDir()), "in", "data", "big.bin")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected a symlink: %v %v", fi, err)
	}

	var stdout, stderr bytes.Buffer
	code, err := runner.Run(context.Background(), p, gpu.NewFake(), runner.Config{FS: l.FS}, &stdout, &stderr, nil)
	if err != nil || code != 0 {
		t.Fatalf("code=%d err=%v\nstdout=%s\nstderr=%s", code, err, stdout.String(), stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"READ err=false len=1048581 head=\"01234\"",
		"STAT size=1048581 dir=false",
		"SEEKREAD \"234\"",
		"open O_WRONLY fail=true", "open O_RDWR fail=true", "open O_RDONLY|O_TRUNC fail=true", "open O_APPEND fail=true",
		"write /in/data/big.bin fail=true", "truncate fail=true", "remove fail=true",
		"rename fail=true", "rename onto fail=true", "symlink in /in fail=true", "new file in /in/data fail=true",
		"read /in/data/../../etc/passwd fail=true", "read /etc/passwd fail=true",
		"read unstaged sibling fail=true", "write /out/ok fail=false",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout missing %q", want)
		}
	}
	if strings.Contains(out, "read readlink target true fail=false") {
		t.Errorf("guest could read the host path of the link target")
	}
	if t.Failed() {
		t.Logf("stdout:\n%s", out)
	}
	// the share file is byte-identical and its mode/mtime unchanged
	if b, _ := os.ReadFile(big); string(b) != content {
		t.Error("share file content changed")
	}
	if st1, _ := os.Stat(big); !st1.ModTime().Equal(st0.ModTime()) || st1.Mode() != st0.Mode() || st1.Size() != st0.Size() {
		t.Error("share file metadata changed")
	}
	if _, err := os.Stat(filepath.Join(share, "stolen")); err == nil {
		t.Error("guest moved a file onto the share")
	}
	// Close removes the staged link but never the share file.
	l.Close()
	if _, err := os.Stat(big); err != nil {
		t.Fatalf("Close touched the share: %v", err)
	}
}

func TestSharedInputPrepareErrors(t *testing.T) {
	d := t.TempDir()
	if _, err := Prepare(Spec{Dir: filepath.Join(d, "a"), Inputs: []Input{{Path: "x", Source: "relative/path"}}}); err == nil {
		t.Error("relative source accepted")
	}
	if _, err := Prepare(Spec{Dir: filepath.Join(d, "b"), Inputs: []Input{{Path: "../x", Source: "/tmp/x"}}}); err == nil {
		t.Error("bad guest path accepted")
	}
	// blob inputs still need a store; shared ones do not
	if _, err := Prepare(Spec{Dir: filepath.Join(d, "c"), Inputs: []Input{{Path: "x", Digest: "sha256:" + strings.Repeat("a", 64)}}}); err == nil {
		t.Error("blob input without a store accepted")
	}
}

func TestStageSourceCopyFallback(t *testing.T) {
	src := filepath.Join(t.TempDir(), "f")
	os.WriteFile(src, []byte("abc"), 0o644)
	dst := filepath.Join(t.TempDir(), "d")
	n, err := copyReadOnly(src, dst)
	if err != nil || n != 3 {
		t.Fatal(n, err)
	}
	if st, _ := os.Stat(dst); st.Mode().Perm() != 0o444 {
		t.Errorf("mode %v", st.Mode())
	}
	// a destination that exists makes stageSource's symlink fail and the copy fail too: error, no clobber
	if _, err := stageSource(src, dst); err == nil {
		t.Error("overwrote an existing file")
	}
}
