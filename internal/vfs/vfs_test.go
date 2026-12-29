package vfs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpurun/internal/blobs"
	"gpurun/internal/gpu"
	"gpurun/internal/pkg"
	"gpurun/internal/runner"
)

// fakeStore is a minimal blobs.Store: only Link is used by Prepare.
type fakeStore struct {
	blobs.Store
	mu   sync.Mutex
	data map[string][]byte
}

func newFake() *fakeStore { return &fakeStore{data: map[string][]byte{}} }

func (f *fakeStore) add(b []byte) string {
	d := blobs.DigestBytes(b)
	f.data[d] = b
	return d
}

func (f *fakeStore) Link(digest, dst string) error {
	b, ok := f.data[digest]
	if !ok {
		return blobs.ErrNotFound
	}
	if _, err := os.Lstat(dst); err == nil {
		return os.ErrExist
	}
	return os.WriteFile(dst, b, 0o444)
}

func TestPathValidation(t *testing.T) {
	st := newFake()
	d := st.add([]byte("x"))
	bad := []string{"", ".", "..", "/abs", "a/../b", "a//b", "a/", "./a", "a\\b", "a\x00b", "\xff", "a/./b", "../x"}
	for _, p := range bad {
		_, err := Prepare(Spec{Dir: t.TempDir(), Inputs: []Input{{Path: p, Digest: d}}, Store: st})
		if err == nil {
			t.Errorf("path %q accepted", p)
		}
	}
	for _, p := range []string{"a", "a/b.txt", "é/日本.txt", "..a", "a..b/c"} {
		l, err := Prepare(Spec{Dir: t.TempDir(), Inputs: []Input{{Path: p, Digest: d}}, Store: st})
		if err != nil {
			t.Errorf("path %q rejected: %v", p, err)
			continue
		}
		l.Close()
	}
}

func TestPrepareErrors(t *testing.T) {
	st := newFake()
	d := st.add([]byte("x"))
	cases := map[string]Spec{
		"dup":        {Inputs: []Input{{Path: "a", Digest: d}, {Path: "a", Digest: d}}, Store: st},
		"file/dir":   {Inputs: []Input{{Path: "a", Digest: d}, {Path: "a/b", Digest: d}}, Store: st},
		"dir/file":   {Inputs: []Input{{Path: "a/b", Digest: d}, {Path: "a", Digest: d}}, Store: st},
		"nostore":    {Inputs: []Input{{Path: "a", Digest: d}}},
		"baddigest":  {Inputs: []Input{{Path: "a", Digest: "sha256:zz"}}, Store: st},
		"missing":    {Inputs: []Input{{Path: "a", Digest: blobs.DigestBytes([]byte("nope"))}}, Store: st},
		"local+in":   {Inputs: []Input{{Path: "a", Digest: d}}, Store: st, LocalOut: "x"},
		"no dir":     {},
		"localin no": {LocalIn: "/definitely/not/here"},
	}
	for name, s := range cases {
		if name != "no dir" {
			s.Dir = t.TempDir()
		}
		if name == "local+in" {
			s.LocalOut = t.TempDir()
		}
		if l, err := Prepare(s); err == nil {
			l.Close()
			t.Errorf("%s: expected error", name)
		}
	}
	// failed Prepare cleans up after itself.
	dir := t.TempDir()
	_, err := Prepare(Spec{Dir: dir, Inputs: []Input{{Path: "a", Digest: d}, {Path: "b", Digest: blobs.DigestBytes([]byte("nope"))}}, Store: st})
	if err == nil {
		t.Fatal("expected error")
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Errorf("leftovers after failed Prepare: %v", ents)
	}
}

