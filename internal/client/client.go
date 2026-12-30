package client

import (
	"cmp"
	"context"
	crand "crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tetratelabs/wazero"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
	"gpurun/internal/runner"

	"gpurun/internal/blobs"
	"gpurun/internal/blockcache"
	"gpurun/internal/events"
	"gpurun/internal/gpu"
	"gpurun/internal/node"
	"gpurun/internal/pb"
	"gpurun/internal/rpcauth"
	"gpurun/internal/shares"
	"gpurun/internal/slots"
)

const (
	defaultCacheBytes   = 20 << 30
	defaultStatusEvery  = 15
	stableSession       = 30 * time.Second
	defaultEventQueue   = 8192
	defaultOutputPoll   = 5 * time.Second
	defaultShutdownWait = 2 * time.Minute
	resultFlushWait     = 10 * time.Second
	logKeepWeeks        = events.DefaultKeepWeeks
)

type jobKey struct {
	id      string
	attempt uint32
}

func (k jobKey) String() string { return fmt.Sprintf("%s/%d", k.id, k.attempt) }

// worker is the state shared by every session and job of one Run.
type worker struct {
	cfg  Config
	log  *slog.Logger
	id   string
	name string

	workDir, jobsDir, logsDir, spoolDir string
	wasmCache                           wazero.CompilationCache // shared by all jobs; nil = off
	spool                               spool

	// Slots (DIST.md section 10). gpuDevs[i] is the device of GPU slot i of the table (each on its
	// own adapter, opened once); a job holding GPU slot i has exclusive use of gpuDevs[i], so
	// devices need no lock.
	slots    *slots.Table
	cpuSlots int
	gpuDevs  []gpu.Device
	gpuInfo  []node.GPUSlot // announced per GPU slot, same order as gpuDevs
	store    blobs.Store
	lazy     *blockcache.Cache // partial blobs of lazy inputs (never nil after newWorker)
	shares   *shares.Set       // configured shared file shares (never nil after newWorker)
	shareIdx *shares.Index     // verification results for shared inputs
	blobsC   pb.BlobsClient
	coord    pb.CoordinatorClient
	conn     *grpc.ClientConn

	bg     context.Context // cancelled when Run returns; bounds every background goroutine
	bgStop context.CancelFunc
	wg     sync.WaitGroup

	mu         sync.Mutex
	jobs       map[jobKey]*job
	deliveries map[jobKey]*delivery
	draining   bool
	stopping   bool
	drainedCh  chan struct{}
	drainOnce  sync.Once

	smu     sync.Mutex
	sess    *session
	changed chan struct{}

	stageMu sync.RWMutex // jobs hold RLock while staging/storing blobs; GC takes the write lock
	gcBusy  sync.Mutex

	staticCaps *pb.Capabilities
	forceExit  func(code int)

	health atomic.Pointer[pb.Health] // latest host sample (health.go), attached to every Status
}

var warmOnce sync.Once

// warmWazero builds (and discards) one runtime serially so wazero's lazily cached version string
// is written before concurrent jobs read it (a benign but -race-visible race in wazero 1.12).
func warmWazero() {
	warmOnce.Do(func() {
		ctx := context.Background()
		rt := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfigCompiler())
		rt.Close(ctx)
	})
}

// Run is the worker entry point; see api.go.
func Run(ctx context.Context, cfg Config) error {
	w, err := newWorker(cfg)
	if err != nil {
		return err
	}
	defer w.close()

	sessCtx, stopSess := context.WithCancel(context.Background())
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		w.sessionLoop(sessCtx)
	}()

	select {
	case <-ctx.Done():
		w.shutdown()
	case <-w.drainedCh:
		w.log.Info("drained: no jobs left, disconnecting")
		w.goodbye("drained")
	}
	stopSess()
	<-loopDone
	return nil
}

