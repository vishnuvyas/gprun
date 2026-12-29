package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"gpurun/internal/blobs"
	"gpurun/internal/pb"
)

func sharedInput(path, root, rel string, blob *pb.BlobRef) *pb.InputFile {
	return &pb.InputFile{Path: path, Blob: blob, Shared: &pb.SharedPath{Root: root, Path: rel}}
}

func withShares(names ...string) *pb.Capabilities {
	c := defaultCaps()
	c.Shares = map[string]bool{}
	for _, n := range names {
		c.Shares[n] = true
	}
	return c
}

func (e *env) trySubmit(mod func(*pb.JobSpec)) error {
	_, err := e.jobs.Submit(context.Background(), &pb.SubmitRequest{Spec: e.spec(mod)})
	return err
}

func TestSharedLocatorValidation(t *testing.T) {
	e := newEnv(t, nil)
	digest := blobs.DigestBytes([]byte("x"))
	ref := &pb.BlobRef{Digest: digest, Size: 1}
	bad := map[string]*pb.InputFile{
		"abs path":        sharedInput("a", "lab", "/etc/passwd", nil),
		"dotdot":          sharedInput("a", "lab", "x/../../y", nil),
		"dot":             sharedInput("a", "lab", "./y", nil),
		"empty elem":      sharedInput("a", "lab", "x//y", nil),
		"nul":             sharedInput("a", "lab", "x\x00y", nil),
		"backslash":       sharedInput("a", "lab", `x\y`, nil),
		"empty path":      sharedInput("a", "lab", "", nil),
		"host path root":  sharedInput("a", "/mnt/lab", "f", nil),
		"root dotdot":     sharedInput("a", "..", "f", nil),
		"empty root":      sharedInput("a", "", "f", nil),
		"root slash":      sharedInput("a", "lab/x", "f", nil),
		"long root":       sharedInput("a", strings.Repeat("r", 65), "f", nil),
		"neither":         {Path: "a"},
		"bad digest":      sharedInput("a", "lab", "f", &pb.BlobRef{Digest: "sha256:zz"}),
		"unknown verify":  {Path: "a", Shared: &pb.SharedPath{Root: "lab", Path: "f"}, Verify: 9},
		"full no digest":  {Path: "a", Shared: &pb.SharedPath{Root: "lab", Path: "f"}, Verify: pb.VerifyPolicy_VERIFY_FULL},
		"verify no share": {Path: "a", Blob: ref, Verify: pb.VerifyPolicy_VERIFY_STAT},
	}
	for name, in := range bad {
		err := e.trySubmit(func(s *pb.JobSpec) { s.Inputs = []*pb.InputFile{in} })
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: err = %v, want InvalidArgument", name, err)
		}
	}
	// duplicate guest paths and file/dir conflicts are caught for shared inputs too
	err := e.trySubmit(func(s *pb.JobSpec) {
		s.Inputs = []*pb.InputFile{sharedInput("a", "lab", "f", nil), sharedInput("a", "lab", "g", nil)}
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("duplicate: %v", err)
	}
	// good ones: shared-only without any blob, with a never-uploaded blob ref, and ordinary blob inputs
	for name, in := range map[string]*pb.InputFile{
		"shared only":     sharedInput("a", "lab-nfs_1.x", "dir/f.bin", nil),
		"shared + not up": sharedInput("a", "lab", "f", ref),
		"shared+stat":     {Path: "a", Shared: &pb.SharedPath{Root: "lab", Path: "f"}, Verify: pb.VerifyPolicy_VERIFY_NONE},
		"blob only":       {Path: "a", Blob: e.putBlob([]byte("data"))},
	} {
		if err := e.trySubmit(func(s *pb.JobSpec) { s.Inputs = []*pb.InputFile{in} }); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	// a stored blob still gets its size checked even when a share is present
	stored := e.putBlob([]byte("data"))
	err = e.trySubmit(func(s *pb.JobSpec) {
		s.Inputs = []*pb.InputFile{sharedInput("a", "lab", "f", &pb.BlobRef{Digest: stored.Digest, Size: 99})}
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("size mismatch: %v", err)
	}
	// but a blob-only input must still exist on the server
	err = e.trySubmit(func(s *pb.JobSpec) { s.Inputs = []*pb.InputFile{{Path: "a", Blob: ref}} })
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("missing blob: %v", err)
	}
}

func TestSchedulingByShareCapability(t *testing.T) {
	e := newEnv(t, nil)
	plain := e.connect("plain", nil, nil)
	// shared-only job (no blob uploaded): needs a worker with the root
	id := e.submit(func(s *pb.JobSpec) { s.Inputs = []*pb.InputFile{sharedInput("a", "lab", "f", nil)} })
	plain.expectNothing(80 * time.Millisecond)
	info := e.get(id)
	if info.Status != pb.JobStatus_QUEUED || !strings.Contains(info.QueueReason, "lab") || !strings.Contains(info.QueueReason, "1 connected") {
		t.Fatalf("queue reason: %+v", info)
	}
	other := e.connect("other", withShares("elsewhere"), nil)
	other.expectNothing(80 * time.Millisecond)
	withLab := e.connect("withlab", withShares("elsewhere", "lab"), nil)
	if o := withLab.offer(); o.JobId != id {
		t.Fatalf("offered %s", o.JobId)
	}
	if r := e.get(id).QueueReason; r != "" {
		t.Errorf("reason after offer: %q", r)
	}
	// needing two roots requires both on one worker
	id2 := e.submit(func(s *pb.JobSpec) {
		s.Inputs = []*pb.InputFile{sharedInput("a", "lab", "f", nil), sharedInput("b", "scratch", "g", nil)}
	})
	e.waitStatus(id2, pb.JobStatus_QUEUED)
	plain.expectNothing(50 * time.Millisecond)
	withLab.status(nil) // (slot is still taken by the first job; nothing may be offered)
	withLab.expectNothing(50 * time.Millisecond)
	both := e.connect("both", withShares("lab", "scratch"), nil)
	if o := both.offer(); o.JobId != id2 {
		t.Fatalf("offered %s", o.JobId)
	}
}

func TestShareFallbackJobRunsAnywhereButPrefersShareWorkers(t *testing.T) {
	e := newEnv(t, nil)
	blob := e.putBlob([]byte("uploaded too"))
	mod := func(s *pb.JobSpec) { s.Inputs = []*pb.InputFile{sharedInput("a", "lab", "f", blob)} }
	// no worker has the share, but the blob is on the server: it can be streamed anywhere
	plain := e.connect("plain", nil, nil)
	id := e.submit(mod)
	if o := plain.offer(); o.JobId != id {
		t.Fatal("not offered to the plain worker")
	}
	if r := e.get(id).QueueReason; r != "" {
		t.Errorf("queue reason for a streamable job: %q", r)
	}
}

func TestPrefersWorkerWithShare(t *testing.T) {
	e := newEnv(t, nil)
	blob := e.putBlob([]byte("uploaded too"))
	// "plain" would win on every other criterion (name sorts first, same memory, CPU-only both)
	plain := e.connect("a-plain", nil, nil)
	shared := e.connect("z-shared", withShares("lab"), nil)
	id := e.submit(func(s *pb.JobSpec) { s.Inputs = []*pb.InputFile{sharedInput("a", "lab", "f", blob)} })
	if o := shared.offer(); o.JobId != id {
		t.Fatal("wrong job")
	}
	plain.expectNothing(50 * time.Millisecond)
}

func TestSharedOnlyJobSurvivesRestartAndKeepsFallbackBlobs(t *testing.T) {
	e := newEnv(t, nil)
	blob := e.putBlob([]byte("fallback bytes"))
	id := e.submit(func(s *pb.JobSpec) {
		s.Inputs = []*pb.InputFile{sharedInput("a", "lab", "f", blob), sharedInput("b", "lab", "g", nil)}
	})
	e.restart()
	info := e.get(id)
	if info.Spec.Inputs[0].Shared.Root != "lab" || info.Spec.Inputs[1].Blob != nil || info.Status != pb.JobStatus_QUEUED {
		t.Fatalf("after restart: %+v", info)
	}
	if !strings.Contains(info.QueueReason, "no worker is connected") {
		t.Errorf("reason: %q", info.QueueReason)
	}
	// Blob GC: a long-idle blob referenced only as a fallback by a live job must survive.
	e.advance(30 * 24 * time.Hour)
	e.srv.retain()
	if !e.srv.store.Has(blob.Digest) {
		t.Fatal("fallback blob was garbage-collected while its job is retained")
	}
	// the unreferenced one goes
	other := e.putBlob([]byte("unreferenced"))
	e.advance(30 * 24 * time.Hour)
	e.srv.retain()
	if e.srv.store.Has(other.Digest) {
		t.Error("unreferenced blob survived GC")
	}
	if !e.srv.store.Has(blob.Digest) {
		t.Fatal("fallback blob lost")
	}
}

var _ = blobs.Prefix