func TestStageAndDocs(t *testing.T) {
	st := newFake()
	d1, d2 := st.add([]byte("one")), st.add([]byte("two"))
	dir := t.TempDir()
	l, err := Prepare(Spec{
		Dir:    dir,
		Job:    JobDoc{JobID: "j1", Name: "n", Args: []string{"a"}},
		Node:   NodeDoc{Name: "w", GPU: nil},
		Inputs: []Input{{Path: "z/two.txt", Digest: d2}, {Path: "a.txt", Digest: d1}},
		Store:  st,
	})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "in", "z", "two.txt"))
	if string(b) != "two" {
		t.Fatalf("staged = %q", b)
	}
	for _, p := range []string{"out", "tmp"} {
		if st, err := os.Stat(filepath.Join(dir, p)); err != nil || !st.IsDir() {
			t.Errorf("%s missing", p)
		}
	}
	if !strings.HasSuffix(string(l.jobJSON), "}\n") || !strings.Contains(string(l.jobJSON), "\n  ") {
		t.Errorf("job doc not indented: %q", l.jobJSON)
	}
	var jd JobDoc
	if err := json.Unmarshal(l.jobJSON, &jd); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(jd.Inputs) != "[a.txt z/two.txt]" || jd.JobID != "j1" || jd.Params == nil {
		t.Errorf("job doc = %+v", jd)
	}
	if !strings.Contains(string(l.nodeJSON), `"gpu": null`) {
		t.Errorf("node doc = %s", l.nodeJSON)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Errorf("Close left %v", ents)
	}
}

func TestLocalMode(t *testing.T) {
	in, out := t.TempDir(), filepath.Join(t.TempDir(), "newout")
	os.WriteFile(filepath.Join(in, "f"), []byte("f"), 0o644)
	dir := t.TempDir()
	l, err := Prepare(Spec{Dir: dir, LocalIn: in, LocalOut: out})
	if err != nil {
		t.Fatal(err)
	}
	if l.OutDir() != out {
		t.Errorf("OutDir = %s", l.OutDir())
	}
	os.WriteFile(filepath.Join(out, "r"), []byte("r"), 0o644)
	l.Close()
	if _, err := os.Stat(filepath.Join(in, "f")); err != nil {
		t.Error("Close removed LocalIn content")
	}
	if _, err := os.Stat(filepath.Join(out, "r")); err != nil {
		t.Error("Close removed LocalOut content")
	}
	// only LocalOut: empty /in under Dir.
	l, err = Prepare(Spec{Dir: t.TempDir(), LocalOut: out})
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
	// only LocalIn: /out under Dir.
	l, err = Prepare(Spec{Dir: t.TempDir(), LocalIn: in})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(l.OutDir(), filepath.Dir(l.tmp)) {
		t.Errorf("out = %s", l.OutDir())
	}
	l.Close()
}

