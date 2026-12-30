package server

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gpurun/internal/blobs"
	"gpurun/internal/pb"
	"gpurun/internal/store"
	"gpurun/internal/web/api"
)

// This file is the read-only view of the server's state for the web dashboard (internal/web, WEB.md
// section 4): snapshots are built under s.mu from the in-memory job table (which holds every job) and
// the worker registry, and returned as plain values from internal/web/api so nothing escapes the lock.
// Per-worker history, lifetime totals and event reads go to the store.

// webState holds the dashboard's caches and per-worker event rings.
type webState struct {
	wevents map[string][]api.WorkerEvent // worker id -> newest last, guarded by Server.mu

	totMu    sync.Mutex
	totals   map[string]store.WorkerTotals
	totAt    time.Time
	totDirty atomic.Bool
}

func (w *webState) init() { w.wevents = map[string][]api.WorkerEvent{} }

const (
	maxWorkerEvents = 50
	// totalsRefresh bounds how often the lifetime totals are re-read from the store after a job
	// finished; totalsMaxAge is the safety refresh when nothing finished.
	totalsRefresh = 250 * time.Millisecond
	totalsMaxAge  = 30 * time.Second
)

// workerEventLocked appends to a worker's recent-event ring (connect, disconnect, drain, rejects).
func (s *Server) workerEventLocked(id, text string) {
	if len(text) > 300 {
		text = text[:300] + "..."
	}
	evs := append(s.web.wevents[id], api.WorkerEvent{TS: api.Time(s.now()), Text: text})
	if len(evs) > maxWorkerEvents {
		evs = append(evs[:0:0], evs[len(evs)-maxWorkerEvents:]...)
	}
	s.web.wevents[id] = evs
}

// bulkEvent reports whether an encoded event is guest-controlled volume (stdout/stderr, guest logs,
// heartbeats), judged from its "type" without parsing it.
func bulkEvent(js []byte) bool {
	head := js
	if len(head) > 160 {
		head = head[:160]
	}
	i := bytes.Index(head, []byte(`"type":"`))
	if i < 0 {
		return false
	}
	rest := head[i+len(`"type":"`):]
	switch {
	case bytes.HasPrefix(rest, []byte("guest_output")), bytes.HasPrefix(rest, []byte("guest_log")),
		bytes.HasPrefix(rest, []byte("guest_heartbeat")), bytes.HasPrefix(rest, []byte("host_heartbeat")):
		return true
	}
	return false
}

// workerTotals returns the lifetime finished-job counts per worker id, from the store, cached.
func (s *Server) workerTotals() map[string]store.WorkerTotals {
	w := &s.web
	w.totMu.Lock()
	defer w.totMu.Unlock()
	age := s.now().Sub(w.totAt)
	if w.totals == nil || (w.totDirty.Load() && age >= totalsRefresh) || age >= totalsMaxAge {
		w.totDirty.Store(false)
		if m, err := s.db.WorkerTotals(); err == nil {
			w.totals, w.totAt = m, s.now()
		} else {
			s.log.Error("worker totals", "err", err)
			if w.totals == nil {
				w.totals = map[string]store.WorkerTotals{}
			}
		}
	}
	return w.totals
}

// ---- summary ----

// StoreKind is "sqlite" or "files".
func (s *Server) StoreKind() string { return s.cfg.Store }

// StatusInterval is the interval workers were told to report at.
func (s *Server) StatusInterval() time.Duration { return s.cfg.StatusInterval }

// Summary is GET /api/v1/summary.
func (s *Server) Summary() api.Summary {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.summaryLocked()
}

func (s *Server) summaryLocked() api.Summary {
	now := s.now()
	sum := api.Summary{
		Server: api.ServerInfo{Version: serverVersion, StartedAt: api.Time(s.started), UptimeS: math.Round(now.Sub(s.started).Seconds()*10) / 10, Store: s.cfg.Store},
		Now:    api.Time(now),
	}
	c := &sum.Counts
	for _, j := range s.jobs {
		switch effStatus(j) {
		case pb.JobStatus_QUEUED:
			c.Queued++
		case pb.JobStatus_PAUSED:
			c.Paused++
		case pb.JobStatus_SUCCEEDED:
			c.Succeeded++
		case pb.JobStatus_FAILED:
			c.Failed++
		case pb.JobStatus_CANCELED:
			c.Canceled++
		default:
			c.Running++
		}
	}
	wc := &sum.Workers
	for _, w := range s.workers {
		wc.Total++
		switch {
		case w.sess == nil:
			wc.Offline++
		case w.noNewWork():
			wc.Draining++
		default:
			wc.Online++
		}
	}
	return sum
}

