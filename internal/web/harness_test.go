package web

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/timestamppb"

	"gpurun/internal/blobs"
	"gpurun/internal/pb"
	"gpurun/internal/rpcauth"
	"gpurun/internal/server"
)

// Random per-run tokens: no real secrets in tests.
var (
	tokWorker = "w-" + randHex()
	tokSubmit = "s-" + randHex()
	tokView   = "v-" + randHex()
)

func randHex() string { return fmt.Sprintf("%016x", time.Now().UnixNano()^int64(os.Getpid())<<20) }

// env is a real server (SQLite store, or files with GPURUN_TEST_STORE=files), a fake gRPC wire over
// bufconn for fake workers and submitters, and the dashboard behind an httptest server.
type env struct {
	t    *testing.T
	srv  *server.Server
	gs   *grpc.Server
	lis  *bufconn.Listener
	web  *Server
	ts   *httptest.Server
	jobs pb.JobsClient
	blob pb.BlobsClient

	mu   sync.Mutex
	conn []*grpc.ClientConn
	nowM sync.Mutex
	off  time.Duration
}

func (e *env) now() time.Time {
	e.nowM.Lock()
	defer e.nowM.Unlock()
	return time.Now().Add(e.off)
}

func (e *env) advance(d time.Duration) {
	e.nowM.Lock()
	e.off += d
	e.nowM.Unlock()
}

type envOpts struct {
	srv  func(*server.Config)
	web  func(*Config)
	noAU bool
}

func newEnv(t *testing.T, o ...envOpts) *env {
	t.Helper()
	var opt envOpts
	if len(o) > 0 {
		opt = o[0]
	}
	e := &env{t: t}
	cfg := server.Config{
		DataDir: t.TempDir(), WorkerToken: tokWorker, SubmitToken: tokSubmit, ViewToken: tokView,
		StatusInterval: 15 * time.Second, ReconnectGrace: time.Minute, Now: e.now,
		Store: os.Getenv("GPURUN_TEST_STORE"),
	}
	if opt.noAU {
		cfg.AllowNoAuth, cfg.WorkerToken, cfg.SubmitToken, cfg.ViewToken = true, "", "", ""
	}
	if opt.srv != nil {
		opt.srv(&cfg)
	}
	srv, err := server.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.srv = srv
	e.lis = bufconn.Listen(1 << 20)
	e.gs = grpc.NewServer(srv.GRPCOptions()...)
	srv.Register(e.gs)
	go e.gs.Serve(e.lis)
	e.jobs = pb.NewJobsClient(e.dial(tokSubmit))
	e.blob = pb.NewBlobsClient(e.dial(tokSubmit))

	wc := Config{Server: srv, Tokens: srv.Tokens(), NoAuth: srv.NoAuth(), Now: e.now, Logger: nil}
	if opt.web != nil {
		opt.web(&wc)
	}
	e.web, err = New(wc)
	if err != nil {
		t.Fatal(err)
	}
	e.ts = httptest.NewServer(e.web.Handler())
	t.Cleanup(func() {
		e.ts.Close()
		e.web.hub.closeAll()
		srv.Close()
		e.gs.Stop()
		e.mu.Lock()
		for _, c := range e.conn {
			c.Close()
		}
		e.mu.Unlock()
	})
	return e
}

func (e *env) dial(tok string) *grpc.ClientConn {
	lis := e.lis
	opts := []grpc.DialOption{
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	}
	if tok != "" {
		opts = append(opts, grpc.WithPerRPCCredentials(rpcauth.ClientCreds(tok, false)))
	}
	c, err := grpc.NewClient("passthrough:///bufnet", opts...)
	if err != nil {
		e.t.Fatal(err)
	}
	e.mu.Lock()
	e.conn = append(e.conn, c)
	e.mu.Unlock()
	return c
}

func eventually(t *testing.T, d time.Duration, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		if f() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// ---- jobs ----

// pkgTar builds a package tar in memory (manifest + a placeholder entry: the server never runs it).
func pkgTar(t *testing.T, name string, extra map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	files := map[string]string{
		"manifest.json": fmt.Sprintf(`{"name":%q,"version":"1","entry":"main.wasm","args":["--base"],"limits":{"max_memory_pages":512,"heartbeat_timeout_seconds":30},"checkpoint":{"supported":true}}`, name),
		"main.wasm":     "\x00asm\x01\x00\x00\x00",
	}
	for k, v := range extra {
		files[k] = v
	}
	// stable order: manifest first
	for _, n := range append([]string{"manifest.json", "main.wasm"}, keysExcept(files, "manifest.json", "main.wasm")...) {
		if err := tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: int64(len(files[n])), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(files[n]))
	}
	tw.Close()
	return buf.Bytes()
}