func newLayout(t *testing.T) *Layout {
	t.Helper()
	l, err := Prepare(Spec{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

func put(t *testing.T, l *Layout, rel, content string) {
	t.Helper()
	p := filepath.Join(l.OutDir(), filepath.FromSlash(rel))
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCollect(t *testing.T) {
	l := newLayout(t)
	put(t, l, "b.txt", "bb")
	put(t, l, "a/z.txt", "z")
	put(t, l, "a/b/c.txt", "")
	put(t, l, "日本/é.txt", "u")
	os.MkdirAll(filepath.Join(l.OutDir(), "emptydir/inner"), 0o755)
	outs, err := l.Collect(CollectLimits{})
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, o := range outs {
		paths = append(paths, o.Path)
		b, _ := os.ReadFile(o.Abs)
		if o.Digest != blobs.DigestBytes(b) || o.Size != int64(len(b)) {
			t.Errorf("bad output %+v", o)
		}
	}
	want := "[a/b/c.txt a/z.txt b.txt 日本/é.txt]"
	if fmt.Sprint(paths) != want {
		t.Errorf("paths = %v, want %s", paths, want)
	}
}

func TestCollectRejects(t *testing.T) {
	t.Run("symlink", func(t *testing.T) {
		l := newLayout(t)
		put(t, l, "a", "a")
		os.Symlink("a", filepath.Join(l.OutDir(), "ln"))
		if _, err := l.Collect(CollectLimits{}); !errors.Is(err, ErrOutput) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("dir symlink", func(t *testing.T) {
		l := newLayout(t)
		os.Symlink("/", filepath.Join(l.OutDir(), "ln"))
		if _, err := l.Collect(CollectLimits{}); !errors.Is(err, ErrOutput) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("fifo", func(t *testing.T) {
		l := newLayout(t)
		if err := mkfifo(filepath.Join(l.OutDir(), "f")); err != nil {
			t.Skip(err)
		}
		if _, err := l.Collect(CollectLimits{}); !errors.Is(err, ErrOutput) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("badname", func(t *testing.T) {
		l := newLayout(t)
		if err := os.WriteFile(filepath.Join(l.OutDir(), "a\\b"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := l.Collect(CollectLimits{}); !errors.Is(err, ErrOutput) {
			t.Fatalf("backslash: err = %v", err)
		}
		os.Remove(filepath.Join(l.OutDir(), "a\\b"))
		if err := os.WriteFile(filepath.Join(l.OutDir(), "bad\xff"), nil, 0o644); err != nil {
			t.Skip("fs rejects invalid utf-8 names")
		}
		if _, err := l.Collect(CollectLimits{}); !errors.Is(err, ErrOutput) {
			t.Fatalf("utf8: err = %v", err)
		}
	})
	t.Run("limits", func(t *testing.T) {
		l := newLayout(t)
		put(t, l, "a", "12345")
		put(t, l, "b", "12345")
		if _, err := l.Collect(CollectLimits{MaxBytes: 10}); err != nil {
			t.Fatalf("at limit: %v", err)
		}
		if _, err := l.Collect(CollectLimits{MaxBytes: 9}); !errors.Is(err, ErrOutput) {
			t.Fatalf("bytes: %v", err)
		}
		if _, err := l.Collect(CollectLimits{MaxFiles: 2}); err != nil {
			t.Fatalf("files at limit: %v", err)
		}
		if _, err := l.Collect(CollectLimits{MaxFiles: 1}); !errors.Is(err, ErrOutput) {
			t.Fatalf("files: %v", err)
		}
	})
}

func TestWatchOutput(t *testing.T) {
	l := newLayout(t)
	put(t, l, "a/f", "123")
	var got atomic.Uint64
	var calls atomic.Int32
	done := make(chan struct{})
	go func() {
		l.WatchOutput(context.Background(), 10, 10*time.Millisecond, func(sz uint64) {
			got.Store(sz)
			calls.Add(1)
		})
		close(done)
	}()
	time.Sleep(50 * time.Millisecond)
	if calls.Load() != 0 {
		t.Fatal("fired early")
	}
	put(t, l, "a/g", "0123456789")
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("did not return after exceeding")
	}
	if calls.Load() != 1 || got.Load() != 13 {
		t.Errorf("calls=%d size=%d", calls.Load(), got.Load())
	}
	// returns on ctx cancel without firing
	ctx, cancel := context.WithCancel(context.Background())
	done2 := make(chan struct{})
	go func() {
		l2 := newLayout(t)
		l2.WatchOutput(ctx, 1<<30, 5*time.Millisecond, func(uint64) { t.Error("fired") })
		close(done2)
	}()
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case <-done2:
	case <-time.After(5 * time.Second):
		t.Fatal("did not return on cancel")
	}
}

const guestPath = "testdata/guest/main.go"

func buildGuestPackage(t *testing.T) *pkg.Package { return buildGuestPackageFrom(t, guestPath) }

func buildGuestPackageFrom(t *testing.T, path string) *pkg.Package {
	t.Helper()
	src, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	os.WriteFile(filepath.Join(work, "manifest.json"),
		[]byte(`{"name":"vfsguest","entry":"main.wasm","limits":{"timeout_seconds":30}}`), 0o644)
	cache := os.Getenv("GOCACHE")
	if cache == "" {
		cache = filepath.Join(os.TempDir(), "gocache")
	}
	cmd := exec.Command("go", "build", "-o", filepath.Join(work, "main.wasm"), src)
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "GOCACHE="+cache, "CGO_ENABLED=0", "GOFLAGS=-mod=mod")
	cmd.Dir = filepath.Dir(src)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("cannot build wasip1 guest: %v\n%s", err, out)
	}
	tarPath := filepath.Join(t.TempDir(), "p.tar")
	if err := pkg.Pack(work, tarPath); err != nil {
		t.Fatal(err)
	}
	p, err := pkg.Read(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestEndToEndGuest(t *testing.T) {
	p := buildGuestPackage(t)
	st := newFake()
	dig := st.add([]byte("input-content\n"))
	hostDir := t.TempDir()
	l, err := Prepare(Spec{
		Dir:    filepath.Join(hostDir, "job"),
		Job:    JobDoc{JobID: "job-42", Name: "e2e", Attempt: 1, Params: map[string]string{"k": "v"}},
		Node:   NodeDoc{Name: "node-x", OS: "testos", CPUCores: 7},
		Inputs: []Input{{Path: "data/x.txt", Digest: dig}},
		Store:  st,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	var stdout, stderr bytes.Buffer
	code, err := runner.Run(context.Background(), p, gpu.NewFake(), runner.Config{FS: l.FS}, &stdout, &stderr, nil)
	if err != nil || code != 0 {
		t.Fatalf("code=%d err=%v\nstdout=%s\nstderr=%s", code, err, stdout.String(), stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"READ /in/data/x.txt err=false\ninput-content\n",
		`"job_id": "job-42"`, `"data/x.txt"`, `"k": "v"`,
		`"name": "node-x"`, `"os": "testos"`,
		"write /out/a.txt fail=false", "write /out/sub/b.bin fail=false", "write /tmp/t fail=false",
		"write /in/x fail=true", "overwrite /in/data/x.txt fail=true",
		"write /job/spec.json fail=true", "write /node/new fail=true",
		"read /etc/passwd fail=true", "read /../etc/passwd fail=true",
		"read /out/../../etc/passwd fail=true", "read deep escape fail=true",
		"symlink in /out fail=true",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout missing %q", want)
		}
	}
	if t.Failed() {
		t.Logf("stdout:\n%s", out)
	}
	// The read-only input is untouched.
	if b, _ := os.ReadFile(filepath.Join(hostDir, "job", "in", "data", "x.txt")); string(b) != "input-content\n" {
		t.Errorf("input modified: %q", b)
	}
	// wazero lets a guest create a relative symlink inside /out; Collect must reject it.
	if strings.Contains(out, "symlink escape rel fail=false") {
		if _, err := l.Collect(CollectLimits{}); !errors.Is(err, ErrOutput) {
			t.Fatalf("Collect with guest symlink: %v", err)
		}
		os.Remove(filepath.Join(l.OutDir(), "link2"))
	}
	outs, err := l.Collect(CollectLimits{})
	if err != nil {
		t.Fatal(err)
	}
	if len(outs) != 2 || outs[0].Path != "a.txt" || outs[1].Path != "sub/b.bin" {
		t.Fatalf("outputs = %+v", outs)
	}
	if outs[0].Digest != blobs.DigestBytes([]byte("alpha")) || outs[1].Digest != blobs.DigestBytes([]byte{0, 1, 2, 255}) {
		t.Errorf("digests wrong: %+v", outs)
	}
	_ = io.Discard
}

// In local mode /job/spec.json must list the files actually present under --in.
func TestLocalModeJobDocListsRealInputs(t *testing.T) {
	in := t.TempDir()
	os.MkdirAll(filepath.Join(in, "sub"), 0o755)
	os.WriteFile(filepath.Join(in, "b.txt"), []byte("b"), 0o644)
	os.WriteFile(filepath.Join(in, "sub", "a.txt"), []byte("a"), 0o644)
	os.Symlink("b.txt", filepath.Join(in, "link")) // skipped
	l, err := Prepare(Spec{Dir: t.TempDir(), LocalIn: in, Job: JobDoc{JobID: "local"}})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var doc JobDoc
	if err := json.Unmarshal(l.jobJSON, &doc); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(doc.Inputs, ","); got != "b.txt,sub/a.txt" {
		t.Errorf("inputs = %q", got)
	}
}
