package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/protobuf/encoding/protojson"

	"gpurun/internal/blobs"
	"gpurun/internal/pb"
	"gpurun/internal/rpcauth"
)

const (
	maxMsgSize     = 16 << 20
	blobUnusedFor  = 7 * 24 * time.Hour
	retentionEvery = 24 * time.Hour
)

// Server is the gpurun coordination server.
type Server struct {
	cfg Config
	log *slog.Logger
	now func() time.Time

	store   blobs.Store
	tstore  *trackStore
	blobSvc *blobs.Service

	mu       sync.Mutex
	jobs     map[string]*job
	order    []*job // by created time ascending
	queue    []*job // QUEUED jobs, FIFO
	workers  map[string]*worker
	orphans  map[*job]struct{}
	sessions map[*session]struct{}
	closing  bool
	closed   bool // Close finished: no more disk writes

	wakeCh    chan struct{}
	closingCh chan struct{}
	wg        sync.WaitGroup
	closeOnce sync.Once

	retainMu      sync.Mutex
	lastRetention time.Time
	retaining     bool

	bmu       sync.Mutex
	blobUse   map[string]time.Time
	blobDirty bool
}

// New opens (and recovers) the state under cfg.DataDir and starts the scheduler and maintenance loops.
func New(cfg Config) (*Server, error) {
	if cfg.DataDir == "" {
		return nil, errors.New("server: DataDir is required")
	}
	if !cfg.AllowNoAuth && (cfg.WorkerToken == "" || cfg.SubmitToken == "") {
		return nil, errors.New("server: WorkerToken and SubmitToken are required unless AllowNoAuth is set")
	}
	if cfg.StatusInterval <= 0 {
		cfg.StatusInterval = 15 * time.Second
	}
	if cfg.ReconnectGrace <= 0 {
		cfg.ReconnectGrace = 15 * time.Minute
	}
	if cfg.RejectCooldown <= 0 {
		cfg.RejectCooldown = 30 * time.Second
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = 3
	}
	if cfg.DefaultMaxOutputBytes == 0 {
		cfg.DefaultMaxOutputBytes = 4 << 30
	}
	if cfg.KeepWeeks < 0 {
		cfg.KeepWeeks = 0
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	s := &Server{
		cfg: cfg, log: cfg.Logger, now: cfg.Now,
		jobs: map[string]*job{}, workers: map[string]*worker{}, orphans: map[*job]struct{}{},
		sessions: map[*session]struct{}{}, wakeCh: make(chan struct{}, 1), closingCh: make(chan struct{}),
		blobUse: map[string]time.Time{},
	}
	if err := os.MkdirAll(s.jobsDir(), 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(cfg.DataDir, "state"), 0o755); err != nil {
		return nil, err
	}
	store, err := blobs.Open(filepath.Join(cfg.DataDir, "blobs"))
	if err != nil {
		return nil, fmt.Errorf("server: open blob store: %w", err)
	}
	s.store = store
	s.tstore = &trackStore{Store: store, s: s}
	s.blobSvc = &blobs.Service{Store: s.tstore}
	s.loadBlobUse()
	if err := s.loadJobs(); err != nil {
		return nil, err
	}
	s.retain() // startup retention pass
	s.wg.Add(2)
	go s.schedLoop()
	go s.maintainLoop()
	s.wake()
	return s, nil
}

// BlobStats are cumulative counters of what the Blobs service has served (bytes, Get and range-Get
// calls): how much of a blob a lazy job really pulled.
func (s *Server) BlobStats() blobs.ServiceStats { return s.blobSvc.Stats() }

// Register adds the Coordinator, Jobs and Blobs services to gs.
func (s *Server) Register(gs *grpc.Server) {
	pb.RegisterCoordinatorServer(gs, &coordSvc{s: s})
	pb.RegisterJobsServer(gs, &jobsSvc{s: s})
	pb.RegisterBlobsServer(gs, s.blobSvc)
}

// GRPCOptions returns the server options Serve uses: TLS credentials, auth interceptors,
// keepalive enforcement (client pings every >= 10 s are allowed even without streams) and message sizes.
func (s *Server) GRPCOptions() []grpc.ServerOption {
	opts := []grpc.ServerOption{
		grpc.MaxRecvMsgSize(maxMsgSize),
		grpc.MaxSendMsgSize(maxMsgSize),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 10 * time.Second, PermitWithoutStream: true}),
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: time.Minute, Timeout: 20 * time.Second}),
	}
	if s.cfg.TLS != nil {
		opts = append(opts, grpc.Creds(credentials.NewTLS(s.cfg.TLS)))
	}
	if !s.cfg.AllowNoAuth {
		toks := rpcauth.Tokens{}
		toks[s.cfg.WorkerToken] |= rpcauth.RoleWorker
		toks[s.cfg.SubmitToken] |= rpcauth.RoleSubmit
		u, st := rpcauth.ServerInterceptors(toks)
		opts = append(opts, grpc.ChainUnaryInterceptor(u), grpc.ChainStreamInterceptor(st))
	}
	return opts
}

