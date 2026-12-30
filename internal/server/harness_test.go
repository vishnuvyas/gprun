package server

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"gpurun/internal/blobs"
	"gpurun/internal/pb"
	"gpurun/internal/rpcauth"
)

const (
	wtok = "worker-token"
	stok = "submit-token"
)

type env struct {
	t    *testing.T
	dir  string
	cfg  Config
	srv  *Server
	gs   *grpc.Server
	lis  *bufconn.Listener
	mu   sync.Mutex
	conn []*grpc.ClientConn
	jobs pb.JobsClient
	blob pb.BlobsClient
	nowM sync.Mutex
	off  time.Duration // injected clock offset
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

func newEnv(t *testing.T, mod func(*Config)) *env {
	t.Helper()
	e := &env{t: t, dir: t.TempDir()}
	e.cfg = Config{
		DataDir: e.dir, WorkerToken: wtok, SubmitToken: stok,
		StatusInterval: time.Minute, ReconnectGrace: 5 * time.Second, RejectCooldown: 30 * time.Second,
		Now: e.now,
	}
	e.cfg.Store = os.Getenv("GPURUN_TEST_STORE") // "" = default (sqlite); "files" runs the suite on the deprecated backend
	if mod != nil {
		mod(&e.cfg)
	}
	e.start()
	t.Cleanup(e.stop)
	return e
}

func (e *env) start() {
	srv, err := New(e.cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	e.srv = srv
	e.lis = bufconn.Listen(1 << 20)
	e.gs = grpc.NewServer(srv.GRPCOptions()...)
	srv.Register(e.gs)
	go e.gs.Serve(e.lis)
	e.jobs = pb.NewJobsClient(e.dial(stok))
	e.blob = pb.NewBlobsClient(e.dial(stok))
}

func (e *env) stop() {
	if e.srv == nil {
		return
	}
	e.srv.Close()
	e.gs.Stop()
	e.mu.Lock()
	for _, c := range e.conn {
		c.Close()
	}
	e.conn = nil
	e.mu.Unlock()
	e.srv = nil
}

func (e *env) restart() {
	e.stop()
	e.start()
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
		time.Sleep(3 * time.Millisecond)
	}
}

// ---- blobs / jobs helpers ----

func (e *env) putBlob(data []byte) *pb.BlobRef {
	e.t.Helper()
	return putBlobVia(e.t, e.blob, data)
}

func putBlobVia(t *testing.T, c pb.BlobsClient, data []byte) *pb.BlobRef {
	t.Helper()
	st, err := c.Put(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	d := blobs.DigestBytes(data)
	if err := st.Send(&pb.BlobChunk{Digest: d, TotalSize: uint64(len(data)), Data: data, Eof: true}); err != nil {
		t.Fatal(err)
	}
	ref, err := st.CloseAndRecv()
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	return ref
}

func (e *env) spec(mod func(*pb.JobSpec)) *pb.JobSpec {
	sp := &pb.JobSpec{Name: "job", Package: e.putBlob([]byte("package-bytes")), Submitter: "tester"}
	if mod != nil {
		mod(sp)
	}
	return sp
}

func (e *env) submit(mod func(*pb.JobSpec)) string {
	e.t.Helper()
	r, err := e.jobs.Submit(context.Background(), &pb.SubmitRequest{Spec: e.spec(mod)})
	if err != nil {
		e.t.Fatalf("submit: %v", err)
	}
	return r.JobId
}

func (e *env) get(id string) *pb.JobInfo {
	e.t.Helper()
	ji, err := e.jobs.Get(context.Background(), &pb.JobRef{JobId: id})
	if err != nil {
		e.t.Fatalf("get %s: %v", id, err)
	}
	return ji
}

func (e *env) waitStatus(id string, want pb.JobStatus) *pb.JobInfo {
	e.t.Helper()
	var ji *pb.JobInfo
	eventually(e.t, 5*time.Second, "job "+id+" status "+want.String(), func() bool {
		ji = e.get(id)
		return ji.Status == want
	})
	return ji
}

func (e *env) watch(id string, from uint64, follow bool) []*pb.JobEvent {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	st, err := e.jobs.Watch(ctx, &pb.WatchRequest{JobId: id, FromSeq: from, Follow: follow})
	if err != nil {
		e.t.Fatal(err)
	}
	var out []*pb.JobEvent
	for {
		ev, err := st.Recv()
		if err == io.EOF {
			return out
		}
		if err != nil {
			e.t.Fatalf("watch: %v (after %d events)", err, len(out))
		}
		out = append(out, ev)
	}
}

func checkGapless(t *testing.T, evs []*pb.JobEvent, from uint64) {
	t.Helper()
	for i, ev := range evs {
		if ev.Seq != from+uint64(i)+1 {
			t.Fatalf("event %d has seq %d, want %d", i, ev.Seq, from+uint64(i)+1)
		}
	}
}

// stateTrail returns the "status" of every job_state event.
func stateTrail(evs []*pb.JobEvent) []string {
	var out []string
	for _, ev := range evs {
		var m struct{ Type, Status string }
		if json.Unmarshal(ev.Json, &m) == nil && m.Type == "job_state" {
			out = append(out, m.Status)
		}
	}
	return out
}

// ---- fake worker ----

type fw struct {
	t      *testing.T
	e      *env
	id     string
	name   string
	cancel context.CancelFunc
	stream pb.Coordinator_SessionClient
	in     chan *pb.ServerMessage
	end    chan error
	Hello  *pb.Hello
}

func defaultCaps() *pb.Capabilities {
	return &pb.Capabilities{
		Hostname: "host", Os: "darwin", Arch: "arm64",
		Total:             &pb.Resources{CpuCores: 8, MemoryBytes: 16 << 30},
		Available:         &pb.Resources{CpuCores: 8, MemoryBytes: 16 << 30},
		MaxConcurrentJobs: 1, AbiVersion: 1, Version: "test",
	}
}

func gpuCaps() *pb.Capabilities {
	c := defaultCaps()
	c.Gpu = &pb.GPUInfo{Name: "gpu", MaxBufferSize: 1 << 30}
	return c
}

// connectRaw dials the Coordinator with the worker token and sends hello (no waiting).
func (e *env) connectRaw(tok string, hello *pb.Hello) *fw {
	e.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	st, err := pb.NewCoordinatorClient(e.dial(tok)).Session(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	f := &fw{t: e.t, e: e, cancel: cancel, stream: st,
		in: make(chan *pb.ServerMessage, 4096), end: make(chan error, 1), Hello: hello}
	if hello != nil {
		f.id, f.name = hello.WorkerId, hello.Name
	}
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
	if hello != nil {
		f.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_Hello{Hello: hello}})
	}
	e.t.Cleanup(cancel)
	return f
}

// connect registers a worker and waits for Welcome.
func (e *env) connect(id string, caps *pb.Capabilities, mod func(*pb.Hello)) *fw {
	e.t.Helper()
	if caps == nil {
		caps = defaultCaps()
	}
	h := &pb.Hello{WorkerId: id, Name: "name-" + id, Caps: caps}
	if mod != nil {
		mod(h)
	}
	f := e.connectRaw(wtok, h)
	m := f.recv()
	if m.GetWelcome() == nil {
		e.t.Fatalf("expected Welcome, got %v", m)
	}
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
	m := f.recv()
	if m.GetOffer() == nil {
		f.t.Fatalf("worker %s: expected offer, got %v", f.id, m)
	}
	return m.GetOffer()
}

func (f *fw) cancelMsg() *pb.Cancel {
	f.t.Helper()
	m := f.recv()
	if m.GetCancel() == nil {
		f.t.Fatalf("worker %s: expected cancel, got %v", f.id, m)
	}
	return m.GetCancel()
}

func (f *fw) resultAck() *pb.ResultAck {
	f.t.Helper()
	m := f.recv()
	if m.GetResultAck() == nil {
		f.t.Fatalf("worker %s: expected result ack, got %v", f.id, m)
	}
	return m.GetResultAck()
}

func (f *fw) expectNothing(d time.Duration) {
	f.t.Helper()
	select {
	case m, ok := <-f.in:
		if ok {
			f.t.Fatalf("worker %s: unexpected message %v", f.id, m)
		}
		f.t.Fatalf("worker %s: stream ended unexpectedly: %v", f.id, <-f.end)
	case <-time.After(d):
	}
}

func (f *fw) ack(o *pb.JobOffer, ok bool, reason string) {
	f.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_JobAck{JobAck: &pb.JobAck{JobId: o.JobId, Attempt: o.Attempt, Accepted: ok, Reason: reason}}})
}