func newWorker(cfg Config) (*worker, error) {
	warmWazero()
	if cfg.CacheBytes == 0 {
		cfg.CacheBytes = defaultCacheBytes
	}
	if cfg.ReconnectMin <= 0 {
		cfg.ReconnectMin = 1000
	}
	if cfg.ReconnectMax <= 0 {
		cfg.ReconnectMax = 60000
	}
	if cfg.ReconnectMax < cfg.ReconnectMin {
		cfg.ReconnectMax = cfg.ReconnectMin
	}
	if cfg.Version == "" {
		cfg.Version = "dev"
	}
	if cfg.EventQueueSize <= 0 {
		cfg.EventQueueSize = defaultEventQueue
	}
	if cfg.OutputPollInterval <= 0 {
		cfg.OutputPollInterval = defaultOutputPoll
	}
	if cfg.ShutdownGrace <= 0 {
		cfg.ShutdownGrace = defaultShutdownWait
	}
	if cfg.StopUploadWait <= 0 {
		cfg.StopUploadWait = defaultStopUploadWait
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	w := &worker{
		cfg: cfg, log: log,
		jobs: map[jobKey]*job{}, deliveries: map[jobKey]*delivery{},
		drainedCh: make(chan struct{}), changed: make(chan struct{}),
		forceExit: os.Exit,
	}
	w.name = cfg.Name
	if w.name == "" {
		w.name, _ = os.Hostname()
		if w.name == "" {
			w.name = "worker"
		}
	}
	w.workDir = cfg.WorkDir
	if w.workDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("client: no work dir: %w", err)
		}
		w.workDir = filepath.Join(home, ".gpurun", "worker")
	}
	var err error
	if w.workDir, err = filepath.Abs(w.workDir); err != nil {
		return nil, err
	}
	w.jobsDir = filepath.Join(w.workDir, "jobs")
	w.logsDir = filepath.Join(w.workDir, "logs")
	w.spoolDir = filepath.Join(w.workDir, "spool")
	w.spool = spool{w.spoolDir}
	for _, d := range []string{w.workDir, w.logsDir, w.spoolDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("client: %w", err)
		}
	}
	// Jobs never survive a process restart: clear leftovers.
	os.RemoveAll(w.jobsDir)
	if err := os.MkdirAll(w.jobsDir, 0o700); err != nil {
		return nil, fmt.Errorf("client: %w", err)
	}
	if w.id, err = loadWorkerID(filepath.Join(w.workDir, "worker-id")); err != nil {
		return nil, fmt.Errorf("client: worker id: %w", err)
	}
	if w.store, err = blobs.Open(filepath.Join(w.workDir, "blobs")); err != nil {
		return nil, fmt.Errorf("client: blob store: %w", err)
	}
	if w.shares, err = shares.New(cfg.Shares); err != nil {
		return nil, fmt.Errorf("client: %w", err)
	}
	w.shareIdx = shares.OpenIndex(filepath.Join(w.workDir, "shares-index.json"))
	if c, err := runner.OpenCompilationCache(cmp.Or(cfg.WasmCacheDir, filepath.Join(w.workDir, "wasm-cache"))); err != nil {
		log.Warn("compiled-wasm cache disabled", "err", err)
	} else {
		w.wasmCache = c
	}
	if n, err := events.Prune(w.logsDir, logKeepWeeks, time.Now()); err != nil {
		log.Warn("pruning old run logs", "err", err)
	} else if n > 0 {
		log.Info("pruned old run logs", "files", n)
	}

	// CPU slots: explicit, else the deprecated --max-jobs alias, else one per usable core.
	switch {
	case cfg.CPUSlots > 0:
		w.cpuSlots = cfg.CPUSlots
	case cfg.MaxJobs > 0:
		w.cpuSlots = cfg.MaxJobs
	default:
		w.cpuSlots = node.DefaultCPUSlots(cfg.ReserveCores)
	}
	// GPU slots: one device per selected adapter, opened once and kept for the process lifetime.
	if err := w.openGPUs(); err != nil {
		return nil, err
	}
	adapters := make([]int, len(w.gpuInfo))
	for i, g := range w.gpuInfo {
		adapters[i] = g.Index
	}
	w.slots = slots.New(w.cpuSlots, adapters)

	w.staticCaps = w.capabilities()
	w.bg, w.bgStop = context.WithCancel(context.Background())
	if err := w.dial(); err != nil {
		w.bgStop()
		w.closeGPUs()
		return nil, err
	}
	if w.lazy, err = w.newLazyCache(); err != nil {
		w.bgStop()
		w.conn.Close()
		w.closeGPUs()
		return nil, fmt.Errorf("client: lazy cache: %w", err)
	}

	// Results spooled by a previous process: deliver them (they are listed in every Hello).
	for _, res := range w.spool.load(log) {
		w.startDelivery(res, nil)
	}
	go w.gc()
	w.startHealth()
	log.Info("worker ready", "id", w.id, "name", w.name, "cpu_slots", w.cpuSlots, "gpu_slots", len(w.gpuDevs), "work_dir", w.workDir)
	return w, nil
}