func keysExcept(m map[string]string, skip ...string) []string {
	var out []string
	for k := range m {
		skipIt := false
		for _, s := range skip {
			skipIt = skipIt || s == k
		}
		if !skipIt {
			out = append(out, k)
		}
	}
	return out
}

func (e *env) putBlob(data []byte) *pb.BlobRef {
	e.t.Helper()
	st, err := e.blob.Put(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	if err := st.Send(&pb.BlobChunk{Digest: blobs.DigestBytes(data), TotalSize: uint64(len(data)), Data: data, Eof: true}); err != nil {
		e.t.Fatal(err)
	}
	ref, err := st.CloseAndRecv()
	if err != nil {
		e.t.Fatalf("put blob: %v", err)
	}
	return ref
}

func (e *env) submit(mod func(*pb.JobSpec)) string {
	e.t.Helper()
	sp := &pb.JobSpec{Name: "job", Package: e.putBlob(pkgTar(e.t, "demo", nil)), Submitter: "tester",
		Eta: &pb.EtaFeatures{Version: 1, PackageName: "demo", PackageVersion: "1"}}
	if mod != nil {
		mod(sp)
	}
	r, err := e.jobs.Submit(context.Background(), &pb.SubmitRequest{Spec: sp})
	if err != nil {
		e.t.Fatalf("submit: %v", err)
	}
	return r.JobId
}

// ---- fake worker ----

type fw struct {
	t      *testing.T
	id     string
	name   string
	cancel context.CancelFunc
	stream pb.Coordinator_SessionClient
	in     chan *pb.ServerMessage
	end    chan error
}

func caps(cpu uint32, gpus int) *pb.Capabilities {
	c := &pb.Capabilities{
		Hostname: "host", Os: "linux", Arch: "amd64", Version: "test-1.2",
		Total:     &pb.Resources{CpuCores: 8, MemoryBytes: 16 << 30},
		Available: &pb.Resources{CpuCores: 8, MemoryBytes: 16 << 30, DiskFreeBytes: 100 << 30},
		CpuSlots:  cpu, MaxConcurrentJobs: cpu, AbiVersion: 1, Labels: map[string]string{"zone": "a"},
	}
	for i := 0; i < gpus; i++ {
		c.GpuSlots = append(c.GpuSlots, &pb.GPUSlot{Index: uint32(i), Info: &pb.GPUInfo{Name: fmt.Sprintf("Fake GPU %d", i), DeviceType: "discrete-gpu"}, MemoryBytes: 8 << 30})
	}
	if gpus > 0 {
		c.Gpu = c.GpuSlots[0].Info
	}
	return c
}

func (e *env) worker(id, name string, c *pb.Capabilities) *fw {
	e.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	st, err := pb.NewCoordinatorClient(e.dial(tokWorker)).Session(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	f := &fw{t: e.t, id: id, name: name, cancel: cancel, stream: st, in: make(chan *pb.ServerMessage, 4096), end: make(chan error, 1)}
	go func() {
		for {
			m, err := st.Recv()
			if err != nil {
				f.end <- err
				close(f.in)
				return
			}
			f.in <- m
		}
	}()
	f.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_Hello{Hello: &pb.Hello{WorkerId: id, Name: name, Caps: c}}})
	if m := f.recv(); m.GetWelcome() == nil {
		e.t.Fatalf("expected Welcome, got %v", m)
	}
	e.t.Cleanup(cancel)
	return f
}

func (f *fw) send(m *pb.WorkerMessage) {
	f.t.Helper()
	if err := f.stream.Send(m); err != nil {
		f.t.Fatalf("worker send: %v", err)
	}
}

func (f *fw) recv() *pb.ServerMessage {
	f.t.Helper()
	select {
	case m, ok := <-f.in:
		if !ok {
			f.t.Fatalf("worker %s: stream ended: %v", f.id, <-f.end)
		}
		return m
	case <-time.After(5 * time.Second):
		f.t.Fatalf("worker %s: timed out waiting for a server message", f.id)
	}
	return nil
}

func (f *fw) offer() *pb.JobOffer {
	f.t.Helper()
	for {
		m := f.recv()
		if o := m.GetOffer(); o != nil {
			return o
		}
	}
}

