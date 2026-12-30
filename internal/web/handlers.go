package web

import (
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"gpurun/internal/pb"
	"gpurun/internal/server"
	"gpurun/internal/store"
	"gpurun/internal/web/api"
)

func (s *Server) routes() {
	m := http.NewServeMux()
	m.HandleFunc("/healthz", s.handleHealthz)
	m.HandleFunc("/login", s.handleLogin) // POST; GET falls through to the UI (the #/login view)
	m.HandleFunc("/logout", s.handleLogout)
	m.HandleFunc("/api/v1/session", get(s.handleSession))

	api := func(p string, h http.HandlerFunc) { m.HandleFunc(p, get(s.require(h))) }
	api("/api/v1/summary", s.handleSummary)
	api("/api/v1/workers", s.handleWorkers)
	api("/api/v1/workers/{id}", s.handleWorker)
	api("/api/v1/workers/{id}/jobs", s.handleWorkerJobs)
	api("/api/v1/jobs", s.handleJobs)
	api("/api/v1/jobs/{id}", s.handleJob)
	api("/api/v1/jobs/{id}/log", s.handleLog)
	api("/api/v1/jobs/{id}/log/stream", s.handleLogStream)
	api("/api/v1/jobs/{id}/preview", s.handlePreview)
	api("/api/v1/stream", s.handleStream)
	api("/blobs/{digest}", s.handleBlob)
	notFound := func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, http.StatusNotFound, "not_found", "no such blob")
	}
	m.HandleFunc("/blobs", notFound)
	m.HandleFunc("/blobs/", notFound) // no listing, ever
	m.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, http.StatusNotFound, "not_found", "no such API endpoint")
	})
	m.Handle("/", s.ui)
	s.mux = m
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Write([]byte("ok\n"))
}

func (s *Server) handleSummary(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.srv.Summary())
}

func (s *Server) handleWorkers(w http.ResponseWriter, r *http.Request) {
	items := s.srv.Workers()
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": len(items)})
}

func (s *Server) handleWorker(w http.ResponseWriter, r *http.Request) {
	d, ok := s.srv.WorkerDetail(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "no such worker")
		return
	}
	writeJSON(w, http.StatusOK, d)
}

type pageOut struct {
	Items      any     `json:"items"`
	NextCursor *string `json:"next_cursor"`
	Total      *int    `json:"total"`
}

func badRequest(w http.ResponseWriter, msg string) {
	writeErr(w, http.StatusBadRequest, "bad_request", msg)
}

// historyCursor is the position in a worker's newest-first history.
type historyCursor struct {
	Created int64  `json:"c"`
	ID      string `json:"i"`
}

func (s *Server) handleWorkerJobs(w http.ResponseWriter, r *http.Request) {
	id, ok := s.srv.ResolveWorkerID(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "no such worker")
		return
	}
	limit, err := queryInt(r, "limit", 50, 500)
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	if limit == 0 {
		limit = 50
	}
	f := store.WorkerJobsFilter{WorkerID: id, Text: r.URL.Query().Get("q"), Limit: limit + 1}
	statuses := queryList(r, "status")
	if err := server.CheckRowStatuses(statuses); err != nil {
		badRequest(w, err.Error())
		return
	}
	f.Statuses = storeStatuses(statuses)
	switch t := r.URL.Query().Get("type"); t {
	case "":
	case "cpu", "gpu":
		g := t == "gpu"
		f.GPU = &g
	default:
		badRequest(w, "type must be cpu or gpu")
		return
	}
	if c := r.URL.Query().Get("cursor"); c != "" {
		var hc historyCursor
		if err := decodeCursor(c, &hc); err != nil {
			badRequest(w, err.Error())
			return
		}
		f.Before = &store.JobCursor{Created: time.Unix(0, hc.Created), ID: hc.ID}
	}
	sortName := strings.TrimSpace(r.URL.Query().Get("sort"))
	if sortName != "" {
		s.workerJobsSorted(w, r, f, limit, sortName)
		return
	}
	rows, created, total, err := s.srv.WorkerJobs(f)
	if err != nil {
		s.log.Error("worker history", "worker", id, "err", err)
		writeErr(w, http.StatusInternalServerError, "internal", "could not read the worker's history")
		return
	}
	out := pageOut{}
	if len(rows) > limit {
		rows = rows[:limit]
		c := encodeCursor(historyCursor{Created: created[limit-1].UnixNano(), ID: rows[limit-1].ID})
		out.NextCursor = &c
	}
	if total < 0 {
		total = store.MaxTotalScan // too many to count exactly: a lower bound
	}
	out.Total = &total
	out.Items = rows
	writeJSON(w, http.StatusOK, out)
}

