package shares

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpurun/internal/blobs"
	"gpurun/internal/pb"
)

func mkShare(t *testing.T) (*Set, string) {
	t.Helper()
	root := t.TempDir()
	s, err := New(map[string]string{"lab": root})
	if err != nil {
		t.Fatal(err)
	}
	return s, root
}

func write(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestParseFlagAndNames(t *testing.T) {
	if n, p, err := ParseFlag("lab-nfs=/mnt/lab"); err != nil || n != "lab-nfs" || p != "/mnt/lab" {
		t.Fatalf("%q %q %v", n, p, err)
	}
	for _, bad := range []string{"", "x", "=/p", "x=", "a b=/p", "../x=/p", "a/b=/p", "-x=/p"} {
		if _, _, err := ParseFlag(bad); err == nil {
			t.Errorf("ParseFlag(%q) accepted", bad)
		}
	}
	if _, err := New(map[string]string{"x": filepath.Join(t.TempDir(), "missing")}); err == nil {
		t.Error("missing directory accepted")
	}
	f := filepath.Join(t.TempDir(), "f")
	write(t, f, "x")
	if _, err := New(map[string]string{"x": f}); err == nil {
		t.Error("file as share root accepted")
	}
}

func TestResolve(t *testing.T) {
	s, root := mkShare(t)
	write(t, filepath.Join(root, "a/b.txt"), "hello")
	r, err := s.Resolve("lab", "a/b.txt")
	if err != nil {
		t.Fatal(err)
	}
	if r.Info.Size() != 5 || !strings.HasSuffix(r.Abs, filepath.FromSlash("a/b.txt")) {
		t.Fatalf("%+v", r)
	}
	// symlink inside the root is fine
	if err := os.Symlink(filepath.Join(root, "a", "b.txt"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if r, err := s.Resolve("lab", "link"); err != nil || !strings.HasSuffix(r.Abs, "b.txt") {
		t.Fatalf("inside symlink: %v %v", r, err)
	}
}

func TestResolveRejects(t *testing.T) {
	s, root := mkShare(t)
	outside := t.TempDir()
	write(t, filepath.Join(outside, "secret"), "s3cret")
	write(t, filepath.Join(root, "ok"), "ok")
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(root, "esc")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escdir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../"+filepath.Base(outside)+"/secret", filepath.Join(root, "rel-esc")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	// a sibling directory that shares the root's name as a prefix must not pass the prefix check
	sib := root + "-evil"
	write(t, filepath.Join(sib, "f"), "x")
	t.Cleanup(func() { os.RemoveAll(sib) })
	if err := os.Symlink(filepath.Join(sib, "f"), filepath.Join(root, "sib")); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		root, rel string
		want      error
		sub       string
	}{
		{"lab", "/etc/passwd", nil, "absolute"},
		{"lab", "../x", nil, ".."},
		{"lab", "a/../../x", nil, ".."},
		{"lab", "a//b", nil, "empty element"},
		{"lab", "a\x00b", nil, "NUL"},
		{"lab", `a\b`, nil, "backslash"},
		{"lab", "", nil, "empty"},
		{"lab", ".", nil, `"."`},
		{"lab", "esc", ErrEscape, ""},
		{"lab", "escdir/secret", ErrEscape, ""},
		{"lab", "rel-esc", ErrEscape, ""},
		{"lab", "sib", ErrEscape, ""},
		{"lab", "dir", nil, "not a regular file"},
		{"lab", "missing", nil, "no such file"},
		{"nope", "ok", ErrUnknownRoot, ""},
	}
	for _, c := range cases {
		_, err := s.Resolve(c.root, c.rel)
		if err == nil {
			t.Errorf("Resolve(%q,%q) accepted", c.root, c.rel)
			continue
		}
		if c.want != nil && !errors.Is(err, c.want) {
			t.Errorf("Resolve(%q,%q) = %v, want %v", c.root, c.rel, err, c.want)
		}
		if c.sub != "" && !strings.Contains(err.Error(), c.sub) {
			t.Errorf("Resolve(%q,%q) = %v, want substring %q", c.root, c.rel, err, c.sub)
		}
		if strings.Contains(err.Error(), root) || strings.Contains(err.Error(), outside) {
			t.Errorf("error leaks a host path: %v", err)
		}
	}
	if _, err := s.Resolve("lab", "ok"); err != nil {
		t.Fatal(err)
	}
}

func age(t *testing.T, p string) {
	t.Helper()
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyPolicies(t *testing.T) {
	s, root := mkShare(t)
	p := filepath.Join(root, "f")
	write(t, p, "payload")
	age(t, p)
	want := blobs.DigestBytes([]byte("payload"))
	other := blobs.DigestBytes([]byte("other"))
	ix := OpenIndex(filepath.Join(t.TempDir(), "idx.json"))
	ctx := context.Background()
	res := func() *Resolved {
		r, err := s.Resolve("lab", "f")
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	V := pb.VerifyPolicy_VERIFY_AUTO
	// AUTO: first use hashes, later uses only stat.
	r1, err := ix.Verify(ctx, res(), Expect{Digest: want, Size: 7, Policy: V})
	if err != nil || r1.Method != MethodHash || r1.Hashed != 7 {
		t.Fatalf("first: %+v %v", r1, err)
	}
	r2, err := ix.Verify(ctx, res(), Expect{Digest: want, Size: 7, Policy: V})
	if err != nil || r2.Method != MethodIndex {
		t.Fatalf("second: %+v %v", r2, err)
	}
	if ix.Hashes.Load() != 1 {
		t.Fatalf("hashed %d times", ix.Hashes.Load())
	}
	// wrong digest against an indexed file: mismatch without rehash
	if _, err := ix.Verify(ctx, res(), Expect{Digest: other, Policy: V}); !errors.Is(err, ErrMismatch) {
		t.Fatalf("indexed mismatch: %v", err)
	}
	if ix.Hashes.Load() != 1 {
		t.Fatal("rehashed for a mismatching digest")
	}
	// FULL always hashes.
	if r, err := ix.Verify(ctx, res(), Expect{Digest: want, Policy: pb.VerifyPolicy_VERIFY_FULL}); err != nil || r.Method != MethodHash {
		t.Fatalf("full: %+v %v", r, err)
	}
	if ix.Hashes.Load() != 2 {
		t.Fatalf("full did not hash: %d", ix.Hashes.Load())
	}
	// STAT / NONE do not hash, and NONE ignores a wrong size.
	if r, err := ix.Verify(ctx, res(), Expect{Digest: other, Size: 7, Policy: pb.VerifyPolicy_VERIFY_STAT}); err != nil || r.Method != MethodStat {
		t.Fatalf("stat: %+v %v", r, err)
	}
	if _, err := ix.Verify(ctx, res(), Expect{Size: 8, Policy: pb.VerifyPolicy_VERIFY_STAT}); !errors.Is(err, ErrMismatch) {
		t.Fatalf("stat size: %v", err)
	}
	if r, err := ix.Verify(ctx, res(), Expect{Digest: other, Size: 99, Policy: pb.VerifyPolicy_VERIFY_NONE}); err != nil || r.Method != MethodNone {
		t.Fatalf("none: %+v %v", r, err)
	}
	// AUTO without a digest degrades to stat; FULL without a digest is an error.
	if r, err := ix.Verify(ctx, res(), Expect{Policy: V}); err != nil || r.Method != MethodStat {
		t.Fatalf("auto no digest: %+v %v", r, err)
	}
	if _, err := ix.Verify(ctx, res(), Expect{Policy: pb.VerifyPolicy_VERIFY_FULL}); err == nil {
		t.Fatal("full without digest accepted")
	}
	if _, err := ix.Verify(ctx, res(), Expect{Digest: "sha256:zz", Policy: V}); err == nil {
		t.Fatal("malformed digest accepted")
	}
}

func TestIndexPersistsAndInvalidates(t *testing.T) {
	s, root := mkShare(t)
	p := filepath.Join(root, "f")
	write(t, p, "payload")
	age(t, p)
	want := blobs.DigestBytes([]byte("payload"))
	idxPath := filepath.Join(t.TempDir(), "idx.json")
	ctx := context.Background()
	exp := Expect{Digest: want, Size: 7}
	get := func() *Resolved {
		r, err := s.Resolve("lab", "f")
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	ix := OpenIndex(idxPath)
	if _, err := ix.Verify(ctx, get(), exp); err != nil {
		t.Fatal(err)
	}
	if err := ix.Flush(); err != nil {
		t.Fatal(err)
	}
	// a new process (fresh Index from disk) skips the hash
	ix2 := OpenIndex(idxPath)
	if ix2.Len() != 1 {
		t.Fatalf("loaded %d entries", ix2.Len())
	}
	if r, err := ix2.Verify(ctx, get(), exp); err != nil || r.Method != MethodIndex || ix2.Hashes.Load() != 0 {
		t.Fatalf("after reload: %+v %v hashes=%d", r, err, ix2.Hashes.Load())
	}
	// same size, new mtime (content changed): the entry no longer applies, the file is rehashed, mismatch found
	write(t, p, "PAYLOAD")
	age(t, p)
	os.Chtimes(p, time.Now().Add(-30*time.Minute), time.Now().Add(-30*time.Minute))
	if _, err := ix2.Verify(ctx, get(), exp); !errors.Is(err, ErrMismatch) {
		t.Fatalf("changed file: %v", err)
	}
	if ix2.Hashes.Load() != 1 {
		t.Fatal("changed file was not rehashed")
	}
	// a replaced file with the same size and mtime but another inode is rehashed too
	write(t, p, "payload")
	age(t, p)
	ix3 := OpenIndex("")
	if _, err := ix3.Verify(ctx, get(), exp); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(p)
	repl := p + ".new"
	write(t, repl, "PAYLOAD")
	os.Chtimes(repl, st.ModTime(), st.ModTime())
	if err := os.Rename(repl, p); err != nil {
		t.Fatal(err)
	}
	if inodeOf(st) != 0 {
		if _, err := ix3.Verify(ctx, get(), exp); !errors.Is(err, ErrMismatch) {
			t.Fatalf("replaced file (new inode): %v", err)
		}
	}
	// corrupt index files are ignored
	os.WriteFile(idxPath, []byte("{not json"), 0o600)
	if OpenIndex(idxPath).Len() != 0 {
		t.Error("corrupt index not ignored")
	}
}

func TestRacyEntriesAreNotTrusted(t *testing.T) {
	s, root := mkShare(t)
	p := filepath.Join(root, "f")
	write(t, p, "payload") // fresh mtime: racy
	want := blobs.DigestBytes([]byte("payload"))
	ix := OpenIndex("")
	for i := 0; i < 2; i++ {
		r, _ := s.Resolve("lab", "f")
		if res, err := ix.Verify(context.Background(), r, Expect{Digest: want}); err != nil || res.Method != MethodHash {
			t.Fatalf("round %d: %+v %v", i, res, err)
		}
	}
	if ix.Hashes.Load() != 2 {
		t.Fatalf("racy entry trusted: %d hashes", ix.Hashes.Load())
	}
}

func TestVerifyCancel(t *testing.T) {
	s, root := mkShare(t)
	write(t, filepath.Join(root, "f"), "x")
	r, _ := s.Resolve("lab", "f")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := OpenIndex("").Verify(ctx, r, Expect{Digest: blobs.DigestBytes([]byte("x")), Policy: pb.VerifyPolicy_VERIFY_FULL}); !errors.Is(err, context.Canceled) {
		t.Fatalf("%v", err)
	}
}
