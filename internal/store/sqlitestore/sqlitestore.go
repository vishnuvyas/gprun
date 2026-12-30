// Package sqlitestore implements store.Store on a SQLite database (pure Go, modernc.org/sqlite, so
// CGO_ENABLED=0 static builds keep working).
//
// Concurrency: one writer goroutine owns the single write connection. Callers hand it operations
// over a channel; it drains whatever is queued into ONE transaction (group commit), so a burst of
// guest log events costs one fsync, while a PutJob (job state change, Submit) waits for its own
// commit. Reads (job loading, event replay for Watch, listing) use a separate pool of read
// connections: in WAL mode they never block on, or block, the writer, and the scheduler does not
// read the database at all (it works on the in-memory queue rebuilt from LoadJobs).
//
// Durability: WAL journal with synchronous=FULL. A committed transaction is fsynced to the WAL, so
// it survives a crash of the process (kill -9) and of the machine. With NORMAL (an option) a power
// failure could lose the newest commits but never corrupts the database; FULL is the default because
// group commit makes its cost small and "Submit returned" must mean "it will be there after a
// crash". See DIST.md section 12.
package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"
	sqlite "modernc.org/sqlite"

	"gpurun/internal/pb"
	"gpurun/internal/store"
)

// Errors worth telling the operator about.
var (
	// ErrLocked: the database (or its lock file) is in use by another process.
	ErrLocked = errors.New("sqlitestore: database is locked")
	// ErrCorrupt: the file is not a SQLite database or is damaged.
	ErrCorrupt = errors.New("sqlitestore: database is corrupt")
)

// Options configure Open. The zero value is the production configuration.
type Options struct {
	// Synchronous is the SQLite synchronous level: "FULL" (default) or "NORMAL" (see package doc).
	Synchronous string
	// BusyTimeout is how long a statement waits for a lock held by another connection or process
	// (default 5 s).
	BusyTimeout time.Duration
	// NoLock skips the exclusive lock file (read-only inspection tools).
	NoLock bool
	// Logger receives background errors (default: discard).
	Logger *slog.Logger
	// Migrations overrides the embedded schema steps (tests).
	Migrations []Migration
}

const (
	maxBatch   = 512  // operations per group-commit transaction
	readPage   = 512  // events fetched per read query
	opQueueLen = 4096 // backlog of operations before AppendEvent blocks (back-pressure)
	queuedStat = 1    // pb.JobStatus_QUEUED, as used in the partial index (checked in tests)
)

// Store is a store.Store on one SQLite file.
type Store struct {
	path string
	log  *slog.Logger
	lock *os.File

	wdb *sql.DB // single write connection, used by the writer goroutine only
	rdb *sql.DB // read pool

	ops        chan *wop
	writerDone chan struct{}
	closeMu    sync.RWMutex // held for read while sending on ops; Close takes it to close the channel
	closed     bool

	emu  sync.Mutex // orders seq allocation with enqueueing of the event
	seqs map[string]uint64

	errMu    sync.Mutex
	asyncErr error // first failure of an asynchronous write since the last Sync
}

var _ store.Store = (*Store)(nil)