// openGPUs creates the device of every selected GPU adapter. A worker that cannot open any
// (no adapter, no cgo, driver trouble) is simply CPU-only; an explicit selection naming an
// adapter that does not exist is a configuration error.
func (w *worker) openGPUs() error {
	cfg := w.cfg
	sel, err := gpu.ParseSelection(cfg.GPUSlots)
	if err != nil {
		return fmt.Errorf("client: gpu slots: %w", err)
	}
	if cfg.NoGPU || (!sel.Auto && len(sel.Indices) == 0) {
		return nil
	}
	prov := cfg.GPUs
	if prov == nil {
		if cfg.NewDevice != nil {
			prov = gpu.FuncProvider(cfg.NewDevice)
		} else {
			prov = gpu.WGPUProvider{}
		}
	}
	all, err := prov.Adapters()
	if err != nil {
		if !sel.Auto {
			return fmt.Errorf("client: listing gpu adapters: %w", err)
		}
		w.log.Error("listing GPU adapters: running as a CPU-only worker", "err", err)
		return nil
	}
	picked, err := sel.Pick(all)
	if err != nil {
		if !sel.Auto {
			return fmt.Errorf("client: %w", err)
		}
		w.log.Error("selecting GPU adapters: running as a CPU-only worker", "err", err)
		return nil
	}
	for _, a := range picked {
		d, err := prov.Open(a.Index)
		if err != nil || d == nil {
			w.log.Error("opening GPU adapter; it gets no slot", "adapter", a.Index, "name", a.Info.Name, "err", err)
			continue
		}
		w.gpuDevs = append(w.gpuDevs, d)
		w.gpuInfo = append(w.gpuInfo, node.GPUSlot{Index: a.Index, Info: d.Info()})
	}
	return nil
}

func (w *worker) closeGPUs() {
	for _, d := range w.gpuDevs {
		d.Close()
	}
	w.gpuDevs = nil
}

func (w *worker) close() {
	w.bgStop()
	w.wg.Wait()
	if w.lazy != nil {
		w.lazy.Close()
	}
	if w.wasmCache != nil {
		w.wasmCache.Close(context.Background())
	}
	if w.conn != nil {
		w.conn.Close()
	}
	w.closeGPUs()
}

func loadWorkerID(path string) (string, error) {
	if b, err := os.ReadFile(path); err == nil {
		if id := strings.TrimSpace(string(b)); id != "" {
			return id, nil
		}
	}
	var r [16]byte
	if _, err := crand.Read(r[:]); err != nil {
		return "", err
	}
	h := hex.EncodeToString(r[:])
	id := h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(id+"\n"), 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		return "", err
	}
	return id, nil
}