func (f *fw) run(o *pb.JobOffer) {
	f.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_JobAck{JobAck: &pb.JobAck{JobId: o.JobId, Attempt: o.Attempt, Accepted: true}}})
	f.phase(o, pb.JobPhase_PHASE_STAGING)
	f.phase(o, pb.JobPhase_PHASE_RUNNING)
}

func (f *fw) phase(o *pb.JobOffer, p pb.JobPhase) {
	f.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_JobState{JobState: &pb.JobState{JobId: o.JobId, Attempt: o.Attempt, Phase: p}}})
}

func (f *fw) event(o *pb.JobOffer, js string) {
	f.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_Event{Event: &pb.JobEvent{JobId: o.JobId, Attempt: o.Attempt, Json: []byte(js)}}})
}

func (f *fw) output(o *pb.JobOffer, stream, line string) {
	b, _ := json.Marshal(map[string]any{"ts": time.Now().UTC().Format(time.RFC3339Nano), "type": "guest_output", "stream": stream, "line": line})
	f.event(o, string(b))
}

func (f *fw) result(o *pb.JobOffer, exit int32, reason string) {
	f.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_Result{Result: &pb.JobResult{JobId: o.JobId, Attempt: o.Attempt, ExitCode: exit, Reason: reason, ActiveMs: 1500}}})
	for {
		m := f.recv()
		if m.GetResultAck() != nil {
			return
		}
	}
}

func (f *fw) status(h *pb.Health) {
	f.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_Status{Status: &pb.Status{
		Available: &pb.Resources{CpuCores: 8, MemoryBytes: 8 << 30, DiskFreeBytes: 50 << 30}, Health: h}}})
}

func (f *fw) progress(o *pb.JobOffer, frac, remaining float64) {
	f.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_Progress{Progress: &pb.JobProgress{JobId: o.JobId, Attempt: o.Attempt,
		ElapsedActiveS: 3, HasFraction: true, Fraction: frac, RemainingKnown: true, RemainingP50S: remaining, RemainingP80S: remaining * 1.5, Basis: "progress"}}})
}

func goodHealth() *pb.Health {
	l1, l5 := 1.5, 1.0
	up := 3600.0
	rss := uint64(200 << 20)
	return &pb.Health{Load1: &l1, Load5: &l5, CpuCores: 8, MemTotalBytes: 16 << 30, MemAvailableBytes: 8 << 30,
		DiskTotalBytes: 500 << 30, DiskFreeBytes: 250 << 30, ProcessRssBytes: &rss, UptimeS: &up,
		GpuDevice: pb.GpuDeviceState_GPU_DEVICE_OK, Sampled: timestamppb.Now()}
}

// ---- HTTP client ----

type httpc struct {
	t   *testing.T
	e   *env
	c   *http.Client
	tok string // bearer token, if any
}

func (e *env) http(tok string) *httpc {
	jar, _ := cookiejar.New(nil)
	return &httpc{t: e.t, e: e, c: &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, tok: tok}
}

func (h *httpc) do(method, path string, body io.Reader, hdr map[string]string) (*http.Response, []byte) {
	h.t.Helper()
	req, err := http.NewRequest(method, h.e.ts.URL+path, body)
	if err != nil {
		h.t.Fatal(err)
	}
	if h.tok != "" {
		req.Header.Set("Authorization", "Bearer "+h.tok)
	}
	for k, v := range hdr {
		if k == "Host" {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	resp, err := h.c.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func (h *httpc) get(path string) (*http.Response, []byte) { return h.do("GET", path, nil, nil) }

func (h *httpc) getJSON(path string, v any) *http.Response {
	h.t.Helper()
	resp, b := h.get(path)
	if resp.StatusCode != 200 {
		h.t.Fatalf("GET %s: %d %s", path, resp.StatusCode, b)
	}
	if err := json.Unmarshal(b, v); err != nil {
		h.t.Fatalf("GET %s: %v\n%s", path, err, b)
	}
	return resp
}

func (h *httpc) login(tok string) *http.Response {
	h.t.Helper()
	b, _ := json.Marshal(map[string]string{"token": tok})
	resp, _ := h.do("POST", "/login", bytes.NewReader(b), map[string]string{"Content-Type": "application/json"})
	return resp
}

func contains(s string, subs ...string) bool {
	for _, x := range subs {
		if !strings.Contains(s, x) {
			return false
		}
	}
	return true
}