// Open opens (creating and migrating if needed) the database at path.
func Open(path string, opts Options) (*Store, error) {
	if opts.Synchronous == "" {
		opts.Synchronous = "FULL"
	}
	if opts.BusyTimeout <= 0 {
		opts.BusyTimeout = 5 * time.Second
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	ms := opts.Migrations
	if ms == nil {
		ms = Migrations()
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return nil, err
	}
	s := &Store{path: abs, log: opts.Logger, seqs: map[string]uint64{}, ops: make(chan *wop, opQueueLen), writerDone: make(chan struct{})}
	if !opts.NoLock {
		if s.lock, err = lockFile(abs + ".lock"); err != nil {
			return nil, err
		}
	}
	fail := func(err error) (*Store, error) {
		s.closeDBs()
		return nil, s.wrapErr(err)
	}
	s.wdb, err = sql.Open("sqlite", dsn(abs, opts, false))
	if err != nil {
		return fail(err)
	}
	s.wdb.SetMaxOpenConns(1)
	s.wdb.SetMaxIdleConns(1)
	s.wdb.SetConnMaxLifetime(0)
	ctx := context.Background()
	if err := s.wdb.PingContext(ctx); err != nil {
		return fail(err)
	}
	if _, _, err := migrate(ctx, s.wdb, ms); err != nil {
		return fail(err)
	}
	s.rdb, err = sql.Open("sqlite", dsn(abs, opts, true))
	if err != nil {
		return fail(err)
	}
	s.rdb.SetMaxOpenConns(8)
	s.rdb.SetMaxIdleConns(4)
	if err := s.rdb.PingContext(ctx); err != nil {
		return fail(err)
	}
	go s.writer()
	return s, nil
}

func dsn(abs string, o Options, readOnly bool) string {
	q := url.Values{}
	// auto_vacuum only takes effect on a database that has no tables yet and must be set before
	// journal_mode=WAL writes the header: INCREMENTAL lets retention hand freed pages back to the
	// file system (see PruneFinished). It is ignored for existing databases.
	q.Add("_pragma", "auto_vacuum(2)")
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", o.BusyTimeout.Milliseconds()))
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous("+o.Synchronous+")")
	q.Add("_pragma", "foreign_keys(1)")
	if readOnly {
		q.Add("_pragma", "query_only(1)")
	} else {
		q.Set("_txlock", "immediate")
	}
	u := url.URL{Scheme: "file", Path: abs, RawQuery: q.Encode()}
	return u.String()
}

// wrapErr turns driver errors into ones an operator can act on.
func (s *Store) wrapErr(err error) error {
	if err == nil {
		return nil
	}
	var se *sqlite.Error
	if errors.As(err, &se) {
		switch se.Code() & 0xff {
		case 5, 6: // SQLITE_BUSY, SQLITE_LOCKED
			return fmt.Errorf("%w: %s is busy (another process holds a write lock for more than the busy timeout): %v", ErrLocked, s.path, err)
		case 11, 26: // SQLITE_CORRUPT, SQLITE_NOTADB
			return fmt.Errorf("%w: %s is damaged or not a SQLite database (%v); run `gpurun db-check --db %s`, or restore a backup (gpurun serve never overwrites it)", ErrCorrupt, s.path, err, s.path)
		}
	}
	return err
}

func (s *Store) closeDBs() {
	if s.rdb != nil {
		s.rdb.Close()
	}
	if s.wdb != nil {
		s.wdb.Close()
	}
	if s.lock != nil {
		s.lock.Close()
	}
}

// ---- writer ----

// wop is one unit of work for the writer. run executes inside the group transaction (under a
// savepoint, so a failing op does not poison the others); raw ops run outside any transaction on
// the write connection (VACUUM-class pragmas). done is nil for fire-and-forget operations.
type wop struct {
	run  func(tx *wtx) error
	raw  func(db *sql.DB) error
	done chan error
	err  error
}

// wtx is the group transaction with cached statements.
type wtx struct {
	*sql.Tx
	ctx   context.Context
	event *sql.Stmt
}

func (w *wtx) insertEvent(jobID string, seq uint64, attempt uint32, js []byte) error {
	if w.event == nil {
		st, err := w.PrepareContext(w.ctx, "INSERT INTO events (job_id, seq, attempt, json) VALUES (?, ?, ?, ?)")
		if err != nil {
			return err
		}
		w.event = st
	}
	_, err := w.event.ExecContext(w.ctx, jobID, seq, attempt, js)
	return err
}

func (s *Store) send(op *wop) error {
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()
	if s.closed {
		return store.ErrClosed
	}
	s.ops <- op
	return nil
}

// do runs run in the writer and waits for its commit.
func (s *Store) do(run func(tx *wtx) error) error {
	op := &wop{run: run, done: make(chan error, 1)}
	if err := s.send(op); err != nil {
		return err
	}
	return s.wrapErr(<-op.done)
}

func (s *Store) doRaw(raw func(db *sql.DB) error) error {
	op := &wop{raw: raw, done: make(chan error, 1)}
	if err := s.send(op); err != nil {
		return err
	}
	return s.wrapErr(<-op.done)
}

func (s *Store) writer() {
	defer close(s.writerDone)
	for first := range s.ops {
		batch := []*wop{first}
	drain:
		for len(batch) < maxBatch {
			select {
			case op, ok := <-s.ops:
				if !ok {
					break drain
				}
				batch = append(batch, op)
			default:
				break drain
			}
		}
		s.commitBatch(batch)
	}
}

// commitBatch runs consecutive transactional ops as one transaction and raw ops between them.
func (s *Store) commitBatch(batch []*wop) {
	for len(batch) > 0 {
		if batch[0].raw != nil {
			op := batch[0]
			batch = batch[1:]
			op.err = op.raw(s.wdb)
			s.finish(op)
			continue
		}
		n := 0
		for n < len(batch) && batch[n].raw == nil {
			n++
		}
		s.commitGroup(batch[:n])
		batch = batch[n:]
	}
}

func (s *Store) commitGroup(ops []*wop) {
	ctx := context.Background()
	onlyBarriers := true
	for _, op := range ops {
		if op.run != nil {
			onlyBarriers = false
		}
	}
	if onlyBarriers { // a Sync/read barrier needs no transaction
		for _, op := range ops {
			s.finish(op)
		}
		return
	}
	tx, err := s.wdb.BeginTx(ctx, nil)
	if err != nil {
		for _, op := range ops {
			op.err = err
			s.finish(op)
		}
		return
	}
	w := &wtx{Tx: tx, ctx: ctx}
	for _, op := range ops {
		if op.run == nil { // barrier
			continue
		}
		if _, err := tx.ExecContext(ctx, "SAVEPOINT op"); err != nil {
			op.err = err
			continue
		}
		if err := op.run(w); err != nil {
			op.err = err
			tx.ExecContext(ctx, "ROLLBACK TO op")
		}
		tx.ExecContext(ctx, "RELEASE op")
	}
	if w.event != nil {
		w.event.Close()
	}
	if err := tx.Commit(); err != nil {
		tx.Rollback()
		for _, op := range ops {
			if op.err == nil {
				op.err = err
			}
		}
	}
	for _, op := range ops {
		s.finish(op)
	}
}

func (s *Store) finish(op *wop) {
	if op.done != nil {
		op.done <- op.err
		return
	}
	if op.err != nil {
		s.log.Error("sqlite: asynchronous write failed", "err", op.err)
		s.errMu.Lock()
		if s.asyncErr == nil {
			s.asyncErr = s.wrapErr(op.err)
		}
		s.errMu.Unlock()
	}
}

// Sync implements store.Store: a barrier through the writer, then any earlier asynchronous failure.
func (s *Store) Sync() error {
	if err := s.do(nil); err != nil {
		return err
	}
	s.errMu.Lock()
	defer s.errMu.Unlock()
	err := s.asyncErr
	s.asyncErr = nil
	return err
}

func (s *Store) Close() error {
	s.closeMu.Lock()
	if s.closed {
		s.closeMu.Unlock()
		return nil
	}
	s.closed = true
	close(s.ops)
	s.closeMu.Unlock()
	<-s.writerDone
	// Checkpoint so the main file is self-contained after a clean shutdown (best effort).
	s.wdb.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	s.closeDBs()
	return nil
}

// ---- jobs ----

const (
	kindInput  = 0
	kindOutput = 1
)

func nanos(t time.Time) int64 { return t.UnixNano() }

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *Store) PutJob(rec *store.JobRecord) error {
	if rec == nil || rec.Info == nil || rec.Spec == nil || rec.ID() == "" {
		return errors.New("sqlitestore: PutJob needs Info (with job id) and Spec")
	}
	// Serialize outside the writer. Info is stored without its spec.
	spec := rec.Info.Spec
	rec.Info.Spec = nil
	info, err := proto.Marshal(rec.Info)
	rec.Info.Spec = spec
	if err != nil {
		return err
	}
	specB, err := proto.Marshal(rec.Spec)
	if err != nil {
		return err
	}
	return s.do(func(tx *wtx) error { return putJobTx(tx, rec, specB, info) })
}

