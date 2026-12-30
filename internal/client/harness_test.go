package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"gpurun/internal/blobs"
	"gpurun/internal/gpu"
	"gpurun/internal/pb"
	"gpurun/internal/pkg"
)

// ---------- test guest ----------

const guestSrc = `package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

//go:wasmimport gpu heartbeat
func heartbeat(step, total int64) uint32

func arg(i int) string {
	if len(os.Args) > i {
		return os.Args[i]
	}
	return ""
}

func beatFor(ms int) {
	end := time.Now().Add(time.Duration(ms) * time.Millisecond)
	for time.Now().Before(end) {
		heartbeat(0, 0)
		time.Sleep(20 * time.Millisecond)
	}
}

func main() {
	mode := arg(1)
	n, _ := strconv.Atoi(arg(2))
	switch mode {
	case "basic":
		b, err := os.ReadFile("/in/x")
		if err != nil {
			fmt.Println("read error:", err)
			os.Exit(3)
		}
		heartbeat(1, 2)
		fmt.Println("guest says hello, x =", strings.TrimSpace(string(b)))
		os.WriteFile("/out/y", []byte(strings.ToUpper(string(b))), 0o644)
		os.MkdirAll("/out/sub", 0o755)
		os.WriteFile("/out/sub/z", []byte("zzz"), 0o644)
		spec, _ := os.ReadFile("/job/spec.json")
		os.WriteFile("/out/spec.json", spec, 0o644)
		heartbeat(2, 2)
	case "exit":
		os.Exit(n)
	case "steps": // n steps of arg(3) ms each, heartbeat(i, n) after each: a guest with real progress
		ms, _ := strconv.Atoi(arg(3))
		for i := 1; i <= n; i++ {
			time.Sleep(time.Duration(ms) * time.Millisecond)
			heartbeat(int64(i), int64(n))
		}
		fmt.Println("steps done")
	case "sleep": // writes /out/partial, beats for n ms, then writes /out/done
		os.WriteFile("/out/partial", []byte("p"), 0o644)
		fmt.Println("sleeping")
		beatFor(n)
		os.WriteFile("/out/done", []byte("d"), 0o644)
		fmt.Println("slept")
	case "silent":
		x := 0
		for {
			x++
		}
	case "spin": // announces itself, then never calls the host again
		fmt.Println("spinning")
		x := 0
		for {
			x++
		}
	case "bigout": // n bytes into /out/big, then beat for a long time
		os.WriteFile("/out/big", make([]byte, n), 0o644)
		fmt.Println("wrote big")
		beatFor(60000)
	case "lazy", "lazyslow": // read ranges "path@off:len" of lazy inputs, verify the pattern; write /out/lazy.txt
		bad, reads := 0, 0
		for _, spec := range os.Args[3:] {
			at := strings.LastIndex(spec, "@")
			path, rng := spec[:at], spec[at+1:]
			var off, ln int
			fmt.Sscanf(rng, "%d:%d", &off, &ln)
			f, err := os.Open(path)
			if err != nil {
				fmt.Println("open error:", err)
				os.Exit(4)
			}
			buf := make([]byte, ln)
			got, err := f.ReadAt(buf, int64(off))
			if err != nil && got < ln && err.Error() != "EOF" {
				fmt.Println("read error:", err)
				os.Exit(5)
			}
			for j := 0; j < got; j++ {
				if j&0xffff == 0 {
					heartbeat(0, 0) // verifying 16 MiB is CPU-bound for longer than a 1 s limit under load
				}
				if buf[j] != byte(uint64(off+j)*131+(uint64(off+j)>>8)*7+(uint64(off+j)>>20)*13) {
					bad++
				}
			}
			f.Close()
			reads++
			if mode == "lazyslow" {
				time.Sleep(300 * time.Millisecond)
			}
		}
		fmt.Printf("lazy reads=%d bad=%d\n", reads, bad)
		os.WriteFile("/out/lazy.txt", []byte(fmt.Sprintf("reads=%d bad=%d", reads, bad)), 0o644)
	case "chatty": // n lines, quickly
		for i := 0; i < n; i++ {
			fmt.Println("line", i, "xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx")
		}
		heartbeat(1, 1)
	}
}
`

