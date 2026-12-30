package vfs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/tetratelabs/wazero"

	"gpurun/internal/gpu"
	"gpurun/internal/runner"
)

var lazyCC = wazero.NewCompilationCache() // the compiled guest is shared by these tests

func pat(i uint64) byte { return byte(i*131 + (i>>8)*7 + (i>>20)*13) }

// patternFile is a synthetic LazyFile of any size: byte i is pat(i). It records what was read.
type patternFile struct {
	size int64
	mu   sync.Mutex
	read int64
	n    int
	fail error // returned for reads at or after failAt
	at   int64
	wait chan struct{}
	// entered, if set, is signalled (never blocking) when a read starts waiting on wait.
	entered chan struct{}
}

func (p *patternFile) Size() int64 { return p.size }

func (p *patternFile) ReadAt(b []byte, off int64) (int, error) {
	if p.wait != nil {
		if p.entered != nil {
			select {
			case p.entered <- struct{}{}:
			default:
			}
		}
		<-p.wait
	}
	if p.fail != nil && off+int64(len(b)) > p.at {
		return 0, p.fail
	}
	if off >= p.size {
		return 0, io.EOF
	}
	n := int64(len(b))
	if n > p.size-off {
		n = p.size - off
	}
	for i := int64(0); i < n; i++ {
		b[i] = pat(uint64(off + i))
	}
	p.mu.Lock()
	p.read += n
	p.n++
	p.mu.Unlock()
	if n < int64(len(b)) {
		return int(n), io.EOF
	}
	return int(n), nil
}

// A wasm guest does random preads (and seek/read/stat/readdir) on a huge lazy file and verifies every
// byte; it cannot modify the file; only the ranges it read were ever produced.
func TestLazyInputGuestRandomPread(t *testing.T) {
	p := buildGuestPackageFrom(t, "testdata/lazyguest/main.go")
	const size = 256<<20 + 4097
	pf := &patternFile{size: size}
	l, err := Prepare(Spec{
		Dir:    filepath.Join(t.TempDir(), "job"),
		Job:    JobDoc{JobID: "j"},
		Inputs: []Input{{Path: "data/big.bin", Lazy: pf}, {Path: "data/small.txt", Lazy: &patternFile{size: 10}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if len(l.Staged) != 2 || l.Staged[0].Mode != "lazy" || l.Staged[0].Bytes != 0 {
		t.Fatalf("staged: %+v", l.Staged)
	}
	if st, err := os.Stat(filepath.Join(filepath.Dir(l.OutDir()), "in", "data", "big.bin")); err != nil || st.Size() != 0 {
		t.Fatalf("placeholder: %v %v", st, err)
	}

	var stdout, stderr bytes.Buffer
	code, err := runner.Run(context.Background(), p, gpu.NewFake(), runner.Config{FS: l.FS, CompilationCache: lazyCC}, &stdout, &stderr, []string{"7", "60"})
	if err != nil || code != 0 {
		t.Fatalf("code=%d err=%v\nstdout=%s\nstderr=%s", code, err, stdout.String(), stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"STAT size=268439553 mode=",
		"PREADS 60 bad=0",
		"SEEKREAD n=64 bad=0", "SEEKCUR n=64 bad=0", "TAIL off=268439543 n=10 bad=0",
		"PREFIX n=3145728 bad=0",
		"DIR big.bin size=268439553 regular=true", "DIR small.txt size=10 regular=true",
		"open O_WRONLY fail=true", "open O_RDWR fail=true", "open O_RDONLY|O_TRUNC fail=true", "open O_APPEND fail=true",
		"write fail=true", "truncate fail=true", "remove fail=true", "rename fail=true", "new file fail=true",
		"AFTER bad=0",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout missing %q", want)
		}
	}
	if strings.Contains(out, "bad=1") || strings.Contains(out, "SHORT") {
		t.Errorf("content errors:\n%s", out)
	}
	if t.Failed() {
		t.Logf("stdout:\n%s", out)
	}
	if b, _ := os.ReadFile(filepath.Join(l.OutDir(), "done")); string(b) != "ok" {
		t.Error("guest did not finish")
	}
	// the host produced only what the guest asked for: 60 preads (<= 200 KB each), a prefix, small bits
	pf.mu.Lock()
	defer pf.mu.Unlock()
	if pf.read > 60*200000+3<<20+1<<20 || pf.read < 3<<20 {
		t.Errorf("host produced %d bytes", pf.read)
	}
	if pf.read > size/4 {
		t.Errorf("read %d of %d bytes: not lazy", pf.read, size)
	}
}

// A failing source surfaces to the guest as an I/O error (not a hang, not wrong data).
func TestLazyInputReadErrorReachesGuest(t *testing.T) {
	p := buildGuestPackageFrom(t, "testdata/lazyguest/main.go")
	pf := &patternFile{size: 8 << 20, fail: errors.New("injected fetch failure"), at: 0}
	l, err := Prepare(Spec{
		Dir: filepath.Join(t.TempDir(), "job"), Job: JobDoc{JobID: "j"},
		Inputs: []Input{{Path: "data/big.bin", Lazy: pf}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var stdout, stderr bytes.Buffer
	code, _ := runner.Run(context.Background(), p, gpu.NewFake(), runner.Config{FS: l.FS, CompilationCache: lazyCC}, &stdout, &stderr, []string{"1", "5"})
	if code != 3 || !strings.Contains(stdout.String(), "PREAD ERROR") {
		t.Fatalf("code=%d stdout=%q", code, stdout.String())
	}
}

// A guest blocked in a lazy read is released by cancelling the run (the source honours its context).
func TestLazyInputBlockedReadCancel(t *testing.T) {
	p := buildGuestPackageFrom(t, "testdata/lazyguest/main.go")
	ctx, cancel := context.WithCancel(context.Background())
	pf := &patternFile{size: 8 << 20, wait: make(chan struct{}), entered: make(chan struct{}, 1)}
	l, err := Prepare(Spec{
		Dir: filepath.Join(t.TempDir(), "job"), Job: JobDoc{JobID: "j"},
		Inputs: []Input{{Path: "data/big.bin", Lazy: pf}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	done := make(chan int, 1)
	go func() {
		var so, se bytes.Buffer
		code, _ := runner.Run(ctx, p, gpu.NewFake(), runner.Config{FS: l.FS, CompilationCache: lazyCC}, &so, &se, []string{"1", "5"})
		done <- code
	}()
	<-pf.entered // the guest is blocked inside the lazy read
	cancel()
	close(pf.wait) // a real source unblocks itself on cancel; here the test plays that role
	<-done         // a guest that does not stop hangs here (go test timeout)
}

func TestLazyInputPrepareErrors(t *testing.T) {
	d := t.TempDir()
	if _, err := Prepare(Spec{Dir: filepath.Join(d, "a"), Inputs: []Input{{Path: "x", Lazy: &patternFile{size: 1}, Source: "/tmp/x"}}}); err == nil {
		t.Error("lazy + source accepted")
	}
	// lazy inputs need no store and appear in /job/spec.json
	l, err := Prepare(Spec{Dir: filepath.Join(d, "b"), Inputs: []Input{{Path: "x/y", Lazy: &patternFile{size: 1}}}})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if !strings.Contains(string(l.jobJSON), `"x/y"`) {
		t.Errorf("spec.json: %s", l.jobJSON)
	}
}
