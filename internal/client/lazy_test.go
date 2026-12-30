package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"gpurun/internal/blobs"
	"gpurun/internal/blockcache"
	"gpurun/internal/pb"
)

const mib = 1 << 20

func patByte(i uint64) byte { return byte(i*131 + (i>>8)*7 + (i>>20)*13) }

func patBytes(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = patByte(uint64(i))
	}
	return b
}

// lazyBlob stores `size` bytes of position-dependent content on the fake server.
func lazyBlob(t *testing.T, f *fakeServer, size int) *pb.BlobRef {
	t.Helper()
	d, n, err := f.store.Put(bytes.NewReader(patBytes(size)))
	if err != nil {
		t.Fatal(err)
	}
	return &pb.BlobRef{Digest: d, Size: uint64(n)}
}

// lazySpec is a job whose guest reads the given ranges ("off:len") of the lazy input /in/big.
func lazySpec(t *testing.T, f *fakeServer, blob *pb.BlobRef, mode pb.LazyMode, guestMode string, ranges ...string) *pb.JobSpec {
	args := []string{guestMode, "0"}
	for _, r := range ranges {
		args = append(args, "/in/big@"+r)
	}
	return f.spec(t, args, nil, func(s *pb.JobSpec) {
		s.Inputs = []*pb.InputFile{{Path: "big", Blob: blob, Lazy: mode}}
	})
}

// lazyWorker starts a worker with 1 MiB blocks, no read-ahead (deterministic) and a short retry budget.
func lazyWorker(t *testing.T, f *fakeServer, mut func(*Config)) *testWorker {
	return startWorker(t, f, func(c *Config) {
		c.LazyBlockSize = mib
		c.LazyReadAhead = -1
		c.LazyRetryMin, c.LazyRetryMax, c.LazyMaxFails = 5*time.Millisecond, 20*time.Millisecond, 4
		if mut != nil {
			mut(c)
		}
	})
}

func eventsOfType(ss *srvSession, id, typ string) []map[string]any {
	var out []map[string]any
	_, parsed := ss.events(id)
	for _, m := range parsed {
		if m["type"] == typ {
			out = append(out, m)
		}
	}
	return out
}

func indexOfType(ss *srvSession, id, typ string) int {
	_, parsed := ss.events(id)
	for i, m := range parsed {
		if m["type"] == typ {
			return i
		}
	}
	return -1
}

func lazyOutput(t *testing.T, f *fakeServer, res *pb.JobResult) string {
	t.Helper()
	d, ok := outputsByPath(res)["lazy.txt"]
	if !ok {
		t.Fatalf("no lazy.txt output (reason %s: %s)", res.Reason, res.Error)
	}
	return readServerBlob(t, f, d)
}

func blobFiles(dir, digest string) []string {
	m, _ := filepath.Glob(filepath.Join(dir, "blobs", "sha256", "*", digest[len(blobs.Prefix):]))
	return m
}

