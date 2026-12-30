package client

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"gpurun/internal/blobs"
	"gpurun/internal/ckpt"
	"gpurun/internal/pb"
	"gpurun/internal/pkg"
)

var _ unsafe.Pointer

func (s *srvSession) pauseJob(id string, attempt, timeoutS uint32) {
	s.send(&pb.ServerMessage{Msg: &pb.ServerMessage_PauseJob{PauseJob: &pb.PauseJob{JobId: id, Attempt: attempt, TimeoutS: timeoutS}}})
}

func (s *srvSession) resumeJob(id string, attempt uint32) {
	s.send(&pb.ServerMessage{Msg: &pb.ServerMessage_ResumeJob{ResumeJob: &pb.ResumeJob{JobId: id, Attempt: attempt}}})
}

func (s *srvSession) checkpointReq(id string, attempt uint32, req string) {
	s.send(&pb.ServerMessage{Msg: &pb.ServerMessage_CheckpointRequest{CheckpointRequest: &pb.CheckpointRequest{JobId: id, Attempt: attempt, RequestId: req}}})
}

func (s *srvSession) jobStates(id string) []*pb.JobState {
	var out []*pb.JobState
	for _, m := range s.filter(func(m *pb.WorkerMessage) bool { return m.GetJobState().GetJobId() == id }) {
		out = append(out, m.GetJobState())
	}
	return out
}

func TestPauseResumeReportsStatesAndCancelWorksWhilePaused(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	startWorker(t, f, nil)
	ss := f.waitSession(t)
	ss.offer("p1", 1, f.spec(t, []string{"sleep", "60000"}, nil, nil))
	ss.waitPhase(t, "p1", pb.JobPhase_PHASE_RUNNING)
	ss.wait(t, "guest output", func(m *pb.WorkerMessage) bool {
		return m.GetEvent() != nil && strings.Contains(string(m.GetEvent().Json), "sleeping")
	})

	ss.pauseJob("p1", 1, 0)
	ss.waitPhase(t, "p1", pb.JobPhase_PHASE_PAUSED)
	// the pause shows in the run log
	eventually(t, 10*time.Second, "pause events", func() bool {
		_, evs := ss.events("p1")
		n := 0
		for _, e := range evs {
			if e["type"] == "pause_requested" || e["type"] == "paused" {
				n++
			}
		}
		return n == 2
	})
	ss.resumeJob("p1", 1)
	// RUNNING again (the second RUNNING state message after staging's)
	eventually(t, 10*time.Second, "running after resume", func() bool {
		sts := ss.jobStates("p1")
		return len(sts) > 0 && sts[len(sts)-1].Phase == pb.JobPhase_PHASE_RUNNING && containsPhase(sts, pb.JobPhase_PHASE_PAUSED)
	})
	_, evs := ss.events("p1")
	var resumed bool
	for _, e := range evs {
		resumed = resumed || e["type"] == "resumed"
	}
	if !resumed {
		t.Error("no resumed event")
	}

	// cancel while paused: the blocked guest must be released
	ss.pauseJob("p1", 1, 0)
	eventually(t, 10*time.Second, "paused again", func() bool {
		sts := ss.jobStates("p1")
		return sts[len(sts)-1].Phase == pb.JobPhase_PHASE_PAUSED
	})
	start := time.Now()
	ss.cancelJob("p1", 1)
	res := ss.waitResult(t, "p1")
	if res.Reason != "canceled" {
		t.Errorf("result %+v", res)
	}
	if time.Since(start) > 10*time.Second {
		t.Errorf("cancel of a paused job took %v", time.Since(start))
	}
}

func containsPhase(sts []*pb.JobState, p pb.JobPhase) bool {
	for _, s := range sts {
		if s.Phase == p {
			return true
		}
	}
	return false
}

// A guest that is stuck in CPU code cannot be paused: after the timeout the worker abandons the
// pause, says why, and the job keeps running.
func TestPauseTimeoutOnCPUBoundGuest(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	startWorker(t, f, nil)
	ss := f.waitSession(t)
	ss.offer("cpu1", 1, f.spec(t, []string{"spin"}, nil, nil))
	ss.waitPhase(t, "cpu1", pb.JobPhase_PHASE_RUNNING)
	ss.wait(t, "guest running", func(m *pb.WorkerMessage) bool {
		return m.GetEvent() != nil && strings.Contains(string(m.GetEvent().Json), "spinning")
	})
	ss.pauseJob("cpu1", 1, 1)
	ss.waitPhase(t, "cpu1", pb.JobPhase_PHASE_PAUSING)
	m := ss.wait(t, "abandoned pause", func(m *pb.WorkerMessage) bool {
		st := m.GetJobState()
		return st.GetJobId() == "cpu1" && st.GetPhase() == pb.JobPhase_PHASE_RUNNING && st.GetNote() != ""
	})
	if note := m.GetJobState().GetNote(); !strings.Contains(note, "CPU-bound guest cannot be paused") {
		t.Errorf("note %q", note)
	}
	_, evs := ss.events("cpu1")
	found := false
	for _, e := range evs {
		found = found || e["type"] == "pause_failed"
	}
	if !found {
		t.Error("no pause_failed event")
	}
	ss.cancelJob("cpu1", 1)
	ss.waitResult(t, "cpu1")
}

