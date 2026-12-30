package web

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gpurun/internal/blobs"
	"gpurun/internal/pb"
)

func TestJobDetail(t *testing.T) {
	e := newEnv(t)
	c := e.http(tokView)
	wc := caps(2, 1)
	wc.Shares = map[string]bool{"lab": true} // the shared input below needs this share
	w := e.worker("wa", "alpha", wc)
	in1 := e.putBlob([]byte("0123456789"))
	id := e.submit(func(sp *pb.JobSpec) {
		sp.Name = "detail"
		sp.Args = []string{"--steps", "10"}
		sp.Params = map[string]string{"k": "v"}
		sp.Labels = map[string]string{"team": "x"}
		sp.Inputs = []*pb.InputFile{
			{Path: "data/a.bin", Blob: in1},
			{Path: "shared/b.bin", Shared: &pb.SharedPath{Root: "lab", Path: "b.bin"}, Blob: &pb.BlobRef{Digest: "sha256:" + strings.Repeat("ab", 32), Size: 77}},
		}
		sp.Limits = &pb.JobLimits{TimeoutSeconds: 60, MaxAttempts: 5}
		sp.Requirements = &pb.Requirements{Gpu: true, CpuSlots: 2, Labels: map[string]string{"zone": "a"}}
		sp.Priority = 3
	})
	d := c.job(id)
	if d.Job.Status != "queued" || d.Job.Type != "gpu" {
		// a job waiting for the offer
		t.Logf("row: %+v", d.Job)
	}
	o := w.offer()
	w.run(o)
	w.event(o, `{"ts":"2026-03-01T10:00:00Z","type":"run_start","slots":{"cpu_total":2}}`)
	w.event(o, `{"ts":"2026-03-01T10:00:01Z","type":"input_source","path":"data/a.bin","source":"stream","bytes":10,"size":10,"seconds":0.1}`)
	w.event(o, `{"ts":"2026-03-01T10:00:02Z","type":"guest_start","compile_ms":120.5}`)
	w.output(o, "stdout", "not in the events list")
	w.event(o, `{"ts":"2026-03-01T10:00:09Z","type":"host_heartbeat","elapsed_ms":8000,"gpu":{"ops":{"dispatch":{"calls":7,"total_ms":1}},"bytes_written":100,"bytes_read":50}}`)
	// while running: metrics come from the latest heartbeat
	var live api2Detail
	eventually(t, 5*time.Second, "live metrics", func() bool {
		live = detailMap(t, c, id)
		m, _ := live["metrics"].(map[string]any)
		return m["dispatches"] == float64(7)
	})
	if m := live["metrics"].(map[string]any); m["bytes_uploaded"] != float64(100) || m["bytes_downloaded"] != float64(50) || m["source"] != "host_heartbeat (live)" {
		t.Errorf("live metrics: %v", m)
	}
	w.event(o, `{"ts":"2026-03-01T10:00:10Z","type":"run_end","exit_code":0,"reason":"ok","elapsed_ms":10000,"stats":{"ops":{"dispatch":{"calls":40,"total_ms":12},"sync":{"calls":3,"total_ms":2000},"buffer_read":{"calls":2,"total_ms":500}},"bytes_written":4096,"bytes_read":1024,"errors":0,"guest_heartbeats":5}}`)
	w.result(o, 0, "ok")
	eventually(t, 5*time.Second, "finished", func() bool { return c.job(id).Job.EndedAt != nil })

	got := c.job(id)
	if got.Job.ID != id || got.Job.Status != "succeeded" || got.Job.Priority != 3 || got.Job.CPUSlots != 2 || got.Job.InputBytes != 10+77 || got.Job.ExitCode == nil {
		t.Errorf("job: %+v", got.Job)
	}
	sp := got.Spec
	if strings.Join(sp.Args, " ") != "--steps 10" || sp.Params["k"] != "v" || sp.Labels["team"] != "x" || sp.InputsTotal != 2 || len(sp.Inputs) != 2 {
		t.Errorf("spec: %+v", sp)
	}
	if in := sp.Inputs[0]; in.Path != "data/a.bin" || in.Size == nil || *in.Size != 10 || in.Source != "server" || in.Shared != nil {
		t.Errorf("input 0: %+v", in)
	}
	if in := sp.Inputs[1]; in.Source != "shared" || in.Shared == nil || *in.Shared != "lab:b.bin" {
		t.Errorf("input 1: %+v", in)
	}
	if sp.Limits.TimeoutS == nil || *sp.Limits.TimeoutS != 60 || *sp.Limits.MaxAttempts != 5 || sp.Limits.HeartbeatTimeoutS != nil {
		t.Errorf("limits: %+v", sp.Limits)
	}
	if !sp.Requirements.GPU || sp.Requirements.CPUSlots != 2 || sp.Requirements.Labels["zone"] != "a" {
		t.Errorf("requirements: %+v", sp.Requirements)
	}
	if sp.Package.Name == nil || *sp.Package.Name != "demo@1" || sp.Package.Size == 0 || !strings.HasPrefix(sp.Package.Digest, "sha256:") {
		t.Errorf("package: %+v", sp.Package)
	}
	if len(got.Attempts) != 1 || got.Attempts[0].Attempt != 1 || got.Attempts[0].Worker == nil || *got.Attempts[0].Worker != "alpha" || got.Attempts[0].StartedAt == nil || got.Attempts[0].ExitCode == nil {
		t.Errorf("attempts: %+v", got.Attempts)
	}
	var types []string
	for _, ev := range got.Events {
		types = append(types, ev.Type)
		if ev.Text == "" {
			t.Errorf("event %+v", ev)
		}
		if ev.Type == "guest_output" || ev.Type == "host_heartbeat" {
			t.Errorf("bulk event in the lifecycle list: %+v", ev)
		}
	}
	for _, want := range []string{"job_state", "run_start", "input_source", "guest_start", "run_end"} {
		if !strings.Contains(strings.Join(types, ","), want) {
			t.Errorf("events lack %s: %v", want, types)
		}
	}
	if got.EventsTotal < 10 {
		t.Errorf("events_total %d", got.EventsTotal)
	}
	m := got.Metrics
	if m["dispatches"] != float64(40) || m["gpu_seconds"] != 2.5 || m["bytes_uploaded"] != float64(4096) || m["bytes_downloaded"] != float64(1024) ||
		m["elapsed_s"] != 10.0 || m["compile_s"] != 0.1205 || m["input_bytes_fetched"] != float64(10) {
		t.Errorf("metrics: %v", m)
	}
	if v, ok := m["peak_memory_bytes"]; !ok || v != nil {
		t.Errorf("peak_memory_bytes must be present and null: %v %v", v, ok)
	}
	if !got.Preview.Available || got.Preview.Reason != nil {
		t.Errorf("preview: %+v", got.Preview)
	}
	if resp, _ := c.get("/api/v1/jobs/ghost"); resp.StatusCode != 404 {
		t.Errorf("ghost: %d", resp.StatusCode)
	}
	// A job that never ran has null metrics, not zeros.
	q := e.submit(func(sp *pb.JobSpec) { sp.Requirements = &pb.Requirements{CpuSlots: 64} })
	qd := detailMap(t, c, q)
	qm := qd["metrics"].(map[string]any)
	for _, k := range []string{"gpu_seconds", "dispatches", "bytes_uploaded", "bytes_downloaded", "peak_memory_bytes"} {
		if v, ok := qm[k]; !ok || v != nil {
			t.Errorf("queued job metric %s = %v (present %v)", k, v, ok)
		}
	}
	if att := qd["attempts"].([]any); len(att) != 0 {
		t.Errorf("a job that never started has attempts: %v", att)
	}
}

