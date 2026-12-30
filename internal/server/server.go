package server

import (
	"context"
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

	"gpurun/internal/blobs"
	"gpurun/internal/pb"
	"gpurun/internal/rpcauth"
	"gpurun/internal/store"
)

const (
	maxMsgSize     = 16 << 20
	blobUnusedFor  = 7 * 24 * time.Hour
	retentionEvery = 24 * time.Hour
	retentionBatch = 500 // jobs deleted per store transaction
)

// Server is the gpurun coordination server.
type Server struct {
	cfg Config
	log *slog.Logger
	now func() time.Time

	db      store.Store // job records, event logs, blob use (internal/store)
	store   blobs.Store
	tstore  *trackStore
	blobSvc *blobs.Service
	eta     *etaState // run history and runtime estimates (eta.go)

	started time.Time // for the dashboard's uptime
	hub     *hub      // change batches for the web dashboard's live stream (hub.go)
	web     webState  // caches of the dashboard views (webview.go)

	mu        sync.Mutex
	jobs      map[string]*job
	order     []*job // by created time ascending
	queue     []*job // QUEUED jobs, FIFO
	workers   map[string]*worker
	orphans   map[*job]struct{}
	migrating map[*job]struct{} // jobs with an active migration (migrate.go): STOPPING, KILLING or HANDOFF
	sessions  map[*session]struct{}
	closing   bool
	closed    bool // Close finished: no more disk writes

	wakeCh    chan struct{}
	closingCh chan struct{}
	wg        sync.WaitGroup
	closeOnce sync.Once

	retainMu      sync.Mutex
	lastRetention time.Time
	retaining     bool

	bmu       sync.Mutex
	blobUse   map[string]time.Time
	blobDirty map[string]struct{} // digests whose last-use time is not yet in the store
}

// New opens (and recovers) the state under cfg.DataDir and starts the scheduler and maintenance loops.
func New(cfg Config) (*Server, error) {
	if cfg.DataDir == "" {
		return nil, errors.New("server: DataDir is required")
	}
	if !cfg.AllowNoAuth && (cfg.WorkerToken == "" || cfg.SubmitToken == "") {
		return nil, errors.New("server: WorkerToken and SubmitToken are required unless AllowNoAuth is set")
	}
	if cfg.ViewToken != "" && cfg.ViewToken == cfg.WorkerToken {
		return nil, errors.New("server: ViewToken must differ from WorkerToken (a worker token may not view the dashboard)")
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
	if cfg.Store == "" {
		cfg.Store = StoreSQLite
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
		jobs: map[string]*job{}, workers: map[string]*worker{}, orphans: map[*job]struct{}{}, migrating: map[*job]struct{}{},
		sessions: map[*session]struct{}{}, wakeCh: make(chan struct{}, 1), closingCh: make(chan struct{}),
		blobUse: map[string]time.Time{}, blobDirty: map[string]struct{}{},
		started: cfg.Now(), hub: newHub(),
	}
	s.web.init()
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return nil, err
	}
	db, err := openStore(cfg, s.log)
	if err != nil {
		return nil, err
	}
	s.db = db
	s.initEta()
	fail := func(err error) (*Server, error) {
		db.Close()
		return nil, err
	}
	bs, err := blobs.Open(filepath.Join(cfg.DataDir, "blobs"))
	if err != nil {
		return fail(fmt.Errorf("server: open blob store: %w", err))
	}
	s.store = bs
	s.tstore = &trackStore{Store: bs, s: s}
	s.blobSvc = &blobs.Service{Store: s.tstore}
	if err := s.loadBlobUse(); err != nil {
		return fail(err)
	}
	if err := s.loadJobs(); err != nil {
		return fail(err)
	}
	s.retain() // startup retention pass
	s.wg.Add(3)
	go s.schedLoop()
	go s.maintainLoop()
	go s.hubLoop()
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

// Tokens returns every configured token with its roles, the view token included (it grants nothing
// on the gRPC services: GRPCOptions leaves it out). Empty with AllowNoAuth.
func (s *Server) Tokens() rpcauth.Tokens {
	toks := rpcauth.Tokens{}
	if s.cfg.AllowNoAuth {
		return toks
	}
	toks[s.cfg.WorkerToken] |= rpcauth.RoleWorker
	toks[s.cfg.SubmitToken] |= rpcauth.RoleSubmit
	if s.cfg.ViewToken != "" {
		toks[s.cfg.ViewToken] |= rpcauth.RoleView
	}
	return toks
}

// NoAuth reports whether the server runs without tokens (Config.AllowNoAuth).
func (s *Server) NoAuth() bool { return s.cfg.AllowNoAuth }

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
	s.closed = true
	s.mu.Unlock()
	err := s.flushBlobUse()
	if cerr := s.db.Close(); err == nil {
		err = cerr
	}
	return err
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
	s.migrationTickLocked(now)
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
	recs, err := s.db.LoadJobs()
	if err != nil {
		return fmt.Errorf("server: load jobs: %w", err)
	}
	var loaded []*job
	for _, rec := range recs {
		info := rec.Info
		j := &job{id: info.JobId, spec: rec.Spec, status: info.Status, workerID: rec.WorkerID, workerName: info.WorkerName,
			attempt: rec.Attempt, offered: rec.Offered, lost: rec.Lost, maxAttempts: rec.MaxAttempts,
			exitCode: info.ExitCode, reason: info.Reason, errMsg: info.Error, outputs: info.Outputs,
			cancelReq: rec.CancelReq, slots: info.Slots, ckpts: info.Checkpoints, priority: info.Priority, events: rec.Events,
			mig: info.Migration, attempts: info.AttemptHistory, notify: make(chan struct{})}
		if j.mig != nil && j.mig.State == pb.MigrationState_MIGRATION_NONE {
			j.mig = nil
		}
		if e := info.Eta; e != nil {
			j.prior, j.live, j.actualActive = e.Prior, e.Live, e.ActualActiveS
		}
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
	t.s.blobDirty[d] = struct{}{}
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

func (s *Server) loadBlobUse() error {
	now := s.now()
	m, err := s.db.LoadBlobUse()
	if err != nil {
		return fmt.Errorf("server: load blob use: %w", err)
	}
	s.blobUse = m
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
				s.blobDirty[d] = struct{}{}
			}
		}
		return nil
	})
	return nil
}