// dial prepares the (lazy) gRPC client connection shared by sessions and blob transfers.
func (w *worker) dial() error {
	cfg := w.cfg
	target := cfg.ServerAddr
	if target == "" {
		target = "passthrough:///gpurun"
	}
	opts := []grpc.DialOption{
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: 30 * time.Second, Timeout: 20 * time.Second, PermitWithoutStream: true}),
		grpc.WithConnectParams(grpc.ConnectParams{
			Backoff: backoff.Config{
				BaseDelay:  time.Duration(cfg.ReconnectMin) * time.Millisecond,
				Multiplier: 1.6, Jitter: 0.2,
				MaxDelay: time.Duration(cfg.ReconnectMax) * time.Millisecond,
			},
			MinConnectTimeout: 10 * time.Second,
		}),
	}
	if cfg.Insecure {
		opts = append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	} else {
		tc := cfg.TLS
		if tc == nil {
			tc = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		opts = append(opts, grpc.WithTransportCredentials(credentials.NewTLS(tc)))
	}
	if cfg.Token != "" {
		opts = append(opts, grpc.WithPerRPCCredentials(rpcauth.ClientCreds(cfg.Token, !cfg.Insecure)))
	}
	opts = append(opts, cfg.DialOptions...)
	conn, err := grpc.NewClient(target, opts...)
	if err != nil {
		return fmt.Errorf("client: dial %s: %w", target, err)
	}
	w.conn = conn
	w.blobsC = pb.NewBlobsClient(conn)
	w.coord = pb.NewCoordinatorClient(conn)
	return nil
}

// ---------- sessions ----------

// session is one live Coordinator.Session stream. All writes go through out and a single
// writer goroutine (stream.Send is not concurrency-safe).
type session struct {
	stream  pb.Coordinator_SessionClient
	out     chan *pb.WorkerMessage
	done    chan struct{}
	closing chan struct{}
	wdone   chan struct{}
	cancel  context.CancelFunc
	once    sync.Once
	cOnce   sync.Once
	err     error
}

var errSessionClosed = errors.New("session closed")

func (s *session) fail(err error) {
	s.once.Do(func() {
		s.err = err
		close(s.done)
		s.cancel()
	})
}

// send queues m, blocking while the outbound queue is full.
func (s *session) send(ctx context.Context, m *pb.WorkerMessage) error {
	select {
	case <-s.done:
		return errSessionClosed
	default:
	}
	select {
	case s.out <- m:
		return nil
	case <-s.done:
		return errSessionClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}

// trySend queues m unless the queue is full or the session is over.
func (s *session) trySend(m *pb.WorkerMessage) bool {
	select {
	case <-s.done:
		return false
	default:
	}
	select {
	case s.out <- m:
		return true
	default:
		return false
	}
}

func (s *session) writer() {
	defer close(s.wdone)
	for {
		select {
		case m := <-s.out:
			if err := s.stream.Send(m); err != nil {
				s.fail(err)
				return
			}
		case <-s.closing:
			for {
				select {
				case m := <-s.out:
					if err := s.stream.Send(m); err != nil {
						s.fail(err)
						return
					}
				default:
					s.stream.CloseSend()
					return
				}
			}
		case <-s.done:
			return
		}
	}
}

// flushClose lets the writer drain what is queued, half-closes the stream, and then waits (up to
// timeout in total) for the server to finish the stream. Cancelling the stream before the server
// has read everything would reset it and discard data still buffered in the transport (e.g. an
// ack queued just before a Goodbye).
func (s *session) flushClose(timeout time.Duration) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	s.cOnce.Do(func() { close(s.closing) })
	select {
	case <-s.wdone:
	case <-deadline.C:
		return
	}
	select {
	case <-s.done:
	case <-deadline.C:
	}
}

func (w *worker) setSession(s *session) {
	w.smu.Lock()
	w.sess = s
	close(w.changed)
	w.changed = make(chan struct{})
	w.smu.Unlock()
}

func (w *worker) currentSession() *session {
	w.smu.Lock()
	defer w.smu.Unlock()
	if w.sess != nil {
		select {
		case <-w.sess.done:
			return nil
		default:
		}
	}
	return w.sess
}

