package client

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/prototext"

	"gpurun/internal/blobs"
	"gpurun/internal/pb"
)

// shareDir makes a share directory holding files (rel -> content), aged so the verification
// index trusts them (see shares.RacyWindow).
func shareDir(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	old := time.Now().Add(-time.Hour)
	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		os.Chtimes(p, old, old)
	}
	return root
}

func ref(content string) *pb.BlobRef {
	return &pb.BlobRef{Digest: blobs.DigestBytes([]byte(content)), Size: uint64(len(content))}
}

// sharedSpec is a job (the "basic" guest reads /in/x) whose input x lives on share "lab".
func sharedSpec(f *fakeServer, t *testing.T, blob *pb.BlobRef, verify pb.VerifyPolicy, rel string) *pb.JobSpec {
	return f.spec(t, []string{"basic"}, nil, func(s *pb.JobSpec) {
		s.Inputs = []*pb.InputFile{{Path: "x", Blob: blob, Shared: &pb.SharedPath{Root: "lab", Path: rel}, Verify: verify}}
	})
}

// inputEvents returns the input_source events the server saw for a job.
func inputEvents(t *testing.T, ss *srvSession, id string) []map[string]any {
	t.Helper()
	var out []map[string]any
	eventually(t, 10*time.Second, "input_source event for "+id, func() bool {
		_, parsed := ss.events(id)
		out = nil
		for _, m := range parsed {
			if m["type"] == "input_source" {
				out = append(out, m)
			}
		}
		return len(out) > 0
	})
	return out
}

func runOK(t *testing.T, ss *srvSession, id string, spec *pb.JobSpec) *pb.JobResult {
	t.Helper()
	ss.offer(id, 1, spec)
	if a := ss.waitAck(t, id); !a.Accepted {
		t.Fatalf("%s rejected: %+v", id, a)
	}
	return ss.waitResult(t, id)
}

func TestSharedInputNoBlobTransfer(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	root := shareDir(t, map[string]string{"data/in.txt": "shared input\n"})
	w := startWorker(t, f, func(c *Config) { c.Shares = map[string]string{"lab": root} })
	ss := f.waitSession(t)

	// Hello announces logical names only, never a host path.
	if got := ss.hello.Caps.Shares; len(got) != 1 || !got["lab"] {
		t.Fatalf("caps.shares = %v", got)
	}
	if strings.Contains(prototext.Format(ss.hello), root) || strings.Contains(prototext.Format(ss.hello), filepath.Base(root)) {
		t.Errorf("hello leaks the local share path:\n%s", prototext.Format(ss.hello))
	}

	// Shared-only: the blob ref (digest+size) is for integrity; it was never uploaded.
	blob := ref("shared input\n")
	if f.store.Has(blob.Digest) {
		t.Fatal("test setup: blob must not be on the server")
	}
	spec := sharedSpec(f, t, blob, pb.VerifyPolicy_VERIFY_AUTO, "data/in.txt")
	pkgGets := f.getCount(spec.Package.Digest)
	res := runOK(t, ss, "sh1", spec)
	if res.Reason != "ok" || res.ExitCode != 0 {
		t.Fatalf("result: %+v", res)
	}
	if got := readServerBlob(t, f, outputsByPath(res)["y"]); got != "SHARED INPUT\n" {
		t.Errorf("guest read %q through the share", got)
	}
	if n := f.getCount(blob.Digest); n != 0 {
		t.Errorf("Blobs.Get called %d times for the shared input", n)
	}
	if n := f.getCount(spec.Package.Digest) - pkgGets; n != 1 {
		t.Errorf("package fetched %d times", n)
	}
	evs := inputEvents(t, ss, "sh1")
	if len(evs) != 1 || evs[0]["source"] != "shared" || evs[0]["path"] != "x" || evs[0]["verify"] != "hash" ||
		evs[0]["staged"] != "symlink" || evs[0]["bytes"].(float64) != 13 || evs[0]["share"] != "lab:data/in.txt" {
		t.Fatalf("input_source events: %v", evs)
	}
	// Nothing was written into the share and the worker's cache did not take a copy.
	ents, _ := os.ReadDir(root)
	if len(ents) != 1 {
		t.Errorf("share modified: %v", ents)
	}

	// Second use: AUTO skips the hash (index hit) and still never touches Blobs.Get.
	res = runOK(t, ss, "sh2", spec)
	if res.Reason != "ok" {
		t.Fatalf("result: %+v", res)
	}
	evs = inputEvents(t, ss, "sh2")
	if evs[0]["source"] != "shared" || evs[0]["verify"] != "index" || evs[0]["bytes"].(float64) != 0 {
		t.Fatalf("second use: %v", evs)
	}
	if f.getCount(blob.Digest) != 0 {
		t.Error("Blobs.Get for the shared input on the second job")
	}
	// The index survives a worker restart.
	w.stop()
	w2 := startWorker(t, f, func(c *Config) { c.WorkDir = w.dir; c.Shares = map[string]string{"lab": root} })
	_ = w2
	ss2 := f.waitSession(t)
	if r := runOK(t, ss2, "sh3", spec); r.Reason != "ok" {
		t.Fatalf("result: %+v", r)
	}
	if evs := inputEvents(t, ss2, "sh3"); evs[0]["verify"] != "index" {
		t.Errorf("after restart: %v", evs)
	}
}