// ---- workers ----

func (s *Server) workerLocked(w *worker, totals map[string]store.WorkerTotals, now time.Time) api.Worker {
	out := api.Worker{ID: w.id, Name: w.name, Caps: api.CapsFrom(w.caps), Current: []api.Current{}}
	switch {
	case w.sess == nil:
		out.State = "offline"
	case w.noNewWork():
		out.State = "draining"
	default:
		out.State = "online"
	}
	out.LastSeen, out.ConnectedSince = api.TimeP(w.lastSeen), api.TimeP(w.connectedSince)
	if w.caps != nil {
		out.Version, out.OS, out.Arch = api.SNil(w.caps.Version), api.SNil(w.caps.Os), api.SNil(w.caps.Arch)
	}
	v := w.slotView()
	out.Slots = api.Slots{CPUUsed: v.totalCPU - v.freeCPU, CPUTotal: v.totalCPU, GPUUsed: v.totalGPU - v.freeGPU, GPUTotal: v.totalGPU}
	out.Health = api.HealthFrom(w.health, w.healthAt, now, s.cfg.StatusInterval, w.sess != nil)
	if t, ok := totals[w.id]; ok {
		out.Totals = api.Totals{Succeeded: t.Succeeded, Failed: t.Failed, Canceled: t.Canceled}
	}
	jobs := make([]*job, 0, len(w.running))
	for _, j := range w.running {
		jobs = append(jobs, j)
	}
	sort.Slice(jobs, func(a, b int) bool {
		if !jobs[a].started.Equal(jobs[b].started) {
			return jobs[a].started.Before(jobs[b].started)
		}
		return jobs[a].id < jobs[b].id
	})
	for _, j := range jobs {
		info := s.baseInfoLocked(j)
		row := api.RowFromInfo(info, j.spec, j.workerID, now)
		cur := api.Current{JobID: j.id, Name: row.Name, Phase: row.Phase, StartedAt: row.StartedAt, Progress: row.Progress}
		if row.ETA != nil {
			cur.ETAS = row.ETA.RemainingS
		}
		out.Current = append(out.Current, cur)
	}
	return out
}

// Workers lists every worker the server knows (connected now, or seen since it started, or holding a
// job from before a restart), by name.
func (s *Server) Workers() []api.Worker {
	totals := s.workerTotals()
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	out := make([]api.Worker, 0, len(s.workers))
	for _, w := range s.workers {
		out = append(out, s.workerLocked(w, totals, now))
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].Name != out[b].Name {
			return out[a].Name < out[b].Name
		}
		return out[a].ID < out[b].ID
	})
	return out
}

// WorkersByID returns the workers with the given ids (unknown ids are skipped).
func (s *Server) WorkersByID(ids []string) []api.Worker {
	totals := s.workerTotals()
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var out []api.Worker
	for _, id := range ids {
		if w := s.workers[id]; w != nil {
			out = append(out, s.workerLocked(w, totals, now))
		}
	}
	return out
}

// WorkerDetail is GET /api/v1/workers/{id}; the id may also be the worker's name when unambiguous.
func (s *Server) WorkerDetail(id string) (api.WorkerDetail, bool) {
	totals := s.workerTotals()
	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.workers[id]
	if w == nil {
		for _, c := range s.workers {
			if c.name == id {
				if w != nil {
					return api.WorkerDetail{}, false // ambiguous name
				}
				w = c
			}
		}
	}
	if w == nil {
		return api.WorkerDetail{}, false
	}
	d := api.WorkerDetail{Worker: s.workerLocked(w, totals, s.now()), RecentEvents: []api.WorkerEvent{}}
	evs := s.web.wevents[w.id]
	for i := len(evs) - 1; i >= 0; i-- { // newest first
		d.RecentEvents = append(d.RecentEvents, evs[i])
	}
	return d, true
}

// ---- jobs ----

// ErrBadQuery is returned for an invalid filter or sort.
var ErrBadQuery = errors.New("bad query")

// JobCursor is a position in a sorted job list (opaque to clients; internal/web encodes it).
type JobCursor struct {
	Sort string     `json:"s"`
	K    [4]float64 `json:"n"`
	Str  string     `json:"k"`
	ID   string     `json:"i"`
}