type api2Detail = map[string]any

func detailMap(t *testing.T, c *httpc, id string) api2Detail {
	t.Helper()
	var m api2Detail
	c.getJSON("/api/v1/jobs/"+id, &m)
	return m
}

func TestJobDetailEventsAreCapped(t *testing.T) {
	e := newEnv(t)
	c := e.http(tokView)
	w := e.worker("wa", "alpha", caps(1, 0))
	id := e.submit(nil)
	o := w.offer()
	w.run(o)
	for i := 0; i < 700; i++ {
		w.event(o, `{"type":"input_source","path":"p","source":"cache","bytes":0}`)
	}
	w.result(o, 0, "ok")
	eventually(t, 5*time.Second, "finished", func() bool { return c.job(id).Job.EndedAt != nil })
	d := c.job(id)
	if len(d.Events) != headCap+tailCap || !d.EventsTruncated {
		t.Errorf("%d events, truncated=%v", len(d.Events), d.EventsTruncated)
	}
	// the cap keeps the start and the end of the story
	if d.Events[0].Type != "job_state" || d.Events[len(d.Events)-1].Text == "" || !strings.Contains(d.Events[len(d.Events)-1].Text, "SUCCEEDED") {
		t.Errorf("first %+v last %+v", d.Events[0], d.Events[len(d.Events)-1])
	}
	for i := 1; i < len(d.Events); i++ {
		if d.Events[i].Seq <= d.Events[i-1].Seq {
			t.Fatalf("events out of order at %d", i)
		}
	}
}