func TestStreamThenCacheZeroGets(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	startWorker(t, f, nil)
	ss := f.waitSession(t)
	spec := f.spec(t, []string{"basic"}, map[string]string{"x": "streamed input\n"}, nil)
	d := spec.Inputs[0].Blob.Digest

	if r := runOK(t, ss, "st1", spec); r.Reason != "ok" {
		t.Fatalf("result: %+v", r)
	}
	if n := f.getCount(d); n != 1 {
		t.Fatalf("first job: %d Gets for the input, want 1", n)
	}
	evs := inputEvents(t, ss, "st1")
	if evs[0]["source"] != "stream" || evs[0]["bytes"].(float64) != 15 || evs[0]["staged"] != "link" {
		t.Fatalf("first job events: %v", evs)
	}
	// A second job (a different submitter's, say) with the same content: from the cache, no Get at all.
	spec2 := f.spec(t, []string{"basic"}, map[string]string{"x": "streamed input\n"}, func(s *pb.JobSpec) { s.Submitter = "someone-else" })
	before := f.getCount("")
	if r := runOK(t, ss, "st2", spec2); r.Reason != "ok" {
		t.Fatalf("result: %+v", r)
	}
	if n := f.getCount(""); n != before {
		t.Errorf("second job made %d Blobs.Get calls, want 0", n-before)
	}
	evs = inputEvents(t, ss, "st2")
	if evs[0]["source"] != "cache" || evs[0]["bytes"].(float64) != 0 {
		t.Fatalf("second job events: %v", evs)
	}
}