func (f *fw) phase(o *pb.JobOffer, p pb.JobPhase) {
	f.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_JobState{JobState: &pb.JobState{JobId: o.JobId, Attempt: o.Attempt, Phase: p}}})
}

func (f *fw) event(o *pb.JobOffer, seq uint64, js string) {
	f.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_Event{Event: &pb.JobEvent{JobId: o.JobId, Attempt: o.Attempt, Seq: seq, Json: []byte(js)}}})
}

func (f *fw) result(o *pb.JobOffer, exit int32, reason string, outs ...*pb.OutputFile) {
	f.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_Result{Result: &pb.JobResult{
		JobId: o.JobId, Attempt: o.Attempt, ExitCode: exit, Reason: reason, Outputs: outs}}})
}

func (f *fw) status(avail *pb.Resources) {
	f.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_Status{Status: &pb.Status{Available: avail}}})
}

func (f *fw) drop() { f.cancel() }

// run drives an offer through ack, staging and running.
func (f *fw) run(o *pb.JobOffer) {
	f.ack(o, true, "")
	f.phase(o, pb.JobPhase_PHASE_STAGING)
	f.phase(o, pb.JobPhase_PHASE_RUNNING)
}

func (e *env) waitStatusHeld(f *fw, id string, st pb.JobStatus) { e.waitStatus(id, st) }