// Serve serves on lis until ctx is done, then stops gracefully (hard stop after a short timeout).
func (s *Server) Serve(ctx context.Context, lis net.Listener) error {
	gs := grpc.NewServer(s.GRPCOptions()...)
	s.Register(gs)
	errc := make(chan error, 1)
	go func() { errc <- gs.Serve(lis) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	s.shutdown() // end long-lived streams so GracefulStop can finish
	stopped := make(chan struct{})
	go func() { gs.GracefulStop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		gs.Stop()
	}
	<-errc
	return nil
}

// shutdown ends all sessions and watches (idempotent).
func (s *Server) shutdown() {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closing = true
		close(s.closingCh)
		for ss := range s.sessions {
			ss.close(nil, false)
		}
		s.mu.Unlock()
	})
}

// Close stops background work and flushes state. Safe to call more than once.
func (s *Server) Close() error {
	s.shutdown()
	s.wg.Wait()
	s.mu.Lock()
	for _, j := range s.jobs {
		j.log.closeWriters()
	}
	s.closed = true
	s.mu.Unlock()
	return s.flushBlobUse()
}

func (s *Server) tickInterval() time.Duration {
	t := time.Second
	for _, d := range []time.Duration{s.cfg.StatusInterval / 4, s.cfg.ReconnectGrace / 4} {
		if d < t {
			t = d
		}
	}
	if t < 2*time.Millisecond {
		t = 2 * time.Millisecond
	}
	return t
}

func (s *Server) maintainLoop() {
	defer s.wg.Done()
	t := time.NewTicker(s.tickInterval())
	defer t.Stop()
	blobFlush := time.Now()
	for {
		select {
		case <-t.C:
			s.tick()
			if time.Since(blobFlush) > time.Minute {
				blobFlush = time.Now()
				s.flushBlobUse()
			}
		case <-s.closingCh:
			return
		}
	}
}

func (s *Server) tick() {
	s.mu.Lock()
	now := s.now()
	limit := 3 * s.cfg.StatusInterval
	for sess := range s.sessions {
		w := sess.w
		if w == nil || w.sess != sess {
			continue
		}
		if last := time.Unix(0, sess.lastRecv.Load()); now.Sub(last) > limit {
			s.log.Warn("worker lost: no messages", "worker", w.name, "silent_for", now.Sub(last).String())
			sess.close(nil, false)
			s.sessionLostLocked(sess, "no messages for 3 status intervals")
		}
	}
	for j := range s.orphans {
		if now.After(j.orphanUntil) {
			s.abandonLocked(j, "reconnect grace expired")
		}
	}
	if len(s.queue) > 0 {
		s.wake() // cooldowns may have expired
	}
	s.mu.Unlock()

	s.retainMu.Lock()
	due := !s.retaining && now.Sub(s.lastRetention) >= retentionEvery
	if due {
		s.retaining = true
	}
	s.retainMu.Unlock()
	if due {
		go func() {
			s.retain()
			s.retainMu.Lock()
			s.retaining = false
			s.retainMu.Unlock()
		}()
	}
}

// ---- recovery ----