var (
	guestOnce sync.Once
	guestTar  []byte
	guestErr  string
)

// guestPackage returns a package tar with the test guest (built once per test binary).
func guestPackage(t testing.TB) []byte {
	t.Helper()
	guestOnce.Do(func() {
		work, err := os.MkdirTemp("", "clientguest")
		if err != nil {
			guestErr = err.Error()
			return
		}
		defer os.RemoveAll(work)
		src := filepath.Join(work, "src")
		os.MkdirAll(src, 0o755)
		os.WriteFile(filepath.Join(src, "main.go"), []byte(guestSrc), 0o644)
		pk := filepath.Join(work, "pkg")
		os.MkdirAll(pk, 0o755)
		os.WriteFile(filepath.Join(pk, "manifest.json"), []byte(`{"name":"tg","entry":"main.wasm"}`), 0o644)
		cmd := exec.Command("go", "build", "-o", filepath.Join(pk, "main.wasm"), "main.go")
		cmd.Dir = src
		cache := os.Getenv("GOCACHE")
		if cache == "" {
			cache = filepath.Join(os.TempDir(), "gocache")
		}
		cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "CGO_ENABLED=0", "GOCACHE="+cache)
		if out, err := cmd.CombinedOutput(); err != nil {
			guestErr = fmt.Sprintf("cannot build wasip1 guest: %v\n%s", err, out)
			return
		}
		tarPath := filepath.Join(work, "p.tar")
		if err := pkg.Pack(pk, tarPath); err != nil {
			guestErr = err.Error()
			return
		}
		guestTar, _ = os.ReadFile(tarPath)
	})
	if guestErr != "" {
		t.Skip(guestErr)
	}
	return guestTar
}

// ---------- fake server ----------

type fakeServer struct {
	t     *testing.T
	store blobs.Store

	mu       sync.Mutex
	lis      *bufconn.Listener
	srv      *grpc.Server
	hellos   []*pb.Hello
	received []*pb.JobResult // every result message, in arrival order (resends included)
	auths    []string

	rejectN        int
	rejectRetryS   uint32
	statusInterval uint32
	noAck          bool // do not acknowledge results
	missingOnce    bool // first result: drop its blobs from the store and ask for them again

	sessions chan *srvSession
	gets     map[string]int // Blobs.Get calls per digest (guarded by mu)
	svc      *blobs.Service // the Blobs service (its Stats() count bytes sent)
	getHook  atomic.Pointer[func(*pb.GetRequest, pb.Blobs_GetServer) (pb.Blobs_GetServer, error)]
	manHook  atomic.Pointer[func(*pb.ManifestRequest, *pb.ManifestResponse, error) (*pb.ManifestResponse, error)]
	pb.UnimplementedCoordinatorServer
}

// countingBlobs is the real Blobs service that records every Get. Tests can intercept Get
// (getHook may fail the call or wrap the stream) and post-process Manifest (manHook).
type countingBlobs struct {
	*blobs.Service
	f *fakeServer
}

func (c *countingBlobs) Get(req *pb.GetRequest, st pb.Blobs_GetServer) error {
	c.f.mu.Lock()
	if c.f.gets == nil {
		c.f.gets = map[string]int{}
	}
	c.f.gets[req.Digest]++
	c.f.mu.Unlock()
	if h := c.f.getHook.Load(); h != nil {
		var err error
		if st, err = (*h)(req, st); err != nil {
			return err
		}
	}
	return c.Service.Get(req, st)
}

func (c *countingBlobs) Manifest(ctx context.Context, req *pb.ManifestRequest) (*pb.ManifestResponse, error) {
	r, err := c.Service.Manifest(ctx, req)
	if h := c.f.manHook.Load(); h != nil {
		return (*h)(req, r, err)
	}
	return r, err
}

// getCount is the number of Blobs.Get calls seen for digest ("" = all digests).
func (f *fakeServer) getCount(digest string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if digest != "" {
		return f.gets[digest]
	}
	n := 0
	for _, v := range f.gets {
		n += v
	}
	return n
}