// storeStatuses maps row statuses to the persisted job statuses they cover.
func storeStatuses(rows []string) []pb.JobStatus {
	var out []pb.JobStatus
	for _, st := range rows {
		switch st {
		case "queued":
			out = append(out, pb.JobStatus_QUEUED)
		case "running":
			out = append(out, pb.JobStatus_OFFERED, pb.JobStatus_STAGING, pb.JobStatus_RUNNING, pb.JobStatus_UPLOADING, pb.JobStatus_PAUSING)
		case "paused":
			out = append(out, pb.JobStatus_PAUSED)
		case "succeeded":
			out = append(out, pb.JobStatus_SUCCEEDED)
		case "failed":
			out = append(out, pb.JobStatus_FAILED)
		case "canceled":
			out = append(out, pb.JobStatus_CANCELED)
		}
	}
	return out
}

func (s *Server) handleJobs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, err := queryInt(r, "limit", 50, 500)
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	if limit == 0 {
		limit = 50
	}
	// `status` (alias `state`) is a comma list of row statuses; empty means the live set; `all` means every job.
	list := queryList(r, "status")
	if len(list) == 0 {
		list = queryList(r, "state")
	}
	if len(list) == 0 {
		list = []string{"queued", "running", "paused"}
	} else if len(list) == 1 && list[0] == "all" {
		list = nil
	}
	jq := server.JobsQuery{Statuses: list, Text: q.Get("q"), Type: q.Get("type"), Sort: strings.TrimSpace(q.Get("sort")), Limit: limit}
	if c := q.Get("cursor"); c != "" {
		var jc server.JobCursor
		if err := decodeCursor(c, &jc); err != nil {
			badRequest(w, err.Error())
			return
		}
		jq.Cursor = &jc
	}
	page, err := s.srv.Jobs(jq)
	if err != nil {
		if errors.Is(err, server.ErrBadQuery) {
			badRequest(w, err.Error())
			return
		}
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	out := pageOut{Items: page.Rows, Total: &page.Total}
	if page.Next != nil {
		c := encodeCursor(page.Next)
		out.NextCursor = &c
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleJob(w http.ResponseWriter, r *http.Request) {
	d, spec, ok := s.srv.JobDetail(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "no such job")
		return
	}
	sum := s.logs.summarize(d.Job.ID, d.Job.Status)
	d.Events, d.EventsTruncated = sum.lifecycleEvents()
	d.Metrics = sum.metrics(d.Job.Type == "gpu")
	d.Preview = s.pre.availability(spec)
	writeJSON(w, http.StatusOK, d)
}

var _ = api.Time

// historySorts are the orders of a worker's history besides the default newest first. They are
// computed over the matching jobs (at most store.MaxTotalScan) and paged by offset, so unlike the
// default order they are a snapshot: rows added while paging can shift pages.
var historySorts = map[string]func(a, b *api.JobRow) int{
	"started":  func(a, b *api.JobRow) int { return strings.Compare(ptrS(a.StartedAt), ptrS(b.StartedAt)) },
	"name":     func(a, b *api.JobRow) int { return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)) },
	"status":   func(a, b *api.JobRow) int { return strings.Compare(a.Status, b.Status) },
	"type":     func(a, b *api.JobRow) int { return strings.Compare(a.Type, b.Type) },
	"duration": func(a, b *api.JobRow) int { return cmpF(a.DurationS, b.DurationS) },
}

func ptrS(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func cmpF(a, b *float64) int {
	x, y := -1.0, -1.0
	if a != nil {
		x = *a
	}
	if b != nil {
		y = *b
	}
	switch {
	case x < y:
		return -1
	case x > y:
		return 1
	}
	return 0
}

type offsetCursor struct {
	Sort string `json:"s"`
	Off  int    `json:"o"`
}

func (s *Server) workerJobsSorted(w http.ResponseWriter, r *http.Request, f store.WorkerJobsFilter, limit int, sortName string) {
	desc := strings.HasPrefix(sortName, "-")
	cmp := historySorts[strings.TrimPrefix(sortName, "-")]
	if cmp == nil {
		badRequest(w, "unknown sort "+strconv.Quote(sortName)+" (want started, name, status, type, duration, optionally with a - prefix)")
		return
	}
	off := 0
	if c := r.URL.Query().Get("cursor"); c != "" {
		var oc offsetCursor
		if err := decodeCursor(c, &oc); err != nil || oc.Sort != sortName || oc.Off < 0 {
			badRequest(w, "malformed cursor (or one from another sort)")
			return
		}
		off = oc.Off
	}
	f.Limit, f.Before = store.MaxTotalScan, nil
	rows, _, _, err := s.srv.WorkerJobs(f)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", "could not read the worker's history")
		return
	}
	sort.SliceStable(rows, func(i, j int) bool {
		c := cmp(&rows[i], &rows[j])
		if desc {
			return c > 0
		}
		return c < 0
	})
	total := len(rows)
	end := min(total, off+limit)
	out := pageOut{Total: &total, Items: []api.JobRow{}}
	if off < total {
		out.Items = rows[off:end]
	}
	if end < total {
		c := encodeCursor(offsetCursor{Sort: sortName, Off: end})
		out.NextCursor = &c
	}
	writeJSON(w, http.StatusOK, out)
}