func (s *Server) loadJobs() error {
	ents, err := os.ReadDir(s.jobsDir())
	if err != nil {
		return err
	}
	var loaded []*job
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(s.jobsDir(), e.Name())
		raw, err := os.ReadFile(filepath.Join(dir, "job.json"))
		if err != nil {
			s.log.Warn("skipping job dir without job.json", "dir", dir, "err", err)
			continue
		}
		var rec jobRecord
		info := &pb.JobInfo{}
		if err := json.Unmarshal(raw, &rec); err != nil {
			s.log.Warn("skipping corrupt job record", "dir", dir, "err", err)
			continue
		}
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(rec.Info, info); err != nil || info.Spec == nil {
			s.log.Warn("skipping corrupt job info", "dir", dir, "err", err)
			continue
		}
		lg, err := openEventLog(dir)
		if err != nil {
			return fmt.Errorf("server: open event log for %s: %w", e.Name(), err)
		}
		j := &job{id: info.JobId, spec: info.Spec, status: info.Status, workerID: rec.WorkerID, workerName: info.WorkerName,
			attempt: rec.Attempt, offered: rec.Offered, lost: rec.Lost, maxAttempts: rec.MaxAttempts,
			exitCode: info.ExitCode, reason: info.Reason, errMsg: info.Error, outputs: info.Outputs,
			cancelReq: rec.CancelReq, slots: info.Slots, ckpts: info.Checkpoints, log: lg, notify: make(chan struct{}), dir: dir}
		if j.status == pb.JobStatus_PAUSING || j.status == pb.JobStatus_PAUSED {
			// Pause is not a lifecycle status (pause.go): the job is RUNNING and a pause is wanted.
			j.pause = pauseState{wanted: true, workerPhase: pb.JobPhase_PHASE_PAUSING}
			if j.status == pb.JobStatus_PAUSED {
				j.pause.workerPhase = pb.JobPhase_PHASE_PAUSED
			}
			j.status = pb.JobStatus_RUNNING
		}
		if info.Created != nil {
			j.created = info.Created.AsTime()
		}
		if info.Started != nil {
			j.started = info.Started.AsTime()
		}
		if info.Finished != nil {
			j.finished = info.Finished.AsTime()
		}
		if j.maxAttempts <= 0 {
			j.maxAttempts = s.cfg.MaxAttempts
		}
		if j.attempt == 0 {
			j.attempt = 1
		}
		loaded = append(loaded, j)
	}
	sort.Slice(loaded, func(a, b int) bool { return jobLess(loaded[a], loaded[b]) })
	for _, j := range loaded {
		s.jobs[j.id] = j
		s.order = append(s.order, j)
		switch j.status {
		case pb.JobStatus_QUEUED:
			s.insertQueue(j)
		case pb.JobStatus_OFFERED, pb.JobStatus_STAGING:
			if j.cancelReq {
				j.reason, j.errMsg = "canceled", "canceled by request"
				s.setStatusLocked(j, pb.JobStatus_CANCELED, "server restarted; canceled by request", nil)
				continue
			}
			j.workerID, j.workerName = "", ""
			j.started = time.Time{}
			j.slots = nil
			j.attempt++
			s.setStatusLocked(j, pb.JobStatus_QUEUED, "server restarted before the job started", nil)
		case pb.JobStatus_RUNNING, pb.JobStatus_UPLOADING:
			w := s.workers[j.workerID]
			if w == nil {
				w = &worker{id: j.workerID, name: j.workerName, running: map[string]*job{}}
				s.workers[w.id] = w
			}
			w.running[j.id] = j
			s.orphanLocked(j, "server restarted; waiting for worker "+j.workerName+" to reattach")
		}
	}
	return nil
}

// ---- blob usage tracking (for the 7-day unreferenced-blob GC) ----

type trackStore struct {
	blobs.Store
	s *Server
}

func (t *trackStore) touch(d string) {
	t.s.bmu.Lock()
	t.s.blobUse[d] = t.s.now()
	t.s.blobDirty = true
	t.s.bmu.Unlock()
}

func (t *trackStore) Has(d string) bool {
	ok := t.Store.Has(d)
	if ok {
		t.touch(d)
	}
	return ok
}