func TestPreviewAndBlobs(t *testing.T) {
	e := newEnv(t)
	c := e.http(tokView)
	in := e.putBlob([]byte(strings.Repeat("abcdefghij", 100)))
	sharedOnly := &pb.InputFile{Path: "big.bin", Shared: &pb.SharedPath{Root: "nfs", Path: "big.bin"}}
	id := e.submit(func(sp *pb.JobSpec) {
		sp.Args = []string{"--n", "5"}
		sp.Params = map[string]string{"factor": "3"}
		sp.Inputs = []*pb.InputFile{{Path: "vec.f32", Blob: in}, sharedOnly}
		sp.Limits = &pb.JobLimits{HeartbeatTimeoutSeconds: 99}
		sp.Requirements = &pb.Requirements{Gpu: true}
	})
	var p previewResponse
	c.getJSON("/api/v1/jobs/"+id+"/preview", &p)
	if !p.Available || p.Reason != nil || p.Package == nil || p.JobID != id || p.ABIVersion != 1 {
		t.Fatalf("preview: %+v", p)
	}
	if !strings.HasPrefix(p.Package.URL, "/blobs/sha256:") || p.Package.Size == 0 || len(p.Package.SHA256) != 64 || p.Package.Name != "demo" || p.Package.Entry != "main.wasm" {
		t.Errorf("package: %+v", p.Package)
	}
	if len(p.Inputs) != 1 || p.Inputs[0].Path != "vec.f32" || p.Inputs[0].Size != 1000 || p.Inputs[0].URL != "/blobs/"+in.Digest {
		t.Errorf("inputs: %+v", p.Inputs)
	}
	if strings.Join(p.Args, " ") != "--base --n 5" || p.Params["factor"] != "3" {
		t.Errorf("args %v params %v", p.Args, p.Params)
	}
	if p.Limits["max_memory_pages"] != float64(512) || p.Limits["heartbeat_timeout_seconds"] != float64(99) {
		t.Errorf("limits: %v", p.Limits)
	}
	notes := strings.Join(p.Notes, "\n")
	for _, want := range []string{"shared file share nfs:big.bin", "WebGPU", "checkpoint"} {
		if !strings.Contains(notes, want) {
			t.Errorf("notes lack %q:\n%s", want, notes)
		}
	}

	// ---- blobs: Range, ETag, caching ----
	pkgURL := p.Package.URL
	resp, body := c.get(pkgURL)
	if resp.StatusCode != 200 || len(body) != int(p.Package.Size) {
		t.Fatalf("blob: %d, %d bytes", resp.StatusCode, len(body))
	}
	if digest := blobs.DigestBytes(body); digest != strings.TrimPrefix(pkgURL, "/blobs/") {
		t.Errorf("served bytes hash to %s", digest)
	}
	h := resp.Header
	if h.Get("ETag") != `"`+strings.TrimPrefix(pkgURL, "/blobs/")+`"` || !strings.Contains(h.Get("Cache-Control"), "immutable") || !strings.Contains(h.Get("Cache-Control"), "private") ||
		h.Get("Accept-Ranges") != "bytes" || h.Get("Content-Type") != "application/octet-stream" || h.Get("Content-Length") == "" {
		t.Errorf("blob headers: %v", h)
	}
	if h.Get("Cross-Origin-Embedder-Policy") != "require-corp" {
		t.Error("blob lacks COEP")
	}
	// conditional
	resp, body = c.do("GET", pkgURL, nil, map[string]string{"If-None-Match": h.Get("ETag")})
	if resp.StatusCode != 304 || len(body) != 0 {
		t.Errorf("If-None-Match: %d, %d bytes", resp.StatusCode, len(body))
	}
	// ranges
	inURL := "/blobs/" + in.Digest
	full := strings.Repeat("abcdefghij", 100)
	for hdr, want := range map[string]string{"bytes=0-9": full[:10], "bytes=995-": full[995:], "bytes=-5": full[995:], "bytes=10-19": full[10:20]} {
		resp, body := c.do("GET", inURL, nil, map[string]string{"Range": hdr})
		if resp.StatusCode != 206 || string(body) != want {
			t.Errorf("Range %s: %d %q", hdr, resp.StatusCode, body)
		}
	}
	resp, _ = c.do("GET", inURL, nil, map[string]string{"Range": "bytes=2000-3000"})
	if resp.StatusCode != 416 {
		t.Errorf("unsatisfiable range: %d", resp.StatusCode)
	}
	resp, _ = c.do("GET", inURL, nil, map[string]string{"Range": "bytes=0-1,5-6"})
	if resp.StatusCode != 416 {
		t.Errorf("multi-range: %d", resp.StatusCode)
	}
	resp, body = c.do("HEAD", inURL, nil, nil)
	if resp.StatusCode != 200 || len(body) != 0 || resp.Header.Get("Content-Length") != "1000" {
		t.Errorf("HEAD: %d len %q", resp.StatusCode, resp.Header.Get("Content-Length"))
	}
	// If-Range with a wrong validator returns the whole thing
	resp, body = c.do("GET", inURL, nil, map[string]string{"Range": "bytes=0-9", "If-Range": `"other"`})
	if resp.StatusCode != 200 || len(body) != 1000 {
		t.Errorf("If-Range mismatch: %d %d", resp.StatusCode, len(body))
	}

	// ---- only blobs a job references; nothing to enumerate ----
	stray := e.putBlob([]byte("uploaded but used by no job"))
	for _, path := range []string{"/blobs/" + stray.Digest, "/blobs/sha256:" + strings.Repeat("0", 64), "/blobs/not-a-digest", "/blobs/sha256:ZZ", "/blobs/", "/blobs"} {
		resp, _ := c.get(path)
		if resp.StatusCode != 404 {
			t.Errorf("%s: %d, want 404", path, resp.StatusCode)
		}
	}
	// ---- auth ----
	if resp, _ := e.http("").get(pkgURL); resp.StatusCode != 401 {
		t.Errorf("blob without credentials: %d", resp.StatusCode)
	}
	if resp, _ := e.http(tokWorker).get(pkgURL); resp.StatusCode != 403 {
		t.Errorf("blob with a worker token: %d", resp.StatusCode)
	}
	if resp, _ := e.http(tokView).do("POST", pkgURL, nil, nil); resp.StatusCode != 405 {
		t.Errorf("POST blob: %d", resp.StatusCode)
	}
	if resp, _ := e.http("").get("/api/v1/jobs/" + id + "/preview"); resp.StatusCode != 401 {
		t.Errorf("preview without credentials: %d", resp.StatusCode)
	}
	if resp, _ := c.get("/api/v1/jobs/ghost/preview"); resp.StatusCode != 404 {
		t.Errorf("preview of a ghost: %d", resp.StatusCode)
	}

	// ---- unavailable: the package was garbage-collected ----
	var removed bool
	filepath.WalkDir(filepath.Join(e.dataDir(), "blobs"), func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(path, strings.TrimPrefix(p.Package.URL, "/blobs/sha256:")) {
			removed = os.Remove(path) == nil
		}
		return nil
	})
	if !removed {
		t.Fatal("could not remove the package blob for the test")
	}
	resp, body = c.get("/api/v1/jobs/" + id + "/preview")
	var eb errBody
	if resp.StatusCode != 409 || json.Unmarshal(body, &eb) != nil || eb.Error.Code != "preview_unavailable" || !strings.Contains(eb.Error.Message, "garbage-collected") {
		t.Errorf("gc'd package: %d %s", resp.StatusCode, body)
	}
	d := c.job(id)
	if d.Preview.Available || d.Preview.Reason == nil {
		t.Errorf("detail preview: %+v", d.Preview)
	}
	if resp, _ := c.get(pkgURL); resp.StatusCode != 404 {
		t.Errorf("gc'd blob: %d", resp.StatusCode)
	}

	// ---- unavailable: not a gpurun package ----
	bad := e.putBlob([]byte("this is not a tar archive at all, just text"))
	badJob := e.submit(func(sp *pb.JobSpec) { sp.Package = bad })
	resp, body = c.get("/api/v1/jobs/" + badJob + "/preview")
	if resp.StatusCode != 409 || !strings.Contains(string(body), "cannot be read as a gpurun package") {
		t.Errorf("bad package: %d %s", resp.StatusCode, body)
	}
}