func putJobTx(tx *wtx, rec *store.JobRecord, specB, info []byte) error {
	id := rec.ID()
	var exists int
	err := tx.QueryRowContext(tx.ctx, "SELECT 1 FROM jobs WHERE id = ?", id).Scan(&exists)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var fin any
	if rec.Info.Finished != nil {
		fin = nanos(rec.Info.Finished.AsTime())
	}
	var created int64
	if rec.Info.Created != nil {
		created = nanos(rec.Info.Created.AsTime())
	}
	_, err = tx.ExecContext(tx.ctx, `INSERT INTO jobs (id, status, priority, submitted_at, finished_at, worker_id, worker_name,
		attempt, offered, lost, max_attempts, cancel_req, name, spec, info)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET status = excluded.status, priority = excluded.priority,
		  finished_at = excluded.finished_at, worker_id = excluded.worker_id, worker_name = excluded.worker_name,
		  attempt = excluded.attempt, offered = excluded.offered, lost = excluded.lost,
		  max_attempts = excluded.max_attempts, cancel_req = excluded.cancel_req, info = excluded.info`,
		id, int(rec.Info.Status), rec.Info.Priority, created, fin, rec.WorkerID, rec.Info.WorkerName,
		rec.Attempt, b2i(rec.Offered), rec.Lost, rec.MaxAttempts, b2i(rec.CancelReq), rec.Spec.GetName(), specB, info)
	if err != nil {
		return err
	}
	if exists == 0 {
		if err := insertBlobRefs(tx, id, kindInput, specDigests(rec.Spec)); err != nil {
			return err
		}
	}
	if outs := outputDigests(rec.Info); len(outs) > 0 {
		if _, err := tx.ExecContext(tx.ctx, "DELETE FROM job_blobs WHERE job_id = ? AND kind = ?", id, kindOutput); err != nil {
			return err
		}
		return insertBlobRefs(tx, id, kindOutput, outs)
	}
	return nil
}