// waitSession blocks until a session other than `dead` is established.
func (w *worker) waitSession(ctx context.Context, dead *session) (*session, error) {
	for {
		w.smu.Lock()
		s, ch := w.sess, w.changed
		w.smu.Unlock()
		if s != nil && s != dead {
			return s, nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

type rejectError struct {
	reason     string
	retryAfter time.Duration
}

func (e *rejectError) Error() string { return "server rejected the session: " + e.reason }

func (w *worker) sessionLoop(ctx context.Context) {
	min := time.Duration(w.cfg.ReconnectMin) * time.Millisecond
	max := time.Duration(w.cfg.ReconnectMax) * time.Millisecond
	delay := min
	for ctx.Err() == nil {
		lasted, err := w.runSession(ctx)
		if ctx.Err() != nil {
			return
		}
		if lasted > stableSession {
			delay = min
		}
		if w.isStopping() && w.numJobs() == 0 && w.numDeliveries() == 0 {
			return // said Goodbye: do not reappear as a live worker
		}
		wait := jitter(delay)
		var rej *rejectError
		switch {
		case errors.As(err, &rej):
			w.log.Warn("session rejected", "reason", rej.reason, "retry_after", rej.retryAfter)
			if rej.retryAfter > wait {
				wait = rej.retryAfter
			}
		case status.Code(err) == codes.Unauthenticated || status.Code(err) == codes.PermissionDenied:
			w.log.Error("server refused our credentials; retrying", "err", err)
			wait = max
		case err != nil:
			w.log.Warn("session ended", "err", err, "reconnect_in", wait.Round(time.Millisecond))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		if delay *= 2; delay > max {
			delay = max
		}
	}
}

// jitter returns d scaled by a random factor in [0.5, 1.0].
func jitter(d time.Duration) time.Duration {
	return d/2 + time.Duration(rand.Int64N(int64(d/2)+1))
}

// runSession dials once and serves the session until it breaks. lasted is how long the
// session was up after Welcome (0 if it never was).
func (w *worker) runSession(ctx context.Context) (lasted time.Duration, err error) {
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := w.coord.Session(sctx)
	if err != nil {
		return 0, err
	}
	hello := w.hello()
	if err := stream.Send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_Hello{Hello: hello}}); err != nil {
		return 0, err
	}
	first, err := stream.Recv()
	if err != nil {
		return 0, err
	}
	var welcome *pb.Welcome
	switch m := first.GetMsg().(type) {
	case *pb.ServerMessage_Welcome:
		welcome = m.Welcome
	case *pb.ServerMessage_Reject:
		return 0, &rejectError{reason: m.Reject.GetReason(), retryAfter: time.Duration(m.Reject.GetRetryAfterS()) * time.Second}
	default:
		return 0, fmt.Errorf("unexpected first server message %T", m)
	}
	if welcome == nil {
		return 0, errors.New("empty welcome")
	}
	s := &session{
		stream: stream, out: make(chan *pb.WorkerMessage, 1024),
		done: make(chan struct{}), closing: make(chan struct{}), wdone: make(chan struct{}), cancel: cancel,
	}
	go s.writer()
	upSince := time.Now()
	interval := time.Duration(welcome.GetStatusIntervalS()) * time.Second
	if interval <= 0 {
		interval = defaultStatusEvery * time.Second
	}
	w.log.Info("connected", "session", welcome.GetSessionId(), "server_version", welcome.GetServerVersion(), "status_interval", interval)
	w.setSession(s)
	go w.statusLoop(s, interval)

	defer func() {
		s.fail(err)
		w.smu.Lock()
		if w.sess == s {
			w.sess = nil
			close(w.changed)
			w.changed = make(chan struct{})
		}
		w.smu.Unlock()
		<-s.wdone
		lasted = time.Since(upSince)
	}()

	for {
		m, rerr := stream.Recv()
		if rerr != nil {
			if rerr == io.EOF {
				rerr = errors.New("server closed the session")
			}
			return 0, rerr
		}
		w.dispatch(s, m)
	}
}

func (w *worker) hello() *pb.Hello {
	h := &pb.Hello{WorkerId: w.id, Name: w.name, Caps: w.capabilities()}
	w.mu.Lock()
	defer w.mu.Unlock()
	for k, j := range w.jobs {
		h.Running = append(h.Running, &pb.RunningJob{JobId: k.id, Attempt: k.attempt, Phase: j.phase(), Slots: j.assignment()})
	}
	for k := range w.deliveries {
		h.UnackedResults = append(h.UnackedResults, k.String())
	}
	return h
}

func (w *worker) capabilities() *pb.Capabilities {
	c := node.Capabilities(nil, node.Options{Name: w.name, WorkDir: w.workDir, Version: w.cfg.Version,
		CPUSlots: w.cpuSlots, GPUSlots: w.gpuInfo, Labels: w.cfg.Labels})
	if c == nil {
		c = &pb.Capabilities{}
	}
	if names := w.shares.Names(); len(names) > 0 {
		c.Shares = map[string]bool{}
		for _, n := range names {
			c.Shares[n] = true // read-only: the worker never writes to a share
		}
	}
	return c
}

func (w *worker) statusLoop(s *session, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		w.mu.Lock()
		n := len(w.jobs)
		w.mu.Unlock()
		fc, fg := w.slots.Free()
		s.trySend(&pb.WorkerMessage{Msg: &pb.WorkerMessage_Status{Status: &pb.Status{
			Available: node.Available(w.workDir), RunningJobs: uint32(n), Load1: node.Load1(),
			FreeCpuSlots: uint32(fc), FreeGpuSlots: uint32(fg), Health: w.health.Load(),
		}}})
		select {
		case <-s.done:
			return
		case <-w.bg.Done():
			return
		case <-t.C:
		}
	}
}

// dispatch handles one server message. It must never panic on garbage.
func (w *worker) dispatch(s *session, m *pb.ServerMessage) {
	defer func() {
		if r := recover(); r != nil {
			w.log.Error("panic handling server message", "panic", r)
		}
	}()
	switch x := m.GetMsg().(type) {
	case *pb.ServerMessage_Offer:
		w.onOffer(s, x.Offer)
	case *pb.ServerMessage_Cancel:
		w.onCancel(x.Cancel)
	case *pb.ServerMessage_ResultAck:
		w.onResultAck(x.ResultAck)
	case *pb.ServerMessage_PauseJob:
		w.onPause(x.PauseJob)
	case *pb.ServerMessage_ResumeJob:
		w.onResume(x.ResumeJob)
	case *pb.ServerMessage_CheckpointRequest:
		w.onCheckpointRequest(s, x.CheckpointRequest)
	case *pb.ServerMessage_StopJob:
		w.onStopJob(s, x.StopJob)
	case *pb.ServerMessage_Drain:
		w.log.Info("server requested drain", "reason", x.Drain.GetReason())
		w.mu.Lock()
		w.draining = true
		w.mu.Unlock()
		w.checkDrained()
	case *pb.ServerMessage_Ping:
		// liveness only
	case *pb.ServerMessage_Reject:
		w.log.Warn("server rejected mid-session", "reason", x.Reject.GetReason())
		s.fail(&rejectError{reason: x.Reject.GetReason(), retryAfter: time.Duration(x.Reject.GetRetryAfterS()) * time.Second})
	case *pb.ServerMessage_Welcome:
		// a repeated welcome is harmless
	case nil:
		w.log.Warn("empty server message ignored")
	default:
		w.log.Warn("unknown server message ignored", "type", fmt.Sprintf("%T", x))
	}
}

// ---------- drain & shutdown ----------

func (w *worker) checkDrained() {
	w.mu.Lock()
	ok := w.draining && len(w.jobs) == 0 && len(w.deliveries) == 0
	w.mu.Unlock()
	if ok {
		w.drainOnce.Do(func() { close(w.drainedCh) })
	}
}

func (w *worker) goodbye(reason string) {
	if s := w.currentSession(); s != nil {
		s.send(w.bg, &pb.WorkerMessage{Msg: &pb.WorkerMessage_Goodbye{Goodbye: &pb.Goodbye{Reason: reason}}})
		s.flushClose(5 * time.Second)
	}
}

// shutdown is the graceful stop after the caller's context was cancelled.
func (w *worker) shutdown() {
	w.log.Info("shutting down")
	w.mu.Lock()
	w.stopping = true
	var running []*job
	for _, j := range w.jobs {
		running = append(running, j)
	}
	w.mu.Unlock()

	if s := w.currentSession(); s != nil {
		s.send(w.bg, &pb.WorkerMessage{Msg: &pb.WorkerMessage_Goodbye{Goodbye: &pb.Goodbye{Reason: "shutdown"}}})
	}
	var deadline, cancelAt time.Time
	if !w.cfg.FinishJobs {
		// Checkpoint-capable jobs are asked to stop (checkpoint, exit 75): the server re-queues them
		// with that checkpoint and nothing is lost. They get 3/4 of the grace; whatever is still running
		// then, and every job that cannot checkpoint, is cancelled as before (reported worker_shutdown).
		asked := w.stopForShutdown(running)
		isAsked := map[*job]bool{}
		for _, j := range asked {
			isAsked[j] = true
		}
		for _, j := range running {
			if !isAsked[j] {
				j.requestCancel("worker_shutdown")
			}
		}
		now := time.Now()
		deadline = now.Add(w.cfg.ShutdownGrace)
		if len(asked) > 0 {
			cancelAt = now.Add(w.cfg.ShutdownGrace * 3 / 4)
		}
	}
	for w.numJobs() > 0 {
		if !cancelAt.IsZero() && time.Now().After(cancelAt) {
			w.log.Warn("jobs did not stop for the shutdown in time; cancelling them")
			for _, j := range running {
				if j.getEnd() == nil {
					j.requestCancel("worker_shutdown")
				}
			}
			cancelAt = time.Time{}
		}
		if !deadline.IsZero() && time.Now().After(deadline) {
			w.log.Warn("jobs did not stop within the shutdown grace; abandoning them")
			for _, j := range running {
				j.hardStop()
			}
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Give acknowledgements a chance while the session is still up.
	flush := time.Now().Add(resultFlushWait)
	for time.Now().Before(flush) && w.numDeliveries() > 0 && w.currentSession() != nil {
		time.Sleep(20 * time.Millisecond)
	}
	if s := w.currentSession(); s != nil {
		s.flushClose(5 * time.Second)
	}
}

func (w *worker) isStopping() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stopping
}

func (w *worker) numJobs() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.jobs)
}