// The job starts with nothing transferred; only the blocks the guest touches are fetched; a second
// job re-using some of them transfers only the new ones.
func TestLazyReadsOnlyWhatTheGuestTouches(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	w := lazyWorker(t, f, nil)
	ss := f.waitSession(t)
	const size = 64 * mib
	blob := lazyBlob(t, f, size)

	spec := lazySpec(t, f, blob, pb.LazyMode_LAZY_ON, "lazy", fmt.Sprintf("%d:100", 10*mib+5), fmt.Sprintf("%d:100", 40*mib-10), fmt.Sprintf("%d:100", size-50))
	pkgSize := int64(spec.Package.Size)
	res := runOK(t, ss, "lz1", spec)
	if res.Reason != "ok" {
		t.Fatalf("result: %+v", res)
	}
	if got := lazyOutput(t, f, res); got != "reads=3 bad=0" {
		t.Fatalf("guest output %q", got)
	}
	st := f.svc.Stats()
	lazyBytes := int64(st.BytesSent) - pkgSize
	if lazyBytes != 4*mib { // blocks 10, 39, 40, 63
		t.Fatalf("transferred %d bytes for a %d byte file, want exactly 4 blocks (%d)", lazyBytes, size, 4*mib)
	}
	if st.RangeGets < 3 || st.RangeGets > 4 {
		t.Errorf("range gets: %d", st.RangeGets)
	}
	if st.Gets != st.RangeGets+1 { // + the package
		t.Errorf("gets %d, range gets %d: the lazy input must never be fetched whole", st.Gets, st.RangeGets)
	}
	if len(blobFiles(w.dir, blob.Digest)) != 0 {
		t.Error("the blob entered the blob store although it was not fully read")
	}

	// The job started before any bulk transfer: the input_source event precedes run_start and
	// records nothing moved yet.
	src := eventsOfType(ss, "lz1", "input_source")
	if len(src) != 1 || src[0]["source"] != "lazy" || src[0]["bytes"].(float64) != 0 || src[0]["size"].(float64) != size ||
		src[0]["present_blocks"].(float64) != 0 || src[0]["blocks"].(float64) != 64 || src[0]["staged"] != "lazy" {
		t.Fatalf("input_source: %v", src)
	}
	if a, b := indexOfType(ss, "lz1", "input_source"), indexOfType(ss, "lz1", "run_start"); a < 0 || b < 0 || a > b {
		t.Errorf("input_source at %d, run_start at %d", a, b)
	}
	stats := eventsOfType(ss, "lz1", "input_stats")
	if len(stats) == 0 {
		t.Fatal("no input_stats event")
	}
	fin := stats[len(stats)-1]
	if fin["final"] != true || fin["bytes_fetched"].(float64) != 4*mib || fin["blocks_fetched"].(float64) != 4 ||
		fin["blocks_total"].(float64) != 64 || fin["reads"].(float64) != 3 || fin["size"].(float64) != size ||
		fin["present_blocks"].(float64) != 4 || fin["complete"] != false {
		t.Errorf("final input_stats: %v", fin)
	}
	if _, ok := fin["stall_seconds"].(float64); !ok {
		t.Errorf("no stall_seconds: %v", fin)
	}

	// Second job: block 10 again (cached) plus blocks 11 and 12 (new): only 2 MiB move.
	before := f.svc.Stats().BytesSent
	spec2 := lazySpec(t, f, blob, pb.LazyMode_LAZY_ON, "lazy", fmt.Sprintf("%d:100", 10*mib+9), fmt.Sprintf("%d:%d", 11*mib+1, mib+10))
	res2 := runOK(t, ss, "lz2", spec2)
	if res2.Reason != "ok" || lazyOutput(t, f, res2) != "reads=2 bad=0" {
		t.Fatalf("job 2: %+v", res2)
	}
	if moved := int64(f.svc.Stats().BytesSent-before) - pkgFetched(f, spec2, spec); moved != 2*mib {
		t.Errorf("second job transferred %d bytes, want only the 2 new blocks (%d)", moved, 2*mib)
	}
	st2 := eventsOfType(ss, "lz2", "input_stats")
	fin2 := st2[len(st2)-1]
	if fin2["blocks_cache_hit"].(float64) != 1 || fin2["blocks_fetched"].(float64) != 2 || fin2["present_blocks"].(float64) != 6 {
		t.Errorf("second job input_stats: %v", fin2)
	}
	if src := eventsOfType(ss, "lz2", "input_source"); src[0]["present_blocks"].(float64) != 4 {
		t.Errorf("second job started with %v blocks present, want 4", src[0]["present_blocks"])
	}
}

// pkgFetched is how many package bytes a second job's spec makes the worker download (0: cached).
func pkgFetched(f *fakeServer, spec2, spec1 *pb.JobSpec) int64 {
	if spec2.Package.Digest == spec1.Package.Digest {
		return 0 // same package: already in the worker's cache
	}
	return int64(spec2.Package.Size)
}