func newFakeServer(t *testing.T) *fakeServer {
	t.Helper()
	store, err := blobs.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeServer{t: t, store: store, sessions: make(chan *srvSession, 64), statusInterval: 15, svc: &blobs.Service{Store: store}}
	f.start()
	t.Cleanup(func() {
		f.mu.Lock()
		s := f.srv
		f.mu.Unlock()
		s.Stop()
	})
	return f
}

func (f *fakeServer) start() {
	lis := bufconn.Listen(1 << 20)
	rec := func(ctx context.Context) {
		if md, ok := metadata.FromIncomingContext(ctx); ok {
			f.mu.Lock()
			f.auths = append(f.auths, md.Get("authorization")...)
			f.mu.Unlock()
		}
	}
	srv := grpc.NewServer(grpc.StreamInterceptor(func(s any, ss grpc.ServerStream, info *grpc.StreamServerInfo, h grpc.StreamHandler) error {
		rec(ss.Context())
		return h(s, ss)
	}))
	pb.RegisterCoordinatorServer(srv, f)
	pb.RegisterBlobsServer(srv, &countingBlobs{Service: f.svc, f: f})
	f.mu.Lock()
	f.lis, f.srv = lis, srv
	f.mu.Unlock()
	go srv.Serve(lis)
}

// restart stops the server (killing every connection) and brings up a fresh one with the same state.
func (f *fakeServer) restart() {
	f.mu.Lock()
	old := f.srv
	f.mu.Unlock()
	old.Stop()
	f.start()
}

func (f *fakeServer) dial(ctx context.Context, _ string) (net.Conn, error) {
	f.mu.Lock()
	l := f.lis
	f.mu.Unlock()
	return l.DialContext(ctx)
}

type srvSession struct {
	f      *fakeServer
	stream pb.Coordinator_SessionServer
	hello  *pb.Hello

	mu      sync.Mutex
	msgs    []*pb.WorkerMessage
	sendMu  sync.Mutex
	killCh  chan struct{}
	killOne sync.Once
	gate    atomic.Pointer[chan struct{}]
	recvEnd chan struct{}
}

func (f *fakeServer) Session(stream pb.Coordinator_SessionServer) error {
	m, err := stream.Recv()
	if err != nil {
		return err
	}
	h := m.GetHello()
	if h == nil {
		return status.Error(codes.InvalidArgument, "expected hello")
	}
	f.mu.Lock()
	f.hellos = append(f.hellos, h)
	reject := f.rejectN > 0
	if reject {
		f.rejectN--
	}
	retry, interval := f.rejectRetryS, f.statusInterval
	f.mu.Unlock()
	if reject {
		stream.Send(&pb.ServerMessage{Msg: &pb.ServerMessage_Reject{Reject: &pb.Reject{Reason: "go away", RetryAfterS: retry}}})
		return nil
	}
	stream.Send(&pb.ServerMessage{Msg: &pb.ServerMessage_Welcome{Welcome: &pb.Welcome{SessionId: "s1", StatusIntervalS: interval, ServerVersion: "test"}}})
	ss := &srvSession{f: f, stream: stream, hello: h, killCh: make(chan struct{}), recvEnd: make(chan struct{})}
	f.sessions <- ss
	go func() {
		defer close(ss.recvEnd)
		for {
			if g := ss.gate.Load(); g != nil {
				select {
				case <-*g:
				case <-stream.Context().Done():
					return
				}
			}
			m, err := stream.Recv()
			if err != nil {
				return
			}
			ss.mu.Lock()
			ss.msgs = append(ss.msgs, m)
			ss.mu.Unlock()
			if r := m.GetResult(); r != nil {
				f.onResult(ss, r)
			}
		}
	}()
	select {
	case <-ss.killCh:
		return status.Error(codes.Aborted, "killed by test")
	case <-ss.recvEnd: // the worker half-closed: finish the stream like a real server
		return nil
	case <-stream.Context().Done():
		return nil
	}
}