func (w *worker) numDeliveries() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.deliveries)
}

// gc trims the local blob cache to the configured size, never touching blobs used by running
// jobs or by results still waiting for an acknowledgement.
func (w *worker) gc() {
	if w.cfg.CacheBytes < 0 {
		return
	}
	if !w.gcBusy.TryLock() {
		return
	}
	defer w.gcBusy.Unlock()
	if !w.stageMu.TryLock() { // a job is staging blobs right now; the next job end retries
		return
	}
	defer w.stageMu.Unlock()
	protect := map[string]bool{}
	w.mu.Lock()
	for _, j := range w.jobs {
		for _, d := range j.digests {
			protect[d] = true
		}
		for _, d := range j.protected() { // checkpoints this job took: kept while it runs
			protect[d] = true
		}
	}
	for _, d := range w.deliveries {
		for _, o := range d.res.Outputs {
			protect[o.GetBlob().GetDigest()] = true
		}
	}
	w.mu.Unlock()
	if w.lazy != nil {
		// Partial lazy blobs share the cache budget with complete blobs. They go first (LRU, never
		// one a job holds); a partial idle for a week goes regardless.
		room := w.cfg.CacheBytes - w.store.TotalSize()
		if room < 0 {
			room = 0
		}
		if n := w.lazy.GC(room, protect); n > 0 {
			w.log.Info("lazy partial gc", "evicted", n)
		}
	}
	limit := w.cfg.CacheBytes
	if w.lazy != nil {
		if limit -= w.lazy.TotalBytes(); limit < 0 {
			limit = 0
		}
	}
	if n, err := w.store.GC(limit, protect); err != nil {
		w.log.Warn("blob cache gc", "err", err)
	} else if n > 0 {
		w.log.Info("blob cache gc", "evicted", n)
	}
}