func TestLazyPolicy(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	big, small, small2 := lazyBlob(t, f, 40*mib), lazyBlob(t, f, 20*mib), lazyBlob(t, f, 21*mib)
	lazyWorker(t, f, func(c *Config) { c.LazyMinSize = 32 * mib })
	ss := f.waitSession(t)
	run := func(id string, blob *pb.BlobRef, mode pb.LazyMode) map[string]any {
		spec := lazySpec(t, f, blob, mode, "lazy", "5:10")
		if res := runOK(t, ss, id, spec); res.Reason != "ok" {
			t.Fatalf("%s: %+v", id, res)
		}
		return eventsOfType(ss, id, "input_source")[0]
	}
	if s := run("p-auto-big", big, pb.LazyMode_LAZY_AUTO); s["source"] != "lazy" {
		t.Errorf("AUTO above --lazy-min-size: %v", s)
	}
	if s := run("p-auto-small", small, pb.LazyMode_LAZY_AUTO); s["source"] != "stream" {
		t.Errorf("AUTO below --lazy-min-size: %v", s)
	}
	if s := run("p-on-small", small2, pb.LazyMode_LAZY_ON); s["source"] != "lazy" {
		t.Errorf("ON: %v", s)
	}
	// LAZY_OFF wins over the worker's threshold... but the big blob is partially cached from the first
	// job, and OFF still means a full download.
	if s := run("p-off-big", big, pb.LazyMode_LAZY_OFF); s["source"] != "stream" {
		t.Errorf("OFF: %v", s)
	}
	// ...which makes it a complete cache hit for everyone afterwards (lazy never beats the cache)
	if s := run("p-auto-big2", big, pb.LazyMode_LAZY_AUTO); s["source"] != "cache" {
		t.Errorf("fully cached blob: %v", s)
	}
	if s := run("p-on-big", big, pb.LazyMode_LAZY_ON); s["source"] != "cache" {
		t.Errorf("fully cached blob with LAZY_ON: %v", s)
	}
}

