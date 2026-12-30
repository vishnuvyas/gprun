package ckpt

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"gpurun/internal/blobs"
	"gpurun/internal/ctl"
	"gpurun/internal/pb"
)

type env struct {
	t     *testing.T
	dir   string // /ckpt
	store blobs.Store
	mdir  string
	c     *Committer
	evs   []string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	root := t.TempDir()
	st, err := blobs.Open(filepath.Join(root, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, dir: filepath.Join(root, "ckpt"), store: st, mdir: filepath.Join(root, "manifests")}
	os.MkdirAll(e.dir, 0o755)
	e.c = &Committer{Dir: e.dir, Store: st, ManifestDir: e.mdir, JobID: "job1", Attempt: 1, ExclusiveStore: true,
		Emit: func(typ string, _ map[string]any) { e.evs = append(e.evs, typ) }}
	return e
}

func (e *env) write(rel, content string) {
	e.t.Helper()
	p := filepath.Join(e.dir, filepath.FromSlash(rel))
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

func blobString(t *testing.T, st blobs.Store, digest string) string {
	t.Helper()
	r, err := st.Open(digest)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	b, _ := io.ReadAll(r)
	return string(b)
}

func TestCommitSnapshotsACopy(t *testing.T) {
	e := newEnv(t)
	e.write("state.bin", "version one")
	e.write("sub/dir/x", "xx")
	seq, err := e.c.Commit(context.Background(), 42, []byte(` { "epoch" : 3 } `))
	if err != nil || seq != 1 {
		t.Fatalf("seq %d err %v", seq, err)
	}
	// The guest keeps modifying its files: the checkpoint must not change (no hardlinks).
	e.write("state.bin", "version TWO")
	ms, _ := List(e.mdir)
	if len(ms) != 1 {
		t.Fatalf("%d manifests", len(ms))
	}
	m := ms[0]
	if m.Seq != 1 || m.Step != 42 || m.JobID != "job1" || m.Attempt != 1 || string(m.Meta) != `{"epoch":3}` || len(m.Files) != 2 || m.TotalSize != 13 {
		t.Errorf("manifest %+v", m)
	}
	if m.Files[0].Path != "state.bin" || m.Files[1].Path != "sub/dir/x" {
		t.Errorf("files not sorted/relative: %+v", m.Files)
	}
	if got := blobString(t, e.store, m.Files[0].Digest); got != "version one" {
		t.Errorf("blob changed with the original: %q", got)
	}
	if got := strings.Join(e.evs, ","); got != "checkpoint_begin,checkpoint_commit" {
		t.Errorf("events %s", got)
	}
	// the manifest document is itself a blob whose content parses back to the same checkpoint
	mb, _ := ManifestBlob(m)
	back, err := Parse([]byte(blobString(t, e.store, mb.Digest)))
	if err != nil || back.CheckpointID != m.CheckpointID {
		t.Errorf("manifest blob: %v %+v", err, back)
	}
}

func TestSeqContinuesAfterResume(t *testing.T) {
	e := newEnv(t)
	e.c.SetSeq(7)
	e.write("a", "1")
	if seq, err := e.c.Commit(context.Background(), 1, nil); err != nil || seq != 8 {
		t.Fatalf("seq %d err %v", seq, err)
	}
}

// failingStore fails the Nth Put (0-based) and every later one while armed.
type failingStore struct {
	blobs.Store
	puts, failAt int
}

func (f *failingStore) Put(r io.Reader) (string, int64, error) {
	f.puts++
	if f.failAt > 0 && f.puts >= f.failAt {
		return "", 0, errors.New("injected disk failure")
	}
	return f.Store.Put(r)
}

func TestCommitIsAllOrNothing(t *testing.T) {
	e := newEnv(t)
	fs := &failingStore{Store: e.store}
	e.c.Store = fs
	e.write("a", "first-a")
	e.write("b", "first-b")
	if _, err := e.c.Commit(context.Background(), 1, nil); err != nil {
		t.Fatal(err)
	}
	prev, _ := Latest(e.mdir, e.store)

	// Fail while storing the second file, then while storing the manifest: either way nothing new exists.
	for _, failAfter := range []int{2, 3} {
		e.write("a", "second-a")
		e.write("b", "second-b")
		fs.puts, fs.failAt = 0, failAfter
		if _, err := e.c.Commit(context.Background(), 2, nil); err == nil {
			t.Fatalf("failAfter=%d: commit should fail", failAfter)
		}
		ms, _ := List(e.mdir)
		if len(ms) != 1 || ms[0].CheckpointID != prev.CheckpointID {
			t.Fatalf("failAfter=%d: manifests after a failed commit: %+v", failAfter, ms)
		}
		if got := blobString(t, e.store, prev.Files[0].Digest); got != "first-a" {
			t.Errorf("previous checkpoint damaged: %q", got)
		}
	}
	// A crash before the manifest rename leaves only a temp file, which List ignores.
	os.WriteFile(filepath.Join(e.mdir, ".tmp-123"), []byte(`{"half":`), 0o644)
	os.WriteFile(filepath.Join(e.mdir, "000000000009.json"), []byte(`{"torn`), 0o644)
	if m, err := Latest(e.mdir, e.store); err != nil || m.Seq != 1 {
		t.Fatalf("latest after torn files: %v %+v", err, m)
	}
	// The failed attempts did not consume sequence numbers; a later commit is seq 2.
	fs.failAt = 0
	if seq, err := e.c.Commit(context.Background(), 3, nil); err != nil || seq != 2 {
		t.Fatalf("seq %d err %v", seq, err)
	}
}

func TestCommitLimitAndValidation(t *testing.T) {
	e := newEnv(t)
	e.c.MaxBytes = 10
	e.write("a", "12345678")
	e.write("b", "123")
	if _, err := e.c.Commit(context.Background(), 1, nil); !errors.Is(err, ctl.ErrTooLarge) {
		t.Fatalf("want ErrTooLarge, got %v", err)
	}
	if ms, _ := List(e.mdir); len(ms) != 0 {
		t.Error("a rejected commit left a manifest")
	}
	if e.store.TotalSize() != 0 {
		t.Errorf("a rejected commit stored %d bytes", e.store.TotalSize())
	}
	os.Remove(filepath.Join(e.dir, "b"))
	if _, err := e.c.Commit(context.Background(), 1, []byte("{nope")); !errors.Is(err, ErrBadMeta) {
		t.Errorf("bad meta: %v", err)
	}
	if _, err := e.c.Commit(context.Background(), 1, make([]byte, MaxMeta+1)); !errors.Is(err, ErrBadMeta) {
		t.Errorf("big meta: %v", err)
	}
	if _, err := e.c.Commit(context.Background(), 1, nil); err != nil {
		t.Errorf("ok commit: %v", err)
	}
	// symlinks are refused
	os.Symlink("/etc/passwd", filepath.Join(e.dir, "link"))
	if _, err := e.c.Commit(context.Background(), 2, nil); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("symlink: %v", err)
	}
}

func TestEmptyCheckpointIsValid(t *testing.T) {
	e := newEnv(t)
	if seq, err := e.c.Commit(context.Background(), 5, []byte(`"just meta"`)); err != nil || seq != 1 {
		t.Fatalf("%d %v", seq, err)
	}
	m, _ := Latest(e.mdir, nil)
	if len(m.Files) != 0 || m.Step != 5 {
		t.Errorf("%+v", m)
	}
}

func TestRefRoundTripAndValidate(t *testing.T) {
	e := newEnv(t)
	e.write("w", "weights")
	var got *pb.CheckpointRef
	e.c.OnCommit = func(m *Manifest, mb *pb.BlobRef) { got = m.Ref(mb) }
	e.c.Commit(context.Background(), 9, []byte(`{"k":1}`))
	if got == nil {
		t.Fatal("OnCommit not called")
	}
	if err := ValidateRef(got); err != nil {
		t.Fatal(err)
	}
	m := FromRef(got)
	if m.Seq != 1 || m.Step != 9 || string(m.Meta) != `{"k":1}` || len(m.Files) != 1 || m.TotalSize != 7 {
		t.Errorf("%+v", m)
	}
	if n := len(AllDigests(got)); n != 2 {
		t.Errorf("digests %d (file + manifest)", n)
	}
	bad := proto.Clone(got).(*pb.CheckpointRef)
	bad.TotalSize = 1
	if ValidateRef(bad) == nil {
		t.Error("total_size mismatch accepted")
	}
	bad2 := proto.Clone(got).(*pb.CheckpointRef)
	bad2.Files = []*pb.OutputFile{{Path: "../x", Blob: got.Files[0].Blob}}
	if ValidateRef(bad2) == nil {
		t.Error("path escape accepted")
	}
}

func TestPrune(t *testing.T) {
	e := newEnv(t)
	e.c.Keep = 2
	for i := 1; i <= 4; i++ {
		e.write("f", strings.Repeat("x", i))
		e.write("same", "constant")
		if _, err := e.c.Commit(context.Background(), uint64(i), nil); err != nil {
			t.Fatal(err)
		}
	}
	ms, _ := List(e.mdir)
	if len(ms) != 2 || ms[0].Seq != 3 || ms[1].Seq != 4 {
		t.Fatalf("kept %+v", ms)
	}
	// blobs of dropped checkpoints are gone unless a kept one shares them
	if e.store.Has(blobs.DigestBytes([]byte("x"))) || e.store.Has(blobs.DigestBytes([]byte("xx"))) {
		t.Error("blobs of pruned checkpoints survive")
	}
	if !e.store.Has(blobs.DigestBytes([]byte("constant"))) || !e.store.Has(blobs.DigestBytes([]byte("xxx"))) || !e.store.Has(blobs.DigestBytes([]byte("xxxx"))) {
		t.Error("blobs of kept checkpoints were removed")
	}
	// a checkpoint with a missing blob is skipped by Latest
	e.store.Remove(blobs.DigestBytes([]byte("xxxx")))
	if m, err := Latest(e.mdir, e.store); err != nil || m.Seq != 3 {
		t.Errorf("latest with a missing blob: %v %+v", err, m)
	}
}