// JobsQuery selects rows of the global jobs table.
type JobsQuery struct {
	// States / Statuses are row statuses (queued, running, paused, succeeded, failed, canceled). If
	// Statuses is non-empty it applies (intersected with States when both are given); otherwise
	// States applies; both empty = every job.
	States, Statuses []string
	Text             string
	Type             string // "cpu" | "gpu" | ""
	WorkerID         string
	Sort             string // queue (default) | [-]submitted | [-]started | [-]ended | [-]name | [-]priority | [-]duration | [-]status
	Limit            int
	Cursor           *JobCursor
}

// JobsPage is one page of rows; Total counts all matches. Next is nil at the end.
type JobsPage struct {
	Rows  []api.JobRow
	Total int
	Next  *JobCursor
}

// sortKey orders rows; a cursor is the key of the last row of a page, so a page never depends on what
// happened to the rows before it.
type sortKey struct {
	n   [4]float64
	str string
	id  string
}

func rowStatus(j *job) string {
	st, _ := api.StatusOf(effStatus(j), j.mig)
	return st
}

var validRowStatus = map[string]bool{"queued": true, "running": true, "paused": true, "succeeded": true, "failed": true, "canceled": true}

// CheckRowStatuses validates a status list.
func CheckRowStatuses(list []string) error {
	for _, st := range list {
		if !validRowStatus[st] {
			return fmt.Errorf("%w: unknown status %q (want queued, running, paused, succeeded, failed or canceled)", ErrBadQuery, st)
		}
	}
	return nil
}

func (s *Server) sortKeyFn(sortName string, pos map[*job]int, now time.Time) (func(*job) sortKey, bool, error) {
	desc := strings.HasPrefix(sortName, "-")
	name := strings.TrimPrefix(sortName, "-")
	ms := func(t time.Time) float64 { return float64(t.UnixMilli()) }
	n1 := func(v float64, id string) sortKey { return sortKey{n: [4]float64{v}, id: id} }
	var f func(*job) sortKey
	switch name {
	case "queue", "":
		// Running (and paused) jobs first by start time, then queued jobs in scheduling order, then
		// finished jobs newest first. A queued job's key is intrinsic (priority, submit time), not its
		// position, so a cursor survives other jobs leaving the queue; with --sjf-tiebreak the order is
		// not intrinsic and the position is used.
		f = func(j *job) sortKey {
			switch st := rowStatus(j); st {
			case "running", "paused":
				return sortKey{n: [4]float64{0, ms(j.started)}, id: j.id}
			case "queued":
				if s.cfg.SJFTiebreak {
					return sortKey{n: [4]float64{1, float64(pos[j])}, id: j.id}
				}
				return sortKey{n: [4]float64{1, -float64(j.priority), float64(j.created.Unix()), float64(j.created.Nanosecond())}, id: j.id}
			}
			return sortKey{n: [4]float64{2, 5e12 - ms(j.finished)}, id: j.id}
		}
		if desc {
			return nil, false, fmt.Errorf("%w: sort=queue has no descending form", ErrBadQuery)
		}
	case "position":
		// queued jobs by queue position; running and paused ones before them, finished ones after
		f = func(j *job) sortKey {
			switch rowStatus(j) {
			case "queued":
				return n1(float64(pos[j]), j.id)
			case "running", "paused":
				return n1(-1, j.id)
			}
			return n1(1e9, j.id)
		}
	case "worker":
		f = func(j *job) sortKey { return sortKey{str: strings.ToLower(j.workerName), id: j.id} }
	case "type":
		f = func(j *job) sortKey {
			if store.NeedsGPU(j.spec) {
				return sortKey{str: "gpu", id: j.id}
			}
			return sortKey{str: "cpu", id: j.id}
		}
	case "submitted":
		f = func(j *job) sortKey { return n1(ms(j.created), j.id) }
	case "started":
		f = func(j *job) sortKey { return n1(ms(j.started), j.id) }
	case "ended":
		f = func(j *job) sortKey { return n1(ms(j.finished), j.id) }
	case "name":
		f = func(j *job) sortKey { return sortKey{str: strings.ToLower(j.spec.GetName()), id: j.id} }
	case "priority":
		f = func(j *job) sortKey { return n1(float64(j.priority), j.id) }
	case "status":
		f = func(j *job) sortKey { return sortKey{str: rowStatus(j), id: j.id} }
	case "duration":
		f = func(j *job) sortKey {
			if j.started.IsZero() {
				return sortKey{id: j.id}
			}
			end := now
			if !j.finished.IsZero() {
				end = j.finished
			}
			return n1(end.Sub(j.started).Seconds(), j.id)
		}
	default:
		return nil, false, fmt.Errorf("%w: unknown sort %q", ErrBadQuery, sortName)
	}
	return f, desc, nil
}