func (t *trackStore) Open(d string) (io.ReadSeekCloser, error) {
	r, err := t.Store.Open(d)
	if err == nil {
		t.touch(d)
	}
	return r, err
}

func (t *trackStore) Put(r io.Reader) (string, int64, error) {
	d, n, err := t.Store.Put(r)
	if err == nil {
		t.touch(d)
	}
	return d, n, err
}

func (t *trackStore) PutFile(p string) (string, int64, error) {
	d, n, err := t.Store.PutFile(p)
	if err == nil {
		t.touch(d)
	}
	return d, n, err
}

func (t *trackStore) NewWriter(d string, size int64) (blobs.Writer, error) {
	w, err := t.Store.NewWriter(d, size)
	if err == nil {
		t.touch(d)
	}
	return w, err
}

func (s *Server) blobUsePath() string { return filepath.Join(s.cfg.DataDir, "state", "bloblast.json") }

func (s *Server) loadBlobUse() {
	now := s.now()
	if b, err := os.ReadFile(s.blobUsePath()); err == nil {
		m := map[string]int64{}
		if json.Unmarshal(b, &m) == nil {
			for d, ns := range m {
				s.blobUse[d] = time.Unix(0, ns)
			}
		}
	}
	// Best effort: pick up blobs on disk we have never heard of (first seen = now).
	filepath.WalkDir(filepath.Join(s.cfg.DataDir, "blobs"), func(p string, e os.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return nil
		}
		name := e.Name()
		d := name
		if !strings.HasPrefix(d, blobs.Prefix) {
			d = blobs.Prefix + name
		}
		if blobs.ValidDigest(d) {
			if _, ok := s.blobUse[d]; !ok {
				s.blobUse[d] = now
				s.blobDirty = true
			}
		}
		return nil
	})
}

func (s *Server) flushBlobUse() error {
	s.bmu.Lock()
	if !s.blobDirty {
		s.bmu.Unlock()
		return nil
	}
	m := make(map[string]int64, len(s.blobUse))
	for d, t := range s.blobUse {
		m[d] = t.UnixNano()
	}
	s.blobDirty = false
	s.bmu.Unlock()
	b, _ := json.Marshal(m)
	return atomicWrite(s.blobUsePath(), b)
}

// ---- retention ----

// retain deletes finished jobs older than KeepWeeks and then garbage-collects blobs that no
// retained job references and nobody touched for 7 days.
func (s *Server) retain() {
	now := s.now()
	s.retainMu.Lock()
	s.lastRetention = now
	s.retainMu.Unlock()

	s.mu.Lock()
	if s.cfg.KeepWeeks > 0 {
		cutoff := now.Add(-time.Duration(s.cfg.KeepWeeks) * 7 * 24 * time.Hour)
		kept := s.order[:0:0]
		for _, j := range s.order {
			if isTerminal(j.status) && !j.finished.IsZero() && j.finished.Before(cutoff) {
				j.log.closeWriters()
				if err := os.RemoveAll(j.dir); err != nil {
					s.log.Error("retention: remove job", "job", j.id, "err", err)
				}
				delete(s.jobs, j.id)
				s.log.Info("retention: deleted job", "job", j.id, "finished", j.finished)
				continue
			}
			kept = append(kept, j)
		}
		s.order = kept
	}
	ref := s.referencedLocked()
	s.mu.Unlock()

	var stale []string
	s.bmu.Lock()
	for d, t := range s.blobUse {
		if !ref[d] && now.Sub(t) > blobUnusedFor {
			stale = append(stale, d)
		}
	}
	s.bmu.Unlock()
	for _, d := range stale {
		// Re-check under the use lock so a concurrent touch wins.
		s.bmu.Lock()
		t, ok := s.blobUse[d]
		if !ok || now.Sub(t) <= blobUnusedFor {
			s.bmu.Unlock()
			continue
		}
		delete(s.blobUse, d)
		s.blobDirty = true
		s.bmu.Unlock()
		if err := s.store.Remove(d); err != nil && !errors.Is(err, blobs.ErrNotFound) {
			s.log.Error("blob gc", "digest", d, "err", err)
			continue
		}
		s.log.Info("blob gc: removed", "digest", d)
	}
	s.flushBlobUse()
}
