// Package filestore is the original gpurun server persistence: one directory per job under
// <root>/jobs/<id> with job.json (atomic JSON snapshot) and events.dat + events.idx (see eventLog),
// plus <root>/state/bloblast.json. It is kept for one release behind `gpurun serve --store files`
// and is deprecated: the default backend is SQLite.
package filestore

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"gpurun/internal/pb"
	"gpurun/internal/store"
)

// Store implements store.Store on a directory tree.
type Store struct {
	root string // data dir; jobs live in root/jobs

	mu     sync.Mutex
	closed bool
	jobs   map[string]*entry // jobs with a job.json
	logs   map[string]*eventLog
	use    map[string]time.Time
}

// entry is the in-memory index row of a job (what listing and retention need).
type entry struct {
	id       string
	status   pb.JobStatus
	priority int32
	created  time.Time
	finished time.Time
	name     string
	digests  []string
	worker   string // worker id (web dashboard history)
	gpu      bool
	pkg      string // store.PackageName
	pkgDig   string
}

// jobRecord is the job.json layout (unchanged from the first versions; Info is protojson).
type jobRecord struct {
	Info        json.RawMessage `json:"info"`
	WorkerID    string          `json:"worker_id,omitempty"`
	Attempt     uint32          `json:"attempt"`
	Offered     bool            `json:"offered,omitempty"`
	Lost        int             `json:"lost,omitempty"`
	MaxAttempts int             `json:"max_attempts"`
	CancelReq   bool            `json:"cancel_requested,omitempty"`
}

var _ store.Store = (*Store)(nil)

// Open opens (creating if needed) the store rooted at the server data directory.
func Open(root string) (*Store, error) {
	s := &Store{root: root, jobs: map[string]*entry{}, logs: map[string]*eventLog{}, use: map[string]time.Time{}}
	if err := os.MkdirAll(s.jobsDir(), 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(root, "state"), 0o755); err != nil {
		return nil, err
	}
	if b, err := os.ReadFile(s.usePath()); err == nil {
		m := map[string]int64{}
		if json.Unmarshal(b, &m) == nil {
			for d, ns := range m {
				s.use[d] = time.Unix(0, ns)
			}
		}
	}
	ents, err := os.ReadDir(s.jobsDir())
	if err != nil {
		return nil, err
	}
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		rec, err := s.readRecord(e.Name())
		if err != nil {
			continue // skipped, like before (no job.json / corrupt)
		}
		s.jobs[rec.ID()] = indexOf(rec)
	}
	return s, nil
}

func (s *Store) jobsDir() string        { return filepath.Join(s.root, "jobs") }
func (s *Store) usePath() string        { return filepath.Join(s.root, "state", "bloblast.json") }
func (s *Store) dirOf(id string) string { return filepath.Join(s.jobsDir(), id) }

func indexOf(rec *store.JobRecord) *entry {
	e := &entry{id: rec.ID(), status: rec.Info.Status, priority: rec.Info.Priority, name: rec.Spec.GetName()}
	if rec.Info.Created != nil {
		e.created = rec.Info.Created.AsTime()
	}
	if rec.Info.Finished != nil {
		e.finished = rec.Info.Finished.AsTime()
	}
	e.digests = digestsOf(rec)
	e.worker, e.gpu, e.pkg, e.pkgDig = rec.WorkerID, store.NeedsGPU(rec.Spec), store.PackageName(rec.Spec), rec.Spec.GetPackage().GetDigest()
	return e
}