func insertBlobRefs(tx *wtx, id string, kind int, digests []string) error {
	for _, d := range digests {
		if _, err := tx.ExecContext(tx.ctx, "INSERT OR IGNORE INTO job_blobs (job_id, digest, kind) VALUES (?, ?, ?)", id, d, kind); err != nil {
			return err
		}
	}
	return nil
}

func specDigests(spec *pb.JobSpec) []string {
	var out []string
	if d := spec.GetPackage().GetDigest(); d != "" {
		out = append(out, d)
	}
	for _, in := range spec.GetInputs() {
		if d := in.GetBlob().GetDigest(); d != "" {
			out = append(out, d)
		}
	}
	return out
}

func outputDigests(info *pb.JobInfo) []string {
	var out []string
	for _, o := range info.GetOutputs() {
		if d := o.GetBlob().GetDigest(); d != "" {
			out = append(out, d)
		}
	}
	return out
}

const jobCols = "id, spec, info, worker_id, attempt, offered, lost, max_attempts, cancel_req"

type scanner interface{ Scan(dest ...any) error }

func scanJob(r scanner) (*store.JobRecord, error) {
	var id, workerID string
	var specB, infoB []byte
	var attempt, lost, maxAttempts int
	var offered, cancelReq int
	if err := r.Scan(&id, &specB, &infoB, &workerID, &attempt, &offered, &lost, &maxAttempts, &cancelReq); err != nil {
		return nil, err
	}
	rec := &store.JobRecord{Info: &pb.JobInfo{}, Spec: &pb.JobSpec{}, WorkerID: workerID, Attempt: uint32(attempt),
		Offered: offered != 0, Lost: lost, MaxAttempts: maxAttempts, CancelReq: cancelReq != 0}
	if err := proto.Unmarshal(infoB, rec.Info); err != nil {
		return nil, fmt.Errorf("job %s: corrupt info: %w", id, err)
	}
	if err := proto.Unmarshal(specB, rec.Spec); err != nil {
		return nil, fmt.Errorf("job %s: corrupt spec: %w", id, err)
	}
	if rec.Info.JobId == "" {
		rec.Info.JobId = id
	}
	return rec, nil
}