// flushBlobUse writes the last-use times that changed since the previous flush.
func (s *Server) flushBlobUse() error {
	s.bmu.Lock()
	if len(s.blobDirty) == 0 {
		s.bmu.Unlock()
		return nil
	}
	m := make(map[string]time.Time, len(s.blobDirty))
	for d := range s.blobDirty {
		if t, ok := s.blobUse[d]; ok {
			m[d] = t
		}
	}
	s.blobDirty = map[string]struct{}{}
	s.bmu.Unlock()
	if err := s.db.TouchBlobs(m); err != nil {
		s.bmu.Lock()
		for d := range m {
			s.blobDirty[d] = struct{}{}
		}
		s.bmu.Unlock()
		return err
	}
	return nil
}

// ---- retention ----

// retain deletes finished jobs older than KeepWeeks and then garbage-collects blobs that no
// retained job references and nobody touched for 7 days.
func (s *Server) retain() {
	now := s.now()
	s.retainMu.Lock()
	s.lastRetention = now
	s.retainMu.Unlock()

	if s.cfg.KeepWeeks > 0 {
		cutoff := now.Add(-time.Duration(s.cfg.KeepWeeks) * 7 * 24 * time.Hour)
		// Finished jobs never change again, so the store can delete them without holding s.mu
		// (the scheduler keeps running); the in-memory table is trimmed afterwards.
		gone, err := s.db.PruneFinished(cutoff, retentionBatch)
		if err != nil {
			s.log.Error("retention: prune finished jobs", "err", err)
		}
		if len(gone) > 0 {
			drop := make(map[string]bool, len(gone))
			for _, id := range gone {
				drop[id] = true
			}
			s.mu.Lock()
			kept := s.order[:0:0]
			for _, j := range s.order {
				if drop[j.id] {
					delete(s.jobs, j.id)
					continue
				}
				kept = append(kept, j)
			}
			s.order = kept
			s.mu.Unlock()
			s.log.Info("retention: deleted jobs", "count", len(gone))
		}
	}
	refs, err := s.db.ReferencedDigests()
	if err != nil {
		s.log.Error("retention: list referenced blobs; skipping blob gc", "err", err)
		return
	}
	ref := make(map[string]bool, len(refs))
	for _, d := range refs {
		ref[d] = true
	}
	// Checkpoint blobs live in JobInfo.checkpoints, not in the stores' job_blobs index.
	s.mu.Lock()
	for d := range s.referencedLocked() {
		ref[d] = true
	}
	s.mu.Unlock()

	var stale []string
	s.bmu.Lock()
	for d, t := range s.blobUse {
		if !ref[d] && now.Sub(t) > blobUnusedFor {
			stale = append(stale, d)
		}
	}
	s.bmu.Unlock()
	var removed []string
	for _, d := range stale {
		// Re-check under the use lock so a concurrent touch wins.
		s.bmu.Lock()
		t, ok := s.blobUse[d]
		if !ok || now.Sub(t) <= blobUnusedFor {
			s.bmu.Unlock()
			continue
		}
		delete(s.blobUse, d)
		delete(s.blobDirty, d)
		s.bmu.Unlock()
		removed = append(removed, d)
		if err := s.store.Remove(d); err != nil && !errors.Is(err, blobs.ErrNotFound) {
			s.log.Error("blob gc", "digest", d, "err", err)
			continue
		}
		s.log.Info("blob gc: removed", "digest", d)
	}
	if len(removed) > 0 {
		if err := s.db.ForgetBlobs(removed); err != nil {
			s.log.Error("blob gc: forget", "err", err)
		}
	}
	s.flushBlobUse()
}