func (e *env) dataDir() string { return e.srv.DataDir() }

func TestBlobDownloadLimit(t *testing.T) {
	e := newEnv(t, envOpts{web: func(c *Config) { c.MaxBlobStreams = 1 }})
	c := e.http(tokView)
	_ = e.submit(nil)
	// hold the only slot, then ask again
	e.web.blobSem <- struct{}{}
	var p previewResponse
	ids := c.jobs("").Items
	c.getJSON("/api/v1/jobs/"+ids[0].ID+"/preview", &p)
	resp, _ := c.get(p.Package.URL)
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") == "" {
		t.Errorf("busy: %d", resp.StatusCode)
	}
	<-e.web.blobSem
	if resp, _ := c.get(p.Package.URL); resp.StatusCode != 200 {
		t.Errorf("free: %d", resp.StatusCode)
	}
}

// ---- live stream ----

func TestStreamLiveUpdates(t *testing.T) {
	e := newEnv(t, envOpts{web: func(c *Config) { c.Heartbeat = 150 * time.Millisecond }})
	c := e.http(tokView)
	resp, closeFn := c.stream("/api/v1/stream")
	defer closeFn()
	st := newSSE(resp.Body)
	first := st.read(2, 3*time.Second)
	if len(first) != 2 || first[0].Retry != "3000" || first[1].Name != "summary" {
		t.Fatalf("hello: %+v", first)
	}

	w := e.worker("wa", "alpha", caps(1, 0))
	id := e.submit(func(sp *pb.JobSpec) { sp.Name = "live" })
	o := w.offer()
	w.run(o)
	var sawWorker, sawQueued, sawRunning, sawSummary, sawHB bool
	evs, ok := st.until(5*time.Second, func(ev sseEvent) bool {
		switch ev.Name {
		case "worker":
			var wk map[string]any
			json.Unmarshal([]byte(ev.Data), &wk)
			sawWorker = sawWorker || wk["id"] == "wa"
		case "job":
			var r map[string]any
			json.Unmarshal([]byte(ev.Data), &r)
			if r["id"] == id {
				sawQueued = sawQueued || r["status"] == "queued"
				sawRunning = sawRunning || r["status"] == "running"
			}
		case "summary":
			var s map[string]map[string]float64
			json.Unmarshal([]byte(ev.Data), &s)
			sawSummary = sawSummary || s["counts"]["running"] == 1
		}
		sawHB = sawHB || strings.HasPrefix(ev.Comment, "hb")
		return sawWorker && sawRunning && sawSummary
	})
	if !ok {
		t.Fatalf("missing live events (worker %v running %v summary %v) in %+v", sawWorker, sawRunning, sawSummary, evs)
	}
	// the job event is the same object as the REST row
	var row map[string]any
	for _, ev := range evs {
		if ev.Name == "job" && strings.Contains(ev.Data, `"status":"running"`) {
			json.Unmarshal([]byte(ev.Data), &row)
		}
	}
	rest := c.jobs("state=running").Items[0]
	if row["id"] != rest.ID || row["name"] != "live" || row["phase"] != "running" || row["worker"] == nil {
		t.Errorf("stream row %v vs rest %+v", row, rest)
	}
	// finish: a succeeded job event and a counts update
	w.result(o, 0, "ok")
	_, ok = st.until(5*time.Second, func(ev sseEvent) bool {
		return ev.Name == "job" && strings.Contains(ev.Data, `"status":"succeeded"`)
	})
	if !ok {
		t.Error("no succeeded job event")
	}
	// a heartbeat comment arrives while idle
	if _, ok := st.until(3*time.Second, func(ev sseEvent) bool { return strings.HasPrefix(ev.Comment, "hb") }); !ok {
		t.Error("no heartbeat comment")
	}
	// disconnect: the hub unsubscribes when the last client leaves
	closeFn()
	eventually(t, 5*time.Second, "hub idle", func() bool {
		e.web.hub.mu.Lock()
		defer e.web.hub.mu.Unlock()
		return len(e.web.hub.clients) == 0 && e.web.hub.sub == nil
	})
}