func (s *Store) GetJob(id string) (*store.JobRecord, error) {
	if err := s.Sync0(); err != nil {
		return nil, err
	}
	rec, err := scanJob(s.rdb.QueryRow("SELECT "+jobCols+" FROM jobs WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, s.wrapErr(err)
	}
	rec.Events, err = s.EventCount(id)
	return rec, err
}

// Sync0 waits for queued writes without reporting asynchronous errors (reads use it so they see
// every event accepted before the call).
func (s *Store) Sync0() error { return s.do(nil) }

func (s *Store) LoadJobs() ([]*store.JobRecord, error) {
	if err := s.Sync0(); err != nil {
		return nil, err
	}
	counts := map[string]uint64{}
	rows, err := s.rdb.Query("SELECT job_id, MAX(seq) FROM events GROUP BY job_id")
	if err != nil {
		return nil, s.wrapErr(err)
	}
	for rows.Next() {
		var id string
		var n uint64
		if err := rows.Scan(&id, &n); err != nil {
			rows.Close()
			return nil, err
		}
		counts[id] = n
	}
	if err := rows.Err(); err != nil {
		return nil, s.wrapErr(err)
	}
	rows.Close()
	recs, err := s.queryJobs("SELECT " + jobCols + " FROM jobs ORDER BY submitted_at, id")
	if err != nil {
		return nil, err
	}
	for _, r := range recs {
		r.Events = counts[r.ID()]
	}
	return recs, nil
}

func (s *Store) queryJobs(q string, args ...any) ([]*store.JobRecord, error) {
	rows, err := s.rdb.Query(q, args...)
	if err != nil {
		return nil, s.wrapErr(err)
	}
	defer rows.Close()
	var out []*store.JobRecord
	for rows.Next() {
		rec, err := scanJob(rows)
		if err != nil {
			return nil, s.wrapErr(err)
		}
		out = append(out, rec)
	}
	return out, s.wrapErr(rows.Err())
}

func (s *Store) ListJobs(f store.ListFilter) ([]*store.JobRecord, error) {
	if err := s.Sync0(); err != nil {
		return nil, err
	}
	var where []string
	var args []any
	order := "ORDER BY submitted_at DESC, id DESC"
	if f.Queue {
		where = append(where, fmt.Sprintf("status = %d", queuedStat))
		order = "ORDER BY priority DESC, submitted_at, id"
	} else if len(f.Statuses) > 0 {
		ph := make([]string, len(f.Statuses))
		for i, st := range f.Statuses {
			ph[i] = "?"
			args = append(args, int(st))
		}
		where = append(where, "status IN ("+strings.Join(ph, ",")+")")
	}
	if f.NamePrefix != "" {
		where = append(where, "substr(name, 1, ?) = ?")
		args = append(args, utf8.RuneCountInString(f.NamePrefix), f.NamePrefix)
	}
	q := "SELECT " + jobCols + " FROM jobs"
	if f.Queue {
		q += " INDEXED BY jobs_queue" // the partial index is the queue; the planner does not always pick it
	}
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " " + order
	limit := -1
	if f.Limit > 0 {
		limit = f.Limit
	}
	q += " LIMIT ? OFFSET ?"
	args = append(args, limit, max(0, f.Offset))
	recs, err := s.queryJobs(q, args...)
	if err != nil {
		return nil, err
	}
	for _, r := range recs {
		if r.Events, err = s.EventCount(r.ID()); err != nil {
			return nil, err
		}
	}
	return recs, nil
}

func (s *Store) ImportJob(rec *store.JobRecord, events []store.Event) (bool, error) {
	spec := rec.Info.Spec
	rec.Info.Spec = nil
	info, err := proto.Marshal(rec.Info)
	rec.Info.Spec = spec
	if err != nil {
		return false, err
	}
	specB, err := proto.Marshal(rec.Spec)
	if err != nil {
		return false, err
	}
	id := rec.ID()
	imported := false
	err = s.do(func(tx *wtx) error {
		imported = false
		var exists int
		if err := tx.QueryRowContext(tx.ctx, "SELECT 1 FROM jobs WHERE id = ?", id).Scan(&exists); err == nil {
			return nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := putJobTx(tx, rec, specB, info); err != nil {
			return err
		}
		if _, err := tx.ExecContext(tx.ctx, "DELETE FROM events WHERE job_id = ?", id); err != nil {
			return err
		}
		for i, ev := range events {
			if err := tx.insertEvent(id, uint64(i+1), ev.Attempt, ev.JSON); err != nil {
				return err
			}
		}
		imported = true
		return nil
	})
	if err == nil && imported {
		s.emu.Lock()
		s.seqs[id] = uint64(len(events))
		s.emu.Unlock()
	}
	return imported && err == nil, err
}

// ---- events ----

func (s *Store) AppendEvent(jobID string, attempt uint32, js []byte) (uint64, error) {
	s.emu.Lock()
	defer s.emu.Unlock()
	n, ok := s.seqs[jobID]
	if !ok {
		if err := s.rdb.QueryRow("SELECT COALESCE(MAX(seq), 0) FROM events WHERE job_id = ?", jobID).Scan(&n); err != nil {
			return 0, s.wrapErr(err)
		}
	}
	seq := n + 1
	js = append([]byte(nil), js...) // the caller may reuse its buffer
	op := &wop{run: func(tx *wtx) error { return tx.insertEvent(jobID, seq, attempt, js) }}
	if err := s.send(op); err != nil {
		return 0, err
	}
	s.seqs[jobID] = seq
	return seq, nil
}

func (s *Store) EventCount(jobID string) (uint64, error) {
	s.emu.Lock()
	n, ok := s.seqs[jobID]
	s.emu.Unlock()
	if ok {
		return n, nil
	}
	if err := s.rdb.QueryRow("SELECT COALESCE(MAX(seq), 0) FROM events WHERE job_id = ?", jobID).Scan(&n); err != nil {
		return 0, s.wrapErr(err)
	}
	return n, nil
}

func (s *Store) ReadEvents(jobID string, after uint64, fn func(store.Event) error) (uint64, error) {
	if err := s.Sync0(); err != nil {
		return after, err
	}
	last := after
	delivered := false
	for {
		rows, err := s.rdb.Query("SELECT seq, attempt, json FROM events WHERE job_id = ? AND seq > ? ORDER BY seq LIMIT ?", jobID, last, readPage)
		if err != nil {
			return last, s.wrapErr(err)
		}
		var page []store.Event
		for rows.Next() {
			var ev store.Event
			if err := rows.Scan(&ev.Seq, &ev.Attempt, &ev.JSON); err != nil {
				rows.Close()
				return last, s.wrapErr(err)
			}
			page = append(page, ev)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return last, s.wrapErr(err)
		}
		if len(page) == 0 {
			if !delivered && after == 0 {
				var one int
				err := s.rdb.QueryRow("SELECT 1 FROM jobs WHERE id = ? UNION ALL SELECT 1 FROM events WHERE job_id = ? LIMIT 1", jobID, jobID).Scan(&one)
				if errors.Is(err, sql.ErrNoRows) {
					return last, store.ErrNotFound
				}
			}
			return last, nil
		}
		// The read connection is released before fn runs, so a slow Watch client never pins a
		// WAL snapshot or a pooled connection.
		for _, ev := range page {
			if err := fn(ev); err != nil {
				return last, err
			}
			last = ev.Seq
			delivered = true
		}
		if len(page) < readPage {
			return last, nil
		}
	}
}

// ---- retention ----

func (s *Store) DeleteJobs(ids []string) error {
	const chunk = 100
	for len(ids) > 0 {
		n := min(chunk, len(ids))
		part := ids[:n]
		ids = ids[n:]
		s.emu.Lock()
		for _, id := range part {
			delete(s.seqs, id)
		}
		s.emu.Unlock()
		if err := s.do(func(tx *wtx) error { return deleteJobsTx(tx, part) }); err != nil {
			return err
		}
	}
	return nil
}

func deleteJobsTx(tx *wtx, ids []string) error {
	for _, id := range ids {
		if _, err := tx.ExecContext(tx.ctx, "DELETE FROM events WHERE job_id = ?", id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(tx.ctx, "DELETE FROM jobs WHERE id = ?", id); err != nil { // job_blobs cascade
			return err
		}
	}
	return nil
}

func (s *Store) PruneFinished(cutoff time.Time, batch int) ([]string, error) {
	if batch <= 0 {
		batch = 100
	}
	var all []string
	for {
		rows, err := s.rdb.Query(`SELECT id FROM jobs WHERE finished_at IS NOT NULL AND finished_at < ? AND status IN (6, 7, 8)
			ORDER BY finished_at LIMIT ?`, nanos(cutoff), batch)
		if err != nil {
			return all, s.wrapErr(err)
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return all, err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if len(ids) == 0 {
			break
		}
		if err := s.DeleteJobs(ids); err != nil {
			return all, err
		}
		all = append(all, ids...)
	}
	if len(all) > 0 {
		// Hand freed pages back to the file system, a bounded amount at a time (auto_vacuum is
		// INCREMENTAL for databases created by this version; for older ones this is a no-op).
		s.doRaw(func(db *sql.DB) error {
			_, err := db.Exec("PRAGMA incremental_vacuum(20000)")
			return err
		})
	}
	return all, nil
}

func (s *Store) ReferencedDigests() ([]string, error) {
	if err := s.Sync0(); err != nil {
		return nil, err
	}
	rows, err := s.rdb.Query("SELECT DISTINCT digest FROM job_blobs ORDER BY digest")
	if err != nil {
		return nil, s.wrapErr(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, s.wrapErr(rows.Err())
}

// ---- blob use ----

func (s *Store) LoadBlobUse() (map[string]time.Time, error) {
	rows, err := s.rdb.Query("SELECT digest, last_used FROM blob_use")
	if err != nil {
		return nil, s.wrapErr(err)
	}
	defer rows.Close()
	m := map[string]time.Time{}
	for rows.Next() {
		var d string
		var ns int64
		if err := rows.Scan(&d, &ns); err != nil {
			return nil, err
		}
		m[d] = time.Unix(0, ns)
	}
	return m, s.wrapErr(rows.Err())
}

func (s *Store) TouchBlobs(m map[string]time.Time) error {
	if len(m) == 0 {
		return nil
	}
	return s.do(func(tx *wtx) error {
		st, err := tx.PrepareContext(tx.ctx, "INSERT INTO blob_use (digest, last_used) VALUES (?, ?) ON CONFLICT (digest) DO UPDATE SET last_used = excluded.last_used")
		if err != nil {
			return err
		}
		defer st.Close()
		for d, t := range m {
			if _, err := st.ExecContext(tx.ctx, d, nanos(t)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) ForgetBlobs(digests []string) error {
	if len(digests) == 0 {
		return nil
	}
	return s.do(func(tx *wtx) error {
		for _, d := range digests {
			if _, err := tx.ExecContext(tx.ctx, "DELETE FROM blob_use WHERE digest = ?", d); err != nil {
				return err
			}
		}
		return nil
	})
}

// ---- stats and maintenance ----

func (s *Store) Stats() (store.Stats, error) {
	if err := s.Sync0(); err != nil {
		return store.Stats{}, err
	}
	st := store.Stats{Backend: "sqlite", SchemaVersion: SchemaVersion(), JobsByStatus: map[pb.JobStatus]int{}}
	if err := s.rdb.QueryRow("PRAGMA user_version").Scan(&st.SchemaVersion); err != nil {
		return st, s.wrapErr(err)
	}
	rows, err := s.rdb.Query("SELECT status, COUNT(*) FROM jobs GROUP BY status")
	if err != nil {
		return st, s.wrapErr(err)
	}
	for rows.Next() {
		var status, n int
		if err := rows.Scan(&status, &n); err != nil {
			rows.Close()
			return st, err
		}
		st.JobsByStatus[pb.JobStatus(status)] = n
		st.Jobs += n
	}
	rows.Close()
	if err := s.rdb.QueryRow("SELECT COUNT(*) FROM events").Scan(&st.Events); err != nil {
		return st, s.wrapErr(err)
	}
	if err := s.rdb.QueryRow("SELECT COUNT(*) FROM blob_use").Scan(&st.BlobUse); err != nil {
		return st, s.wrapErr(err)
	}
	return st, nil
}

// Path is the database file.
func (s *Store) Path() string { return s.path }

// Backup writes a consistent copy of the live database to dest (VACUUM INTO: a compacted,
// standalone file; dest must not exist). It runs on its own connection, so the server keeps working.
func (s *Store) Backup(dest string) error {
	if err := s.Sync0(); err != nil {
		return err
	}
	return BackupFile(s.path, dest)
}

// BackupFile is Backup for a database file that is not open in this process (it never migrates or
// otherwise modifies the source).
func BackupFile(path, dest string) error {
	if _, err := os.Stat(dest); err == nil {
		return fmt.Errorf("backup target %s already exists", dest)
	}
	db, err := sql.Open("sqlite", dsnPlain(path))
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.Exec("VACUUM INTO ?", dest); err != nil {
		return (&Store{path: path}).wrapErr(err)
	}
	return nil
}

func dsnPlain(abs string) string {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	return (&url.URL{Scheme: "file", Path: abs, RawQuery: q.Encode()}).String()
}

// ---- per-worker history (the web dashboard, DIST.md section 17) ----

// extraScan appends destinations to a scanner so scanJob can read extra columns of the same row.
type extraScan struct {
	r     scanner
	extra []any
}

func (e extraScan) Scan(dest ...any) error { return e.r.Scan(append(dest, e.extra...)...) }

const workerPageBatch = 256

func statusPlaceholders(sts []pb.JobStatus, args *[]any) string {
	ph := make([]string, len(sts))
	for i, st := range sts {
		ph[i] = "?"
		*args = append(*args, int(st))
	}
	return "(" + strings.Join(ph, ",") + ")"
}

func (s *Store) QueryWorkerJobs(f store.WorkerJobsFilter) (store.WorkerJobsPage, error) {
	if f.WorkerID == "" {
		return store.WorkerJobsPage{}, errors.New("sqlitestore: QueryWorkerJobs needs a worker id")
	}
	if err := s.Sync0(); err != nil {
		return store.WorkerJobsPage{}, err
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	goFilter := f.Text != "" || f.GPU != nil
	base := "worker_id = ?"
	baseArgs := []any{f.WorkerID}
	if len(f.Statuses) > 0 {
		base += " AND status IN " + statusPlaceholders(f.Statuses, &baseArgs)
	}

	var page store.WorkerJobsPage
	cur := f.Before
	for len(page.Records) < limit {
		q := "SELECT " + jobCols + ", submitted_at FROM jobs WHERE " + base
		args := append([]any(nil), baseArgs...)
		if cur != nil {
			q += " AND (submitted_at < ? OR (submitted_at = ? AND id < ?))"
			args = append(args, nanos(cur.Created), nanos(cur.Created), cur.ID)
		}
		n := limit - len(page.Records)
		if goFilter {
			n = workerPageBatch
		}
		q += " ORDER BY submitted_at DESC, id DESC LIMIT ?"
		args = append(args, n)
		rows, err := s.rdb.Query(q, args...)
		if err != nil {
			return page, s.wrapErr(err)
		}
		got := 0
		for rows.Next() {
			var sub int64
			rec, err := scanJob(extraScan{r: rows, extra: []any{&sub}})
			if err != nil {
				rows.Close()
				return page, s.wrapErr(err)
			}
			got++
			cur = &store.JobCursor{Created: time.Unix(0, sub), ID: rec.ID()}
			if goFilter && !f.Match(rec.Spec, rec.ID()) {
				continue
			}
			page.Records = append(page.Records, rec)
			if len(page.Records) == limit {
				break
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return page, s.wrapErr(err)
		}
		if got < n {
			break
		}
	}

	// Total: an index-only count without Go-side filters; otherwise a bounded scan.
	if !goFilter {
		if err := s.rdb.QueryRow("SELECT COUNT(*) FROM jobs WHERE "+base, baseArgs...).Scan(&page.Total); err != nil {
			return page, s.wrapErr(err)
		}
		return page, nil
	}
	rows, err := s.rdb.Query("SELECT "+jobCols+" FROM jobs WHERE "+base+" ORDER BY submitted_at DESC, id DESC", baseArgs...)
	if err != nil {
		return page, s.wrapErr(err)
	}
	defer rows.Close()
	scanned := 0
	for rows.Next() {
		if scanned++; scanned > store.MaxTotalScan {
			page.Total = -1
			return page, nil
		}
		rec, err := scanJob(rows)
		if err != nil {
			return page, s.wrapErr(err)
		}
		if f.Match(rec.Spec, rec.ID()) {
			page.Total++
		}
	}
	return page, s.wrapErr(rows.Err())
}

func (s *Store) WorkerTotals() (map[string]store.WorkerTotals, error) {
	if err := s.Sync0(); err != nil {
		return nil, err
	}
	rows, err := s.rdb.Query("SELECT worker_id, status, COUNT(*) FROM jobs INDEXED BY jobs_worker_status WHERE worker_id <> '' AND status IN (?, ?, ?) GROUP BY worker_id, status",
		int(pb.JobStatus_SUCCEEDED), int(pb.JobStatus_FAILED), int(pb.JobStatus_CANCELED))
	if err != nil {
		return nil, s.wrapErr(err)
	}
	defer rows.Close()
	out := map[string]store.WorkerTotals{}
	for rows.Next() {
		var id string
		var st, n int
		if err := rows.Scan(&id, &st, &n); err != nil {
			return nil, err
		}
		t := out[id]
		switch pb.JobStatus(st) {
		case pb.JobStatus_SUCCEEDED:
			t.Succeeded = uint64(n)
		case pb.JobStatus_FAILED:
			t.Failed = uint64(n)
		case pb.JobStatus_CANCELED:
			t.Canceled = uint64(n)
		}
		out[id] = t
	}
	return out, s.wrapErr(rows.Err())
}

func (s *Store) BlobReferenced(digest string) (bool, error) {
	var one int
	err := s.rdb.QueryRow("SELECT 1 FROM job_blobs WHERE digest = ? LIMIT 1", digest).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, s.wrapErr(err)
}