func TestLazyWantLazyMatrix(t *testing.T) {
	t.Parallel()
	c, err := blockcache.New(blockcache.Config{Dir: t.TempDir(), Source: blockcache.GRPCSource{}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	blob := func(n uint64) *pb.BlobRef { return &pb.BlobRef{Digest: blobs.DigestBytes([]byte("x")), Size: n} }
	for _, tc := range []struct {
		name string
		cfg  Config
		in   *pb.InputFile
		want bool
	}{
		{"default AUTO is never lazy", Config{}, &pb.InputFile{Blob: blob(1 << 40)}, false},
		{"ON", Config{}, &pb.InputFile{Blob: blob(5), Lazy: pb.LazyMode_LAZY_ON}, true},
		{"ON but --no-lazy", Config{NoLazy: true}, &pb.InputFile{Blob: blob(5), Lazy: pb.LazyMode_LAZY_ON}, false},
		{"ON empty file", Config{}, &pb.InputFile{Blob: blob(0), Lazy: pb.LazyMode_LAZY_ON}, false},
		{"ON without a blob", Config{}, &pb.InputFile{Lazy: pb.LazyMode_LAZY_ON}, false},
		{"OFF beats threshold", Config{LazyMinSize: 1}, &pb.InputFile{Blob: blob(100), Lazy: pb.LazyMode_LAZY_OFF}, false},
		{"AUTO at threshold", Config{LazyMinSize: 100}, &pb.InputFile{Blob: blob(100)}, true},
		{"AUTO below threshold", Config{LazyMinSize: 100}, &pb.InputFile{Blob: blob(99)}, false},
	} {
		w := &worker{cfg: tc.cfg, lazy: c}
		if got := w.wantLazy(tc.in); got != tc.want {
			t.Errorf("%s: wantLazy = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A block fetch that fails twice then works is retried; the guest never notices.
func TestLazyTransientFailureIsRetried(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	lazyWorker(t, f, nil)
	ss := f.waitSession(t)
	blob := lazyBlob(t, f, 16*mib)
	var fails atomic.Int32
	h := func(req *pb.GetRequest, st pb.Blobs_GetServer) (pb.Blobs_GetServer, error) {
		if req.Length > 0 && fails.Add(1) <= 2 {
			return st, status.Error(codes.Unavailable, "injected blip")
		}
		return st, nil
	}
	f.getHook.Store(&h)
	res := runOK(t, ss, "tr1", lazySpec(t, f, blob, pb.LazyMode_LAZY_ON, "lazy", "3145728:1000"))
	if res.Reason != "ok" || lazyOutput(t, f, res) != "reads=1 bad=0" {
		t.Fatalf("result: %+v", res)
	}
	if fails.Load() < 3 {
		t.Errorf("only %d fetch attempts", fails.Load())
	}
}

// Retry budget exhausted: the read fails fast and the JOB fails with host_error naming the input,
// instead of the guest hanging or exiting with a bare I/O error.
func TestLazyPermanentFailureFailsJobWithHostError(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	lazyWorker(t, f, nil)
	ss := f.waitSession(t)
	blob := lazyBlob(t, f, 16*mib)
	var attempts atomic.Int32
	h := func(req *pb.GetRequest, st pb.Blobs_GetServer) (pb.Blobs_GetServer, error) {
		if req.Length > 0 {
			attempts.Add(1)
			return st, status.Error(codes.Unavailable, "injected outage")
		}
		return st, nil
	}
	f.getHook.Store(&h)
	start := time.Now()
	res := runOK(t, ss, "pf1", lazySpec(t, f, blob, pb.LazyMode_LAZY_ON, "lazy", "3145728:1000", "9000000:5"))
	if res.Reason != "host_error" || res.ExitCode == 0 {
		t.Fatalf("result: %+v", res)
	}
	for _, want := range []string{`lazy input "big"`, "giving up after 4 failed attempts", "injected outage"} {
		if !bytes.Contains([]byte(res.Error), []byte(want)) {
			t.Errorf("error %q lacks %q", res.Error, want)
		}
	}
	if n := attempts.Load(); n != 4 {
		t.Errorf("%d attempts, want the budget of 4 (the guest was stopped at the first failure)", n)
	}
	if time.Since(start) > 90*time.Second {
		t.Errorf("took %v", time.Since(start))
	}
	if st := eventsOfType(ss, "pf1", "input_stats"); len(st) == 0 || st[len(st)-1]["final"] != true {
		t.Error("no final input_stats for the failed job")
	}
}

// A job cancel unblocks a guest stuck in a lazy read.
func TestLazyCancelUnblocksBlockedRead(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	lazyWorker(t, f, nil)
	ss := f.waitSession(t)
	blob := lazyBlob(t, f, 16*mib)
	entered := make(chan struct{}, 8)
	h := func(req *pb.GetRequest, st pb.Blobs_GetServer) (pb.Blobs_GetServer, error) {
		if req.Length > 0 {
			entered <- struct{}{}
			<-st.Context().Done() // the server hangs until the worker gives up the stream
			return st, st.Context().Err()
		}
		return st, nil
	}
	f.getHook.Store(&h)
	ss.offer("cu1", 1, lazySpec(t, f, blob, pb.LazyMode_LAZY_ON, "lazy", "0:100"))
	ss.waitAck(t, "cu1")
	<-entered // the guest is inside the blocked read (the server saw its range request); no sleep needed
	ss.cancelJob("cu1", 1)
	res := ss.waitResult(t, "cu1") // bounded by waitResult / the go test timeout: a cancel that did not unblock the read hangs here
	if res.Reason != "canceled" {
		t.Fatalf("result: %+v", res)
	}
}

// Worker shutdown unblocks it too (the job is reported as worker_shutdown).
func TestLazyShutdownUnblocksBlockedRead(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	w := lazyWorker(t, f, nil)
	ss := f.waitSession(t)
	blob := lazyBlob(t, f, 16*mib)
	entered := make(chan struct{}, 8)
	h := func(req *pb.GetRequest, st pb.Blobs_GetServer) (pb.Blobs_GetServer, error) {
		if req.Length > 0 {
			entered <- struct{}{}
			<-st.Context().Done()
			return st, st.Context().Err()
		}
		return st, nil
	}
	f.getHook.Store(&h)
	ss.offer("sd1", 1, lazySpec(t, f, blob, pb.LazyMode_LAZY_ON, "lazy", "0:100"))
	ss.waitAck(t, "sd1")
	<-entered
	w.stop() // returns only once the blocked read was unblocked
}

// The server restarts (every connection dies) in the middle of a slow lazy job: block fetches are
// retried over the re-dialled connection and the job completes.
func TestLazySurvivesServerRestart(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	lazyWorker(t, f, func(c *Config) { c.LazyMaxFails = 40 })
	ss := f.waitSession(t)
	blob := lazyBlob(t, f, 32*mib)
	ss.offer("rs1", 1, lazySpec(t, f, blob, pb.LazyMode_LAZY_ON, "lazyslow", "1048576:10", "5242880:10", "9437184:10", "13631488:10", "17825792:10"))
	ss.waitAck(t, "rs1")
	eventually(t, 90*time.Second, "first block fetched", func() bool { return f.svc.Stats().RangeGets >= 1 })
	f.restart()
	ss = f.waitSession(t)
	res := ss.waitResult(t, "rs1")
	if res.Reason != "ok" || lazyOutput(t, f, res) != "reads=5 bad=0" {
		t.Fatalf("result: %+v", res)
	}
}

// A lazy read that is slow but receiving bytes counts as liveness (the guest is not killed after the
// heartbeat limit); a stalled fetch does not (it is).
func TestLazyLivenessProgressVsStall(t *testing.T) {
	// Not parallel: the 1 s heartbeat limit is the smallest the spec allows, so this test must not
	// compete for CPU with the other tests' guest compilations. The guest heartbeats while it verifies
	// the data (CPU-bound), so the only silent time it can have is the blocked read itself.
	f := newFakeServer(t)
	lazyWorker(t, f, func(c *Config) { c.LazyParallel = 2 })
	ss := f.waitSession(t)
	blob := lazyBlob(t, f, 24*mib)
	limits := func(s *pb.JobSpec) { s.Limits = &pb.JobLimits{HeartbeatTimeoutSeconds: 1} }

	// slow but moving: 16 MiB over 2 streams at 100 ms per 256 KiB chunk takes ~3.2 s > the 1 s limit
	slow := func(req *pb.GetRequest, st pb.Blobs_GetServer) (pb.Blobs_GetServer, error) {
		if req.Length > 0 {
			return &slowStream{Blobs_GetServer: st, delay: 100 * time.Millisecond}, nil
		}
		return st, nil
	}
	f.getHook.Store(&slow)
	spec := lazySpec(t, f, blob, pb.LazyMode_LAZY_ON, "lazy", fmt.Sprintf("0:%d", 16*mib))
	limits(spec)
	res := runOK(t, ss, "lv1", spec)
	if res.Reason != "ok" || lazyOutput(t, f, res) != "reads=1 bad=0" {
		t.Fatalf("progressing read was killed: %+v", res)
	}
	// The guest was blocked in the read for longer than the limit (each of the two streams sends 32
	// chunks, each held back at least 100 ms): measured by the read itself, not by a wall-clock guess.
	st := eventsOfType(ss, "lv1", "input_stats")
	if stall, _ := st[len(st)-1]["stall_seconds"].(float64); stall < 2 {
		t.Errorf("the read was blocked for only %.2fs: the test did not exercise a read longer than the 1 s limit", stall)
	}

	// stalled: no byte for longer than the limit
	stall := func(req *pb.GetRequest, st pb.Blobs_GetServer) (pb.Blobs_GetServer, error) {
		if req.Length > 0 {
			select {
			case <-time.After(30 * time.Second):
			case <-st.Context().Done():
				return st, st.Context().Err()
			}
		}
		return st, nil
	}
	f.getHook.Store(&stall)
	spec = lazySpec(t, f, blob, pb.LazyMode_LAZY_ON, "lazy", fmt.Sprintf("%d:100", 20*mib))
	limits(spec)
	res = runOK(t, ss, "lv2", spec)
	if res.Reason != "heartbeat_timeout" {
		t.Fatalf("stalled read: %+v", res)
	}
}

type slowStream struct {
	pb.Blobs_GetServer
	delay time.Duration
}

func (s *slowStream) Send(c *pb.BlobChunk) error {
	select {
	case <-time.After(s.delay):
	case <-s.Context().Done():
		return s.Context().Err()
	}
	return s.Blobs_GetServer.Send(c)
}

// Reading the whole file completes it: verified, promoted into the blob store, and a plain cache
// hit for the next job.
func TestLazyCompleteFilePromotedToCache(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	w := lazyWorker(t, f, nil)
	ss := f.waitSession(t)
	blob := lazyBlob(t, f, 8*mib+123)
	res := runOK(t, ss, "pm1", lazySpec(t, f, blob, pb.LazyMode_LAZY_ON, "lazy", fmt.Sprintf("0:%d", 8*mib+123)))
	if res.Reason != "ok" || lazyOutput(t, f, res) != "reads=1 bad=0" {
		t.Fatalf("result: %+v", res)
	}
	if len(blobFiles(w.dir, blob.Digest)) != 1 {
		t.Fatal("the fully read blob was not promoted into the worker's blob store")
	}
	if ents, _ := os.ReadDir(filepath.Join(w.dir, "lazy")); len(ents) != 0 {
		t.Errorf("partial directory left behind: %v", ents)
	}
	gets := f.svc.Stats().Gets
	res = runOK(t, ss, "pm2", lazySpec(t, f, blob, pb.LazyMode_LAZY_ON, "lazy", "100:100"))
	if res.Reason != "ok" {
		t.Fatalf("result: %+v", res)
	}
	if s := eventsOfType(ss, "pm2", "input_source")[0]; s["source"] != "cache" {
		t.Errorf("second job: %v", s)
	}
	if f.svc.Stats().Gets != gets {
		t.Error("the second job contacted the server for blob data")
	}
}

// A blob whose assembled content does not hash to its digest (a server inconsistent with itself)
// passes every per-block check but is caught by the whole-file verification: host_error, nothing
// enters the cache.
func TestLazyWholeFileMismatchFailsJob(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	w := lazyWorker(t, f, nil)
	ss := f.waitSession(t)
	const size = 8 * mib
	blob := lazyBlob(t, f, size)
	const flipAt = 3*mib + 7
	h := func(req *pb.GetRequest, st pb.Blobs_GetServer) (pb.Blobs_GetServer, error) {
		return &flipStream{Blobs_GetServer: st, at: flipAt}, nil
	}
	f.getHook.Store(&h)
	m := func(req *pb.ManifestRequest, r *pb.ManifestResponse, err error) (*pb.ManifestResponse, error) {
		if err != nil {
			return r, err
		}
		g := patBytes(size)
		g[flipAt] ^= 0xff
		sum := sha256.Sum256(g[3*mib : 4*mib])
		r.Hashes = append([]byte(nil), r.Hashes...)
		copy(r.Hashes[3*32:], sum[:])
		return r, nil
	}
	f.manHook.Store(&m)
	res := runOK(t, ss, "mm1", lazySpec(t, f, blob, pb.LazyMode_LAZY_ON, "lazy", fmt.Sprintf("0:%d", size)))
	if res.Reason != "host_error" || !bytes.Contains([]byte(res.Error), []byte("failed verification")) {
		t.Fatalf("result: %+v", res)
	}
	if len(blobFiles(w.dir, blob.Digest)) != 0 {
		t.Error("a corrupt blob entered the worker's store")
	}
	if ents, _ := os.ReadDir(filepath.Join(w.dir, "lazy")); len(ents) != 0 {
		t.Errorf("the corrupt partial was not evicted: %v", ents)
	}
}

type flipStream struct {
	pb.Blobs_GetServer
	at uint64
}

func (s *flipStream) Send(c *pb.BlobChunk) error {
	if c.Offset <= s.at && s.at < c.Offset+uint64(len(c.Data)) {
		d := append([]byte(nil), c.Data...)
		d[s.at-c.Offset] ^= 0xff
		c = &pb.BlobChunk{Digest: c.Digest, Offset: c.Offset, Data: d, Eof: c.Eof, TotalSize: c.TotalSize}
	}
	return s.Blobs_GetServer.Send(c)
}

// A server that predates lazy inputs (no Manifest RPC) makes the worker fall back to a normal download.
func TestLazyFallsBackWhenServerLacksManifest(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	lazyWorker(t, f, nil)
	ss := f.waitSession(t)
	blob := lazyBlob(t, f, 8*mib)
	m := func(*pb.ManifestRequest, *pb.ManifestResponse, error) (*pb.ManifestResponse, error) {
		return nil, status.Error(codes.Unimplemented, "unknown method Manifest")
	}
	f.manHook.Store(&m)
	res := runOK(t, ss, "fb1", lazySpec(t, f, blob, pb.LazyMode_LAZY_ON, "lazy", "100:100"))
	if res.Reason != "ok" || lazyOutput(t, f, res) != "reads=1 bad=0" {
		t.Fatalf("result: %+v", res)
	}
	s := eventsOfType(ss, "fb1", "input_source")[0]
	if s["source"] != "stream" || s["fallback_reason"] == nil || !bytes.Contains([]byte(s["fallback_reason"].(string)), []byte("lazy")) {
		t.Errorf("input_source: %v", s)
	}
}

// Partial blocks survive a worker restart, and the space is reclaimed by the cache GC once the job
// is over and the cap is exceeded.
func TestLazyPartialRestartAndGC(t *testing.T) {
	t.Parallel()
	f := newFakeServer(t)
	w := lazyWorker(t, f, nil)
	ss := f.waitSession(t)
	blob := lazyBlob(t, f, 16*mib)
	spec := lazySpec(t, f, blob, pb.LazyMode_LAZY_ON, "lazy", "2097152:100", "7340032:100")
	if res := runOK(t, ss, "g1", spec); res.Reason != "ok" {
		t.Fatalf("%+v", res)
	}
	eventually(t, 10*time.Second, "bitmap flushed", func() bool {
		ents, _ := os.ReadDir(filepath.Join(w.dir, "lazy"))
		return len(ents) == 1
	})
	w.stop()

	w2 := lazyWorker(t, f, func(c *Config) { c.WorkDir = w.dir })
	ss2 := f.waitSession(t)
	before := f.svc.Stats().BytesSent
	if res := runOK(t, ss2, "g2", spec); res.Reason != "ok" {
		t.Fatalf("%+v", res)
	}
	if moved := f.svc.Stats().BytesSent - before; moved != 0 {
		t.Errorf("after a worker restart %d bytes were fetched again (the package and both blocks are cached)", moved)
	}
	if s := eventsOfType(ss2, "g2", "input_source")[0]; s["present_blocks"].(float64) != 2 {
		t.Errorf("present after restart: %v", s)
	}
	w2.stop()

	// a worker whose cache cap is tiny drops the partial as soon as no job holds it
	w3 := lazyWorker(t, f, func(c *Config) { c.WorkDir = w.dir; c.CacheBytes = 1 })
	ss3 := f.waitSession(t)
	if res := runOK(t, ss3, "g3", spec); res.Reason != "ok" {
		t.Fatalf("%+v", res)
	}
	eventually(t, 10*time.Second, "partial evicted by GC", func() bool {
		ents, _ := os.ReadDir(filepath.Join(w3.dir, "lazy"))
		return len(ents) == 0
	})
}

// A cancel unblocks the guest's blocked lazy read with an error, so the guest can exit (code 5) before
// the runner sees the cancelled context. Whichever it is, the job was cancelled: the reason must not
// depend on that race (the e2e test below hit "guest_exit" about once in 60 runs under load).
func TestDecideReasonCancelBeatsGuestIOError(t *testing.T) {
	t.Parallel()
	mk := func(why string) *job {
		ctx, cancel := context.WithCancel(context.Background())
		j := &job{workCtx: ctx, workCancel: cancel}
		if why != "" {
			j.requestCancel(why)
		}
		return j
	}
	w := &worker{}
	for _, tc := range []struct {
		why, want string
		code      int
	}{
		{"", "guest_exit", 5}, // not cancelled: the guest's own failure stands
		{"canceled", "canceled", 5},
		{"worker_shutdown", "worker_shutdown", 5},
	} {
		if got, _ := w.decideReason(mk(tc.why), tc.code, nil); got != tc.want {
			t.Errorf("cancel %q, guest exit %d: reason %q, want %q", tc.why, tc.code, got, tc.want)
		}
	}
}