// blockingWriter simulates a client that stops reading: Write blocks until released.
type blockingWriter struct {
	mu      sync.Mutex
	hdr     http.Header
	buf     strings.Builder
	release chan struct{}
	once    sync.Once
	block   bool
}

func (b *blockingWriter) Header() http.Header { return b.hdr }
func (b *blockingWriter) WriteHeader(int)     {}
func (b *blockingWriter) Flush()              {}
func (b *blockingWriter) Write(p []byte) (int, error) {
	b.mu.Lock()
	blocked := b.block
	b.mu.Unlock()
	if blocked {
		<-b.release
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Write(p)
	return len(p), nil
}
func (b *blockingWriter) text() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestSlowStreamClientDropsAndResyncs(t *testing.T) {
	e := newEnv(t)
	req, _ := http.NewRequest("GET", "/api/v1/stream", nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req = req.WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+tokView)
	bw := &blockingWriter{hdr: http.Header{}, release: make(chan struct{}), block: false}
	done := make(chan struct{})
	go func() { defer close(done); e.web.Handler().ServeHTTP(bw, req) }()
	eventually(t, 5*time.Second, "stream started", func() bool { return strings.Contains(bw.text(), "event: summary") })
	bw.mu.Lock()
	bw.block = true // from now on the client does not read
	bw.mu.Unlock()
	start := e.srv.Summary()
	_ = start

	// Flood the hub with changes while the client is stuck: the server must stay responsive.
	// The client queue holds streamClientQueue (128) events. Keeping the flood to ~70 queued jobs
	// and two flushes overflows the queue (each flush emits a job event per queued job, plus worker
	// and summary) without leaving a queued-job backlog bigger than the queue: submitting any new
	// job later re-marks every queued job, which would otherwise drop the client again and swallow
	// the after-resync event.
	probe := e.srv.Subscribe()
	defer probe.Cancel()
	w := e.worker("wa", "alpha", caps(8, 0))
	deadline := time.Now().Add(10 * time.Second)
	clientDropped := func() bool {
		e.web.hub.mu.Lock()
		defer e.web.hub.mu.Unlock()
		for c := range e.web.hub.clients {
			if c.dropped.Load() {
				return true
			}
		}
		return false
	}
	n := 0
	submitOne := func() string {
		id := e.submit(nil)
		n++
		if n%4 == 0 {
			// the server keeps answering normally under the flood
			begin := time.Now()
			e.srv.Summary()
			if d := time.Since(begin); d > 2*time.Second {
				t.Fatalf("server blocked for %v by a slow stream client", d)
			}
		}
		// consume offers so the worker queue does not clog
		select {
		case m := <-w.in:
			_ = m
		default:
		}
		return id
	}
	const firstWave = 70
	first := make([]string, 0, firstWave)
	for len(first) < firstWave && !clientDropped() && time.Now().Before(deadline) {
		first = append(first, submitOne())
	}
	// Let the hub flush the first wave before adding one more job: the two modest batches
	// overflow the queue without building a huge backlog.
	if !clientDropped() && time.Now().Before(deadline) && len(first) > 0 {
		last := first[len(first)-1]
		flushTimer := time.NewTimer(time.Until(deadline))
		flushed := false
	waitFlush:
		for !flushed && !clientDropped() {
			select {
			case ch := <-probe.C:
				for _, id := range ch.Jobs {
					if id == last {
						flushed = true
						break
					}
				}
			case <-flushTimer.C:
				break waitFlush
			}
		}
		flushTimer.Stop()
		if flushed && !clientDropped() && time.Now().Before(deadline) {
			submitOne()
			for !clientDropped() && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
		}
	}
	if !clientDropped() {
		t.Fatal("flood did not drop the slow client")
	}
	// release the client: it is told to resync, and then gets live events again
	close(bw.release)
	eventually(t, 10*time.Second, "resync event", func() bool { return strings.Contains(bw.text(), "event: resync") })
	if e.web.hub.dropped.Load() == 0 {
		t.Error("the drop was not counted")
	}
	// The flood above can still have changes in flight in the hub: dispatches already running, and
	// marks waiting for the next 200ms hub flush. While the client is slow or dropped those are
	// skipped (or drained), so the client can legitimately fall behind and resync a second time
	// before the backlog is gone. Let the stream settle (no client dropped or queued, every drop
	// answered by a resync, and >2 hub flush intervals of quiet output) before testing live events,
	// so the after-resync change cannot be swallowed by a residual drop.
	quiet := 500 * time.Millisecond
	settleDeadline := time.Now().Add(10 * time.Second)
	lastLen, lastDropped := -1, uint64(0)
	stableSince := time.Now()
	for {
		e.web.hub.mu.Lock()
		busy := false
		for c := range e.web.hub.clients {
			if c.dropped.Load() || len(c.ch) > 0 {
				busy = true
			}
		}
		e.web.hub.mu.Unlock()
		text := bw.text()
		dropped := e.web.hub.dropped.Load()
		resyncs := uint64(strings.Count(text, "event: resync"))
		if busy || len(text) != lastLen || dropped != lastDropped || dropped != resyncs {
			stableSince = time.Now()
			lastLen, lastDropped = len(text), dropped
		} else if time.Since(stableSince) >= quiet {
			if resyncs == 0 {
				t.Error("no resync event")
			}
			if resyncs != dropped {
				t.Errorf("%d resync events for %d drops", resyncs, dropped)
			}
			break
		}
		if time.Now().After(settleDeadline) {
			t.Fatalf("stream did not settle: dropped=%d resyncs=%d busy=%v", dropped, resyncs, busy)
		}
		time.Sleep(5 * time.Millisecond)
	}
	bw.mu.Lock()
	bw.block = false
	bw.mu.Unlock()
	mark := len(bw.text())
	e.submit(func(sp *pb.JobSpec) { sp.Name = "after-resync" })
	eventually(t, 5*time.Second, "live again", func() bool { return strings.Contains(bw.text()[mark:], "after-resync") })
	cancel()
	<-done
}

func TestSSEClientOffer(t *testing.T) {
	c := &sseClient{ch: make(chan []byte, 2), gone: make(chan struct{})}
	c.offer([]byte("a"))
	c.offer([]byte("b"))
	if c.dropped.Load() {
		t.Fatal("dropped too early")
	}
	c.offer([]byte("c")) // full: never blocks, marks the client out of sync
	if !c.dropped.Load() {
		t.Fatal("not marked as dropped")
	}
	c.offer([]byte("d")) // ignored until the client resyncs
	if len(c.ch) != 2 {
		t.Errorf("queue grew: %d", len(c.ch))
	}
}