func keyLess(a, b sortKey) bool {
	for i := range a.n {
		if a.n[i] != b.n[i] {
			return a.n[i] < b.n[i]
		}
	}
	if a.str != b.str {
		return a.str < b.str
	}
	return a.id < b.id
}

// Jobs lists rows of the global jobs table (WEB.md: GET /api/v1/jobs).
func (s *Server) Jobs(q JobsQuery) (JobsPage, error) {
	if err := CheckRowStatuses(q.States); err != nil {
		return JobsPage{}, err
	}
	if err := CheckRowStatuses(q.Statuses); err != nil {
		return JobsPage{}, err
	}
	if q.Type != "" && q.Type != "cpu" && q.Type != "gpu" {
		return JobsPage{}, fmt.Errorf("%w: type must be cpu or gpu", ErrBadQuery)
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 500)
	want := map[string]bool{}
	switch {
	case len(q.Statuses) > 0 && len(q.States) > 0:
		in := map[string]bool{}
		for _, st := range q.States {
			in[st] = true
		}
		for _, st := range q.Statuses {
			if in[st] {
				want[st] = true
			}
		}
		if len(want) == 0 {
			return JobsPage{Rows: []api.JobRow{}}, nil
		}
	case len(q.Statuses) > 0:
		for _, st := range q.Statuses {
			want[st] = true
		}
	default:
		for _, st := range q.States {
			want[st] = true
		}
	}
	sortName := q.Sort
	if sortName == "" {
		sortName = "queue"
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	pos := map[*job]int{}
	for i, j := range s.queueOrderLocked() {
		pos[j] = i + 1
	}
	keyOf, desc, err := s.sortKeyFn(sortName, pos, now)
	if err != nil {
		return JobsPage{}, err
	}
	type cand struct {
		j *job
		k sortKey
	}
	var cands []cand
	for _, j := range s.jobs {
		if len(want) > 0 && !want[rowStatus(j)] {
			continue
		}
		if q.Type != "" && (q.Type == "gpu") != store.NeedsGPU(j.spec) {
			continue
		}
		if q.WorkerID != "" && j.workerID != q.WorkerID {
			continue
		}
		if !store.MatchText(q.Text, j.id, j.spec) {
			continue
		}
		cands = append(cands, cand{j, keyOf(j)})
	}
	sort.Slice(cands, func(a, b int) bool {
		if desc {
			return keyLess(cands[b].k, cands[a].k)
		}
		return keyLess(cands[a].k, cands[b].k)
	})
	page := JobsPage{Total: len(cands), Rows: []api.JobRow{}}
	start := 0
	if c := q.Cursor; c != nil {
		if c.Sort != sortName {
			return JobsPage{}, fmt.Errorf("%w: the cursor belongs to sort %q", ErrBadQuery, c.Sort)
		}
		ck := sortKey{n: c.K, str: c.Str, id: c.ID}
		start = sort.Search(len(cands), func(i int) bool { // first candidate strictly after the cursor
			if desc {
				return keyLess(cands[i].k, ck)
			}
			return keyLess(ck, cands[i].k)
		})
	}
	end := min(len(cands), start+limit)
	var qe map[*job]*pb.QueueEta
	for _, c := range cands[start:end] {
		if c.j.status == pb.JobStatus_QUEUED {
			qe = s.queueEtasLocked()
			break
		}
	}
	if qe == nil {
		qe = map[*job]*pb.QueueEta{}
	}
	for _, c := range cands[start:end] {
		page.Rows = append(page.Rows, s.rowLocked(c.j, pos[c.j], qe, now))
	}
	if end < len(cands) {
		last := cands[end-1]
		page.Next = &JobCursor{Sort: sortName, K: last.k.n, Str: last.k.str, ID: last.k.id}
	}
	return page, nil
}

func (s *Server) rowLocked(j *job, qpos int, qe map[*job]*pb.QueueEta, now time.Time) api.JobRow {
	info := s.infoWithQueueEta(j, uint32(qpos), qe)
	return api.RowFromInfo(info, j.spec, j.workerID, now)
}

// JobRows returns the current rows of the given jobs (unknown ids are skipped).
func (s *Server) JobRows(ids []string) []api.JobRow {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var qe map[*job]*pb.QueueEta
	pos := map[*job]int{}
	for _, id := range ids {
		if j := s.jobs[id]; j != nil && j.status == pb.JobStatus_QUEUED {
			qe = s.queueEtasLocked()
			for i, q := range s.queueOrderLocked() {
				pos[q] = i + 1
			}
			break
		}
	}
	if qe == nil {
		qe = map[*job]*pb.QueueEta{}
	}
	out := make([]api.JobRow, 0, len(ids))
	for _, id := range ids {
		if j := s.jobs[id]; j != nil {
			out = append(out, s.rowLocked(j, pos[j], qe, now))
		}
	}
	return out
}

// JobDetail returns the record-derived part of GET /api/v1/jobs/{id} and the job's spec (immutable,
// safe to read after the call).
func (s *Server) JobDetail(id string) (*api.JobDetail, *pb.JobSpec, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[id]
	if j == nil {
		return nil, nil, false
	}
	info := s.infoLocked(j, s.qposLocked(j))
	d := api.DetailFromInfo(info, j.spec, j.workerID, s.now())
	d.EventsTotal = j.events
	return d, j.spec, true
}

// WorkerJobs is GET /api/v1/workers/{id}/jobs: the worker's history from the store, newest first.
//
// created holds each row's exact submit time (rows only carry milliseconds), for building cursors.
func (s *Server) WorkerJobs(f store.WorkerJobsFilter) (rows []api.JobRow, created []time.Time, total int, err error) {
	page, err := s.db.QueryWorkerJobs(f)
	if err != nil {
		return nil, nil, 0, err
	}
	now := s.now()
	rows = make([]api.JobRow, 0, len(page.Records))
	for _, rec := range page.Records {
		rows = append(rows, api.RowFromInfo(rec.Info, rec.Spec, rec.WorkerID, now))
		created = append(created, rec.Info.GetCreated().AsTime())
	}
	return rows, created, page.Total, nil
}

// ResolveWorkerID maps a worker id or unambiguous name to its id.
func (s *Server) ResolveWorkerID(idOrName string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.workers[idOrName] != nil {
		return idOrName, true
	}
	found := ""
	for id, w := range s.workers {
		if w.name == idOrName {
			if found != "" {
				return "", false
			}
			found = id
		}
	}
	return found, found != ""
}

// ---- events and logs ----

// JobEventState is what a log reader needs to follow a job: the number of events stored, whether the
// job has ended, and a channel closed when the next event is appended.
func (s *Server) JobEventState(id string) (last uint64, terminal bool, notify <-chan struct{}, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[id]
	if j == nil {
		return 0, false, nil, false
	}
	return j.events, isTerminal(j.status), j.notify, true
}

// ReadJobEvents calls fn for every stored event with seq > after (see store.Store.ReadEvents).
func (s *Server) ReadJobEvents(id string, after uint64, fn func(store.Event) error) (uint64, error) {
	return s.db.ReadEvents(id, after, fn)
}

// Closing is closed when the server shuts down (long-lived HTTP streams end on it).
func (s *Server) Closing() <-chan struct{} { return s.closingCh }

// ---- blobs ----

// ErrBlobNotServed: the digest is not referenced by any stored job, so the dashboard does not serve it.
var ErrBlobNotServed = errors.New("blob is not referenced by any job")

// OpenViewBlob opens a blob for the dashboard. Only blobs a stored job references (package, input or
// output) are served; there is no way to enumerate or fetch anything else.
func (s *Server) OpenViewBlob(digest string) (io.ReadSeekCloser, error) {
	if !blobs.ValidDigest(digest) {
		return nil, ErrBlobNotServed
	}
	ok, err := s.db.BlobReferenced(digest)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrBlobNotServed
	}
	return s.tstore.Open(digest)
}

// HasBlob reports whether the server's store holds the blob (a job's package may have been
// garbage-collected or never uploaded).
func (s *Server) HasBlob(digest string) bool {
	if !s.store.Has(digest) {
		return false
	}
	rs, err := s.store.Open(digest) // the index can outlive a file removed behind the server's back
	if err != nil {
		return false
	}
	rs.Close()
	return true
}

// DataDir is the server's data directory.
func (s *Server) DataDir() string { return s.cfg.DataDir }