func (f *fakeServer) onResult(ss *srvSession, r *pb.JobResult) {
	f.mu.Lock()
	f.received = append(f.received, r)
	noAck := f.noAck
	drop := f.missingOnce && len(r.Outputs) > 0
	if drop {
		f.missingOnce = false
	}
	f.mu.Unlock()
	if noAck {
		return
	}
	if drop {
		for _, o := range r.Outputs {
			f.store.Remove(o.Blob.Digest)
		}
	}
	var missing []string
	for _, o := range r.Outputs {
		if !f.store.Has(o.Blob.Digest) {
			missing = append(missing, o.Blob.Digest)
		}
	}
	ss.send(&pb.ServerMessage{Msg: &pb.ServerMessage_ResultAck{ResultAck: &pb.ResultAck{
		JobId: r.JobId, Attempt: r.Attempt, Accepted: len(missing) == 0, MissingDigests: missing,
	}}})
}

func (s *srvSession) send(m *pb.ServerMessage) {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	s.stream.Send(m)
}

func (s *srvSession) kill() { s.killOne.Do(func() { close(s.killCh) }) }

func (s *srvSession) stall() {
	g := make(chan struct{})
	s.gate.Store(&g)
}

func (s *srvSession) unstall() {
	if g := s.gate.Swap(nil); g != nil {
		close(*g)
	}
}

func (s *srvSession) snapshot() []*pb.WorkerMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*pb.WorkerMessage(nil), s.msgs...)
}

func (s *srvSession) filter(pred func(*pb.WorkerMessage) bool) []*pb.WorkerMessage {
	var out []*pb.WorkerMessage
	for _, m := range s.snapshot() {
		if pred(m) {
			out = append(out, m)
		}
	}
	return out
}

func (s *srvSession) wait(t *testing.T, what string, pred func(*pb.WorkerMessage) bool) *pb.WorkerMessage {
	t.Helper()
	var got *pb.WorkerMessage
	eventually(t, 30*time.Second, what, func() bool {
		if m := s.filter(pred); len(m) > 0 {
			got = m[0]
			return true
		}
		return false
	})
	return got
}

func (s *srvSession) waitResult(t *testing.T, id string) *pb.JobResult {
	t.Helper()
	return s.wait(t, "result of "+id, func(m *pb.WorkerMessage) bool { return m.GetResult().GetJobId() == id }).GetResult()
}

func (s *srvSession) waitPhase(t *testing.T, id string, ph pb.JobPhase) {
	t.Helper()
	s.wait(t, fmt.Sprintf("%s phase %v", id, ph), func(m *pb.WorkerMessage) bool {
		return m.GetJobState().GetJobId() == id && m.GetJobState().GetPhase() == ph
	})
}

func (s *srvSession) acks() []*pb.JobAck {
	var out []*pb.JobAck
	for _, m := range s.filter(func(m *pb.WorkerMessage) bool { return m.GetJobAck() != nil }) {
		out = append(out, m.GetJobAck())
	}
	return out
}

func (s *srvSession) waitAck(t *testing.T, id string) *pb.JobAck {
	t.Helper()
	return s.wait(t, "ack of "+id, func(m *pb.WorkerMessage) bool { return m.GetJobAck().GetJobId() == id }).GetJobAck()
}

// events returns the decoded JobEvents of one job in arrival order.
func (s *srvSession) events(id string) (evs []*pb.JobEvent, parsed []map[string]any) {
	for _, m := range s.filter(func(m *pb.WorkerMessage) bool { return m.GetEvent().GetJobId() == id }) {
		var v map[string]any
		if err := json.Unmarshal(m.GetEvent().Json, &v); err != nil {
			s.f.t.Errorf("event is not JSON: %q", m.GetEvent().Json)
		}
		evs = append(evs, m.GetEvent())
		parsed = append(parsed, v)
	}
	return
}

func (f *fakeServer) waitSession(t *testing.T) *srvSession {
	t.Helper()
	select {
	case s := <-f.sessions:
		return s
	case <-time.After(30 * time.Second):
		t.Fatal("no worker session")
		return nil
	}
}

func (f *fakeServer) helloCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.hellos)
}

func (f *fakeServer) resultsFor(id string) (n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.received {
		if r.JobId == id {
			n++
		}
	}
	return
}