func TestCheckpointRequestOnUnsupportedPackageIsRefused(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	startWorker(t, f, nil)
	ss := f.waitSession(t)
	ss.offer("u1", 1, f.spec(t, []string{"sleep", "60000"}, nil, nil))
	ss.waitPhase(t, "u1", pb.JobPhase_PHASE_RUNNING)
	ss.wait(t, "guest output", func(m *pb.WorkerMessage) bool {
		return m.GetEvent() != nil && strings.Contains(string(m.GetEvent().Json), "sleeping")
	})
	ss.checkpointReq("u1", 1, "req-9")
	m := ss.wait(t, "refusal", func(m *pb.WorkerMessage) bool { return m.GetCheckpointCommitted().GetError() != "" })
	cc := m.GetCheckpointCommitted()
	if !strings.Contains(cc.Error, "does not support checkpoints") || len(cc.RequestIds) != 1 || cc.RequestIds[0] != "req-9" || cc.Checkpoint != nil {
		t.Errorf("%+v", cc)
	}
	ss.cancelJob("u1", 1)
	ss.waitResult(t, "u1")
}

// ---------- a checkpoint-capable guest ----------

const ckptGuestSrc = `package main

import (
	"fmt"
	"os"
	"strings"
	"unsafe"
)

//go:wasmimport gpu heartbeat
func heartbeat(step, total int64) uint32

//go:wasmimport gpu checkpoint_commit
func checkpointCommit(step int64, meta unsafe.Pointer, n uint32) uint32

func main() {
	spec, _ := os.ReadFile("/job/spec.json")
	prev, err := os.ReadFile("/ckpt/state")
	if err == nil {
		fmt.Println("restored", string(prev))
	} else {
		fmt.Println("fresh")
	}
	fmt.Println("resume-doc", strings.Contains(string(spec), "\"resume\""))
	heartbeat(1, 1)
	n := 0
	if len(os.Args) > 1 {
		fmt.Sscanf(os.Args[1], "%d", &n)
	}
	os.WriteFile("/ckpt/state", []byte(fmt.Sprintf("state-%d", n)), 0o644)
	os.MkdirAll("/ckpt/sub", 0o755)
	os.WriteFile("/ckpt/sub/more", []byte("more"), 0o644)
	meta := []byte("{\"n\":" + fmt.Sprint(n) + "}")
	rc := checkpointCommit(int64(n), unsafe.Pointer(&meta[0]), uint32(len(meta)))
	fmt.Println("commit", rc)
}
`

var (
	ckptGuestOnce sync.Once
	ckptGuestTar  []byte
	ckptGuestErr  string
)

func ckptGuestPackage(t testing.TB) []byte {
	t.Helper()
	ckptGuestOnce.Do(func() {
		work, err := os.MkdirTemp("", "ckptguest")
		if err != nil {
			ckptGuestErr = err.Error()
			return
		}
		defer os.RemoveAll(work)
		src, pk := filepath.Join(work, "src"), filepath.Join(work, "pkg")
		os.MkdirAll(src, 0o755)
		os.MkdirAll(pk, 0o755)
		os.WriteFile(filepath.Join(src, "main.go"), []byte(ckptGuestSrc), 0o644)
		os.WriteFile(filepath.Join(pk, "manifest.json"), []byte(`{"name":"cg","entry":"main.wasm","checkpoint":{"supported":true}}`), 0o644)
		cmd := exec.Command("go", "build", "-o", filepath.Join(pk, "main.wasm"), "main.go")
		cmd.Dir = src
		cache := os.Getenv("GOCACHE")
		if cache == "" {
			cache = filepath.Join(os.TempDir(), "gocache")
		}
		cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "CGO_ENABLED=0", "GOCACHE="+cache)
		if out, err := cmd.CombinedOutput(); err != nil {
			ckptGuestErr = fmt.Sprintf("cannot build wasip1 guest: %v\n%s", err, out)
			return
		}
		tarPath := filepath.Join(work, "p.tar")
		if err := pkg.Pack(pk, tarPath); err != nil {
			ckptGuestErr = err.Error()
			return
		}
		ckptGuestTar, _ = os.ReadFile(tarPath)
	})
	if ckptGuestErr != "" {
		t.Skip(ckptGuestErr)
	}
	return ckptGuestTar
}

func (f *fakeServer) ckptSpec(t *testing.T, args []string) *pb.JobSpec {
	t.Helper()
	pd, n, err := f.store.Put(bytes.NewReader(ckptGuestPackage(t)))
	if err != nil {
		t.Fatal(err)
	}
	// no GPU slot: the guest's gpu module is a device-less one because the package declares checkpoint support
	return &pb.JobSpec{Name: "ck", Package: &pb.BlobRef{Digest: pd, Size: uint64(n)}, Args: args, Checkpoint: &pb.CheckpointSpec{Supported: true}}
}