func TestNegotiationOrder(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	content := "negotiated\n"
	root := shareDir(t, map[string]string{"f": content})
	startWorker(t, f, func(c *Config) { c.Shares = map[string]string{"lab": root} })
	ss := f.waitSession(t)
	blobRef := ref(content)
	// the blob is ALSO uploaded: fallback available
	d, n, _ := f.store.Put(strings.NewReader(content))
	if d != blobRef.Digest || int(blobRef.Size) != int(n) {
		t.Fatal("setup")
	}
	spec := sharedSpec(f, t, blobRef, pb.VerifyPolicy_VERIFY_AUTO, "f")

	// 1. not cached, share OK -> shared (no Get)
	runOK(t, ss, "n1", spec)
	if e := inputEvents(t, ss, "n1")[0]; e["source"] != "shared" {
		t.Fatalf("n1: %v", e)
	}
	if f.getCount(blobRef.Digest) != 0 {
		t.Fatal("n1 streamed")
	}
	// 2. share file replaced by different content (same size) -> verification fails -> stream fallback
	p := filepath.Join(root, "f")
	os.WriteFile(p, []byte("NEGOTIATED\n"), 0o644)
	old := time.Now().Add(-30 * time.Minute)
	os.Chtimes(p, old, old)
	res := runOK(t, ss, "n2", spec)
	if res.Reason != "ok" {
		t.Fatalf("n2: %+v", res)
	}
	e := inputEvents(t, ss, "n2")[0]
	if e["source"] != "stream" || !strings.Contains(fmt.Sprint(e["fallback_reason"]), "does not match") {
		t.Fatalf("n2 event: %v", e)
	}
	if got := readServerBlob(t, f, outputsByPath(res)["y"]); got != "NEGOTIATED\n" {
		t.Errorf("guest must see the verified blob bytes, got %q", got)
	}
	if f.getCount(blobRef.Digest) != 1 {
		t.Fatalf("n2 gets = %d", f.getCount(blobRef.Digest))
	}
	// 3. now the blob is in the worker cache: cache beats the (now fine again) share
	os.WriteFile(p, []byte(content), 0o644)
	os.Chtimes(p, old, old)
	runOK(t, ss, "n3", spec)
	if e := inputEvents(t, ss, "n3")[0]; e["source"] != "cache" {
		t.Fatalf("n3: %v", e)
	}
	// 4. share file missing, blob cached -> still cache; evict nothing. A fresh blob (not cached)
	// with a missing share file falls back to the server copy.
	os.Remove(p)
	content2 := "second file\n"
	d2, _, _ := f.store.Put(strings.NewReader(content2))
	spec2 := sharedSpec(f, t, ref(content2), pb.VerifyPolicy_VERIFY_AUTO, "gone")
	if d2 != spec2.Inputs[0].Blob.Digest {
		t.Fatal("setup")
	}
	res = runOK(t, ss, "n4", spec2)
	e = inputEvents(t, ss, "n4")[0]
	if res.Reason != "ok" || e["source"] != "stream" || !strings.Contains(fmt.Sprint(e["fallback_reason"]), "no such file") {
		t.Fatalf("n4: %+v %v", res, e)
	}
	if strings.Contains(fmt.Sprint(e), root) {
		t.Errorf("event leaks the host path: %v", e)
	}
}

func TestWorkerWithoutShareFallsBackToStream(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	startWorker(t, f, nil) // no --share
	ss := f.waitSession(t)
	if len(ss.hello.Caps.Shares) != 0 {
		t.Fatalf("caps.shares = %v", ss.hello.Caps.Shares)
	}
	content := "only via blob\n"
	f.store.Put(strings.NewReader(content))
	res := runOK(t, ss, "w1", sharedSpec(f, t, ref(content), pb.VerifyPolicy_VERIFY_AUTO, "f"))
	if res.Reason != "ok" {
		t.Fatalf("%+v", res)
	}
	e := inputEvents(t, ss, "w1")[0]
	if e["source"] != "stream" || !strings.Contains(fmt.Sprint(e["fallback_reason"]), "not configured") {
		t.Fatalf("%v", e)
	}
}