// spec uploads the package and inputs to the server store and returns a JobSpec.
func (f *fakeServer) spec(t *testing.T, args []string, inputs map[string]string, mut func(*pb.JobSpec)) *pb.JobSpec {
	t.Helper()
	tar := guestPackage(t)
	pd, n, err := f.store.Put(bytes.NewReader(tar))
	if err != nil {
		t.Fatal(err)
	}
	s := &pb.JobSpec{Name: "t", Package: &pb.BlobRef{Digest: pd, Size: uint64(n)}, Args: args, Submitter: "tester",
		Params: map[string]string{"k": "v"}, Labels: map[string]string{"l": "1"},
		// the test guest imports the gpu module, so its jobs need a GPU slot (mut may override)
		Requirements: &pb.Requirements{Gpu: true}}
	for p, content := range inputs {
		d, n, err := f.store.Put(bytes.NewReader([]byte(content)))
		if err != nil {
			t.Fatal(err)
		}
		s.Inputs = append(s.Inputs, &pb.InputFile{Path: p, Blob: &pb.BlobRef{Digest: d, Size: uint64(n)}})
	}
	if mut != nil {
		mut(s)
	}
	return s
}

func (s *srvSession) offer(id string, attempt uint32, spec *pb.JobSpec) {
	s.send(&pb.ServerMessage{Msg: &pb.ServerMessage_Offer{Offer: &pb.JobOffer{JobId: id, Attempt: attempt, Spec: spec}}})
}

func (s *srvSession) cancelJob(id string, attempt uint32) {
	s.send(&pb.ServerMessage{Msg: &pb.ServerMessage_Cancel{Cancel: &pb.Cancel{JobId: id, Attempt: attempt, Reason: "user"}}})
}

func eventually(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ---------- worker under test ----------

type testWorker struct {
	t      *testing.T
	cancel context.CancelFunc
	done   chan error
	dir    string
	fake   *gpu.Fake
}

func startWorker(t *testing.T, f *fakeServer, mut func(*Config)) *testWorker {
	t.Helper()
	w := &testWorker{t: t, done: make(chan error, 1), dir: t.TempDir()}
	cfg := Config{
		ServerAddr: "passthrough:///bufnet", Insecure: true, Token: "tok",
		Name: "w1", WorkDir: w.dir, MaxJobs: 1, CacheBytes: 1 << 30, WasmCacheDir: sharedWasmCache,
		ReconnectMin: 20, ReconnectMax: 100, OutputPollInterval: 50 * time.Millisecond,
		DialOptions: []grpc.DialOption{grpc.WithContextDialer(f.dial)},
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		NewDevice: func() (gpu.Device, error) {
			w.fake = gpu.NewFake()
			return w.fake, nil
		},
	}
	if mut != nil {
		mut(&cfg)
	}
	if cfg.WorkDir != w.dir {
		w.dir = cfg.WorkDir
	}
	ctx, cancel := context.WithCancel(context.Background())
	w.cancel = cancel
	go func() { w.done <- Run(ctx, cfg) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-w.done:
		case <-time.After(30 * time.Second):
			t.Error("worker did not stop")
		}
	})
	return w
}

// stop cancels the worker's context and waits for Run to return.
func (w *testWorker) stop() error {
	w.t.Helper()
	w.cancel()
	select {
	case err := <-w.done:
		w.done <- err
		return err
	case <-time.After(30 * time.Second):
		w.t.Fatal("worker did not stop")
		return nil
	}
}

func dirEntries(p string) []string {
	ents, _ := os.ReadDir(p)
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out
}

func readServerBlob(t *testing.T, f *fakeServer, digest string) string {
	t.Helper()
	r, err := f.store.Open(digest)
	if err != nil {
		t.Fatalf("server lacks blob %s: %v", digest, err)
	}
	defer r.Close()
	b, _ := io.ReadAll(r)
	return string(b)
}

func outputsByPath(r *pb.JobResult) map[string]string {
	m := map[string]string{}
	for _, o := range r.Outputs {
		m[o.Path] = o.Blob.Digest
	}
	return m
}

func fmtMsgs(ms []*pb.WorkerMessage) string {
	var b bytes.Buffer
	for _, m := range ms {
		fmt.Fprintf(&b, "%T ", m.Msg)
	}
	return b.String()
}

var _ = time.Second

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// sharedWasmCache is one compiled-code cache for every test worker: compiling the (large) Go test
// guests under the race detector takes seconds, and each worker would otherwise do it itself.
var sharedWasmCache string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "clientwasmcache")
	if err != nil {
		panic(err)
	}
	sharedWasmCache = dir
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