func digestsOf(rec *store.JobRecord) []string {
	seen := map[string]bool{}
	var out []string
	add := func(d string) {
		if d != "" && !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	add(rec.Spec.GetPackage().GetDigest())
	for _, in := range rec.Spec.GetInputs() {
		add(in.GetBlob().GetDigest())
	}
	for _, o := range rec.Info.GetOutputs() {
		add(o.GetBlob().GetDigest())
	}
	return out
}

// readRecord loads <jobs>/<id>/job.json.
func (s *Store) readRecord(id string) (*store.JobRecord, error) {
	raw, err := os.ReadFile(filepath.Join(s.dirOf(id), "job.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, store.ErrNotFound
		}
		return nil, err
	}
	var jr jobRecord
	if err := json.Unmarshal(raw, &jr); err != nil {
		return nil, fmt.Errorf("corrupt job record %s: %w", id, err)
	}
	info := &pb.JobInfo{}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(jr.Info, info); err != nil || info.Spec == nil {
		return nil, fmt.Errorf("corrupt job info %s: %v", id, err)
	}
	rec := &store.JobRecord{Info: info, Spec: info.Spec, WorkerID: jr.WorkerID, Attempt: jr.Attempt, Offered: jr.Offered,
		Lost: jr.Lost, MaxAttempts: jr.MaxAttempts, CancelReq: jr.CancelReq}
	info.Spec = nil
	return rec, nil
}

// log returns the job's event log, creating the directory when create is set.
func (s *Store) log(id string, create bool) (*eventLog, error) {
	if id == "" || strings.ContainsAny(id, "/\\") || id == "." || id == ".." {
		return nil, fmt.Errorf("filestore: bad job id %q", id)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, store.ErrClosed
	}
	if l := s.logs[id]; l != nil {
		return l, nil
	}
	if !create {
		if _, err := os.Stat(s.dirOf(id)); err != nil {
			if os.IsNotExist(err) {
				return nil, store.ErrNotFound
			}
			return nil, err
		}
	}
	l, err := openEventLog(s.dirOf(id))
	if err != nil {
		return nil, err
	}
	s.logs[id] = l
	return l, nil
}

func (s *Store) PutJob(rec *store.JobRecord) error {
	id := rec.ID()
	l, err := s.log(id, true)
	if err != nil {
		return err
	}
	l.sync()
	info := proto.Clone(rec.Info).(*pb.JobInfo)
	info.Spec = rec.Spec
	raw, err := protojson.Marshal(info)
	if err != nil {
		return err
	}
	b, err := json.Marshal(jobRecord{Info: raw, WorkerID: rec.WorkerID, Attempt: rec.Attempt, Offered: rec.Offered, Lost: rec.Lost,
		MaxAttempts: rec.MaxAttempts, CancelReq: rec.CancelReq})
	if err != nil {
		return err
	}
	if err := atomicWrite(filepath.Join(s.dirOf(id), "job.json"), b); err != nil {
		return err
	}
	s.mu.Lock()
	s.jobs[id] = indexOf(rec)
	s.mu.Unlock()
	if terminal(rec.Info.Status) {
		l.closeWriters()
	}
	return nil
}

func terminal(st pb.JobStatus) bool {
	return st == pb.JobStatus_SUCCEEDED || st == pb.JobStatus_FAILED || st == pb.JobStatus_CANCELED
}

func (s *Store) GetJob(id string) (*store.JobRecord, error) {
	rec, err := s.readRecord(id)
	if err != nil {
		return nil, err
	}
	if l, err := s.log(id, false); err == nil {
		rec.Events = l.count()
	}
	return rec, nil
}

func (s *Store) sortedEntries(f func(*entry) bool) []*entry {
	s.mu.Lock()
	var es []*entry
	for _, e := range s.jobs {
		if f == nil || f(e) {
			es = append(es, e)
		}
	}
	s.mu.Unlock()
	sort.Slice(es, func(a, b int) bool {
		if !es[a].created.Equal(es[b].created) {
			return es[a].created.Before(es[b].created)
		}
		return es[a].id < es[b].id
	})
	return es
}

func (s *Store) LoadJobs() ([]*store.JobRecord, error) {
	var out []*store.JobRecord
	for _, e := range s.sortedEntries(nil) {
		rec, err := s.GetJob(e.id)
		if err != nil {
			return nil, fmt.Errorf("filestore: job %s: %w", e.id, err)
		}
		out = append(out, rec)
	}
	return out, nil
}

func (s *Store) ListJobs(f store.ListFilter) ([]*store.JobRecord, error) {
	want := map[pb.JobStatus]bool{}
	for _, st := range f.Statuses {
		want[st] = true
	}
	es := s.sortedEntries(func(e *entry) bool {
		if !strings.HasPrefix(e.name, f.NamePrefix) {
			return false
		}
		if f.Queue {
			return e.status == pb.JobStatus_QUEUED
		}
		return len(want) == 0 || want[e.status]
	})
	if f.Queue {
		sort.SliceStable(es, func(a, b int) bool { return es[a].priority > es[b].priority })
	} else {
		for i, j := 0, len(es)-1; i < j; i, j = i+1, j-1 {
			es[i], es[j] = es[j], es[i]
		}
	}
	if f.Offset > 0 {
		if f.Offset >= len(es) {
			return nil, nil
		}
		es = es[f.Offset:]
	}
	if f.Limit > 0 && len(es) > f.Limit {
		es = es[:f.Limit]
	}
	var out []*store.JobRecord
	for _, e := range es {
		rec, err := s.GetJob(e.id)
		if err != nil {
			if err == store.ErrNotFound {
				continue
			}
			return nil, err
		}
		out = append(out, rec)
	}
	return out, nil
}

func (s *Store) ImportJob(rec *store.JobRecord, events []store.Event) (bool, error) {
	id := rec.ID()
	s.mu.Lock()
	_, exists := s.jobs[id]
	s.mu.Unlock()
	if exists {
		return false, nil
	}
	l, err := s.log(id, true)
	if err != nil {
		return false, err
	}
	for i := l.count(); int(i) < len(events); i++ { // resume after a partial import
		ev := events[i]
		if _, err := l.append(ev.Attempt, ev.JSON); err != nil {
			return false, err
		}
	}
	return true, s.PutJob(rec)
}

func (s *Store) AppendEvent(jobID string, attempt uint32, js []byte) (uint64, error) {
	l, err := s.log(jobID, true)
	if err != nil {
		return 0, err
	}
	return l.append(attempt, js)
}

func (s *Store) ReadEvents(jobID string, after uint64, fn func(store.Event) error) (uint64, error) {
	l, err := s.log(jobID, false)
	if err != nil {
		return after, err
	}
	last, err := l.read(after, func(seq uint64, attempt uint32, js []byte) error {
		return fn(store.Event{Seq: seq, Attempt: attempt, JSON: js})
	})
	if os.IsNotExist(err) {
		err = store.ErrNotFound
	}
	return last, err
}

func (s *Store) EventCount(jobID string) (uint64, error) {
	l, err := s.log(jobID, false)
	if err != nil {
		return 0, err
	}
	return l.count(), nil
}

func (s *Store) DeleteJobs(ids []string) error {
	for _, id := range ids {
		s.mu.Lock()
		l := s.logs[id]
		delete(s.logs, id)
		delete(s.jobs, id)
		s.mu.Unlock()
		if l != nil {
			l.closeWriters()
		}
		if err := os.RemoveAll(s.dirOf(id)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) PruneFinished(cutoff time.Time, batch int) ([]string, error) {
	es := s.sortedEntries(func(e *entry) bool {
		return terminal(e.status) && !e.finished.IsZero() && e.finished.Before(cutoff)
	})
	ids := make([]string, 0, len(es))
	for _, e := range es {
		ids = append(ids, e.id)
	}
	return ids, s.DeleteJobs(ids)
}

func (s *Store) ReferencedDigests() ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[string]bool{}
	var out []string
	for _, e := range s.jobs {
		for _, d := range e.digests {
			if !seen[d] {
				seen[d] = true
				out = append(out, d)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

func (s *Store) LoadBlobUse() (map[string]time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := make(map[string]time.Time, len(s.use))
	for d, t := range s.use {
		m[d] = t
	}
	return m, nil
}

func (s *Store) TouchBlobs(m map[string]time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for d, t := range m {
		s.use[d] = t
	}
	return s.flushUseLocked()
}

func (s *Store) ForgetBlobs(digests []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range digests {
		delete(s.use, d)
	}
	return s.flushUseLocked()
}

func (s *Store) flushUseLocked() error {
	m := make(map[string]int64, len(s.use))
	for d, t := range s.use {
		m[d] = t.UnixNano()
	}
	b, _ := json.Marshal(m)
	return atomicWrite(s.usePath(), b)
}

func (s *Store) Sync() error {
	s.mu.Lock()
	logs := make([]*eventLog, 0, len(s.logs))
	for _, l := range s.logs {
		logs = append(logs, l)
	}
	s.mu.Unlock()
	for _, l := range logs {
		l.sync()
	}
	return nil
}

func (s *Store) Stats() (store.Stats, error) {
	st := store.Stats{Backend: "files", JobsByStatus: map[pb.JobStatus]int{}}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.jobs {
		st.Jobs++
		st.JobsByStatus[e.status]++
	}
	for _, l := range s.logs {
		st.Events += l.count()
	}
	st.BlobUse = len(s.use)
	return st, nil
}

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	for _, l := range s.logs {
		l.closeWriters()
	}
	return nil
}

// atomicWrite writes path via temp file + fsync + rename + directory fsync.
func atomicWrite(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	if d, err := os.Open(dir); err == nil {
		d.Sync()
		d.Close()
	}
	return nil
}

// QueryWorkerJobs filters the in-memory index (id, status, worker, name, package) and reads job.json
// only for the page it returns.
func (s *Store) QueryWorkerJobs(f store.WorkerJobsFilter) (store.WorkerJobsPage, error) {
	if f.WorkerID == "" {
		return store.WorkerJobsPage{}, errors.New("filestore: QueryWorkerJobs needs a worker id")
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	es := s.sortedEntries(func(e *entry) bool {
		if e.worker != f.WorkerID || !f.WantsStatus(e.status) {
			return false
		}
		if f.GPU != nil && e.gpu != *f.GPU {
			return false
		}
		if f.Text != "" {
			q := strings.ToLower(f.Text)
			hit := false
			for _, v := range []string{e.id, e.name, e.pkg, e.pkgDig} {
				if strings.Contains(strings.ToLower(v), q) {
					hit = true
					break
				}
			}
			if !hit {
				return false
			}
		}
		return true
	})
	page := store.WorkerJobsPage{Total: len(es)}
	for i := len(es) - 1; i >= 0 && len(page.Records) < limit; i-- { // sortedEntries is oldest first
		e := es[i]
		if !f.Before.Older(e.created, e.id) {
			continue
		}
		rec, err := s.readRecord(e.id)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			return page, err
		}
		page.Records = append(page.Records, rec)
	}
	return page, nil
}

func (s *Store) WorkerTotals() (map[string]store.WorkerTotals, error) {
	out := map[string]store.WorkerTotals{}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.jobs {
		if e.worker == "" {
			continue
		}
		t := out[e.worker]
		switch e.status {
		case pb.JobStatus_SUCCEEDED:
			t.Succeeded++
		case pb.JobStatus_FAILED:
			t.Failed++
		case pb.JobStatus_CANCELED:
			t.Canceled++
		default:
			continue
		}
		out[e.worker] = t
	}
	return out, nil
}

func (s *Store) BlobReferenced(digest string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.jobs {
		for _, d := range e.digests {
			if d == digest {
				return true, nil
			}
		}
	}
	return false, nil
}