// The worker commits the guest's /ckpt, uploads the blobs and reports it; the next attempt, given
// the checkpoint as resume_from, finds /ckpt restored and /job/spec.json "resume" set.
func TestCheckpointCommitUploadAndResume(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	startWorker(t, f, func(c *Config) { c.NoGPU = true })
	ss := f.waitSession(t)

	ss.offer("k1", 1, f.ckptSpec(t, []string{"7"}))
	res := ss.waitResult(t, "k1")
	if res.Reason != "ok" {
		t.Fatalf("result %+v", res)
	}
	m := ss.wait(t, "checkpoint report", func(m *pb.WorkerMessage) bool { return m.GetCheckpointCommitted().GetCheckpoint() != nil })
	ref := m.GetCheckpointCommitted().Checkpoint
	if ref.Seq != 1 || ref.Step != 7 || string(ref.Meta) != `{"n":7}` || ref.JobId != "k1" || ref.Attempt != 1 || len(ref.Files) != 2 {
		t.Fatalf("ref %+v", ref)
	}
	if err := ckpt.ValidateRef(ref); err != nil {
		t.Fatal(err)
	}
	// "already uploaded": every blob of the checkpoint is in the server's store when it is reported
	for _, d := range ckpt.AllDigests(ref) {
		if !f.store.Has(d) {
			t.Errorf("blob %s was reported but not uploaded", d)
		}
	}
	_, evs := ss.events("k1")
	var begin, commit, resumeFrom int
	for _, e := range evs {
		switch e["type"] {
		case "checkpoint_begin":
			begin++
		case "checkpoint_commit":
			commit++
			if e["checkpoint_seq"].(float64) != 1 || e["bytes"].(float64) != float64(ref.TotalSize) {
				t.Errorf("checkpoint_commit %v", e)
			}
		case "resume_from":
			resumeFrom++
		}
	}
	if begin != 1 || commit != 1 || resumeFrom != 0 {
		t.Errorf("events begin=%d commit=%d resume_from=%d", begin, commit, resumeFrom)
	}

	// The next attempt resumes from it.
	spec := f.ckptSpec(t, []string{"9"})
	offer := &pb.JobOffer{JobId: "k1", Attempt: 2, Spec: spec, ResumeFrom: ref}
	ss.send(&pb.ServerMessage{Msg: &pb.ServerMessage_Offer{Offer: offer}})
	res2 := ss.waitResult(t, "k1")
	_ = res2
	eventually(t, 20*time.Second, "second result", func() bool {
		return len(ss.filter(func(m *pb.WorkerMessage) bool { return m.GetResult().GetJobId() == "k1" && m.GetResult().Attempt == 2 })) > 0
	})
	_, evs = ss.events("k1")
	var out string
	for _, e := range evs {
		if e["type"] == "guest_output" {
			out += e["line"].(string) + "\n"
		}
		if e["type"] == "resume_from" && (e["checkpoint_seq"].(float64) != 1 || e["step"].(float64) != 7) {
			t.Errorf("resume_from %v", e)
		}
	}
	if !strings.Contains(out, "restored state-7") || !strings.Contains(out, "resume-doc true") {
		t.Errorf("attempt 2 did not see the restored /ckpt and the resume doc:\n%s", out)
	}
	// its own checkpoint continues the numbering
	eventually(t, 20*time.Second, "checkpoint 2", func() bool {
		for _, m := range ss.filter(func(m *pb.WorkerMessage) bool { return m.GetCheckpointCommitted().GetCheckpoint() != nil }) {
			if c := m.GetCheckpointCommitted().Checkpoint; c.Attempt == 2 && c.Seq == 2 && c.Step == 9 {
				return true
			}
		}
		return false
	})
}

func TestResumeFromRejectsBadCheckpoint(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	startWorker(t, f, func(c *Config) { c.NoGPU = true })
	ss := f.waitSession(t)
	bad := &pb.CheckpointRef{CheckpointId: "x", Manifest: &pb.BlobRef{Digest: blobs.DigestBytes([]byte("m"))},
		Files: []*pb.OutputFile{{Path: "../escape", Blob: &pb.BlobRef{Digest: blobs.DigestBytes([]byte("a")), Size: 1}}}, TotalSize: 1}
	ss.send(&pb.ServerMessage{Msg: &pb.ServerMessage_Offer{Offer: &pb.JobOffer{JobId: "b1", Attempt: 1, Spec: f.ckptSpec(t, nil), ResumeFrom: bad}}})
	if a := ss.waitAck(t, "b1"); a.Accepted || !strings.Contains(a.Reason, "resume_from") {
		t.Errorf("ack %+v", a)
	}
}