func TestSharedOnlyFailures(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	outside := shareDir(t, map[string]string{"secret": "top secret"})
	root := shareDir(t, map[string]string{"ok": "fine", "dir/f": "x"})
	os.Symlink(filepath.Join(outside, "secret"), filepath.Join(root, "esc"))
	os.Symlink(outside, filepath.Join(root, "escdir"))
	startWorker(t, f, func(c *Config) { c.Shares = map[string]string{"lab": root} })
	ss := f.waitSession(t)

	// a worker without the share rejects a shared-only job at the offer
	spec := sharedSpec(f, t, nil, pb.VerifyPolicy_VERIFY_STAT, "ok")
	spec.Inputs[0].Shared.Root = "other"
	ss.offer("r1", 1, spec)
	if a := ss.waitAck(t, "r1"); a.Accepted || !strings.Contains(a.Reason, `share "other"`) {
		t.Errorf("ack: %+v", a)
	}
	// malformed locators are rejected like paths
	for i, rel := range []string{"../x", "/etc/passwd", "a\x00b", `a\b`, "a//b", "./a"} {
		spec := sharedSpec(f, t, nil, pb.VerifyPolicy_VERIFY_NONE, rel)
		id := fmt.Sprintf("bad%d", i)
		ss.offer(id, 1, spec)
		if a := ss.waitAck(t, id); a.Accepted || !strings.Contains(a.Reason, "shared path") {
			t.Errorf("%q: ack %+v", rel, a)
		}
	}
	spec = sharedSpec(f, t, nil, pb.VerifyPolicy_VERIFY_FULL, "ok")
	ss.offer("full", 1, spec)
	if a := ss.waitAck(t, "full"); a.Accepted || !strings.Contains(a.Reason, "needs a digest") {
		t.Errorf("verify=full without digest: %+v", a)
	}
	// accepted, but unusable and without a fallback blob: clear host_error, nothing leaks
	for id, rel := range map[string]string{"missing": "nope", "escape": "esc", "escdir": "escdir/secret", "isdir": "dir"} {
		res := runOK(t, ss, id, sharedSpec(f, t, nil, pb.VerifyPolicy_VERIFY_STAT, rel))
		if res.Reason != "host_error" || !strings.Contains(res.Error, "no uploaded blob to fall back to") ||
			!strings.Contains(res.Error, "lab:"+rel) {
			t.Errorf("%s: %+v", id, res)
		}
		if strings.Contains(res.Error, root) || strings.Contains(res.Error, outside) {
			t.Errorf("%s: error leaks a host path: %s", id, res.Error)
		}
	}
	if !strings.Contains(runOK(t, ss, "esc2", sharedSpec(f, t, nil, pb.VerifyPolicy_VERIFY_NONE, "esc")).Error, "escapes the share root") {
		t.Error("escape error text")
	}
	// the secret never reached the server
	if f.store.Has(blobs.DigestBytes([]byte("top secret"))) {
		t.Error("the file outside the share reached the server")
	}
	// A wrong size or digest with a blob that was never uploaded: nothing to fall back to either
	bad := ref("fine")
	bad.Digest = blobs.DigestBytes([]byte("other"))
	res := runOK(t, ss, "badsum", sharedSpec(f, t, bad, pb.VerifyPolicy_VERIFY_AUTO, "ok"))
	if res.Reason != "host_error" || !strings.Contains(res.Error, "blob is not on the server") {
		t.Errorf("badsum: %+v", res)
	}
}

func TestSharedInputVerifyStatAndNoneNeedNoDigest(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	root := shareDir(t, map[string]string{"x": "no digest known\n"})
	startWorker(t, f, func(c *Config) { c.Shares = map[string]string{"lab": root} })
	ss := f.waitSession(t)
	for i, pol := range []pb.VerifyPolicy{pb.VerifyPolicy_VERIFY_AUTO, pb.VerifyPolicy_VERIFY_STAT, pb.VerifyPolicy_VERIFY_NONE} {
		id := fmt.Sprintf("nd%d", i)
		res := runOK(t, ss, id, sharedSpec(f, t, nil, pol, "x"))
		if res.Reason != "ok" {
			t.Fatalf("%s: %+v", id, res)
		}
		e := inputEvents(t, ss, id)[0]
		want := map[pb.VerifyPolicy]string{pb.VerifyPolicy_VERIFY_AUTO: "stat", pb.VerifyPolicy_VERIFY_STAT: "stat", pb.VerifyPolicy_VERIFY_NONE: "none"}[pol]
		if e["source"] != "shared" || e["verify"] != want || e["bytes"].(float64) != 0 {
			t.Errorf("%s: %v", id, e)
		}
	}
	if f.getCount("") > 3 { // only the package, per job (cached after the first)
		t.Errorf("gets: %d", f.getCount(""))
	}
}

func TestVerifyFullAlwaysHashes(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	root := shareDir(t, map[string]string{"x": "full check\n"})
	startWorker(t, f, func(c *Config) { c.Shares = map[string]string{"lab": root} })
	ss := f.waitSession(t)
	spec := sharedSpec(f, t, ref("full check\n"), pb.VerifyPolicy_VERIFY_FULL, "x")
	for _, id := range []string{"f1", "f2"} {
		runOK(t, ss, id, spec)
		if e := inputEvents(t, ss, id)[0]; e["verify"] != "hash" || e["bytes"].(float64) != 11 {
			t.Errorf("%s: %v", id, e)
		}
	}
}
