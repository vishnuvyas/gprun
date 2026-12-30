package web

import (
	"errors"
	"net/http"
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
	if total >= 0 {
		out.Total = &total
	}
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
	jq := server.JobsQuery{
		States: queryList(r, "state"), Statuses: queryList(r, "status"), Text: q.Get("q"), Type: q.Get("type"),
		Sort: strings.TrimSpace(q.Get("sort")), Limit: limit,
	}
	if len(jq.States) == 0 && len(jq.Statuses) == 0 && !q.Has("state") && !q.Has("status") {
		jq.States = []string{"queued", "running", "paused"} // the default view: what is live
	}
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
