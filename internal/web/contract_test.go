package web

import (
	"context"
	"encoding/json"

	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"gpurun/internal/pb"
)

// This file pins the JSON shapes of WEB.md section 4. A schema maps a field name to a type
// ("string", "number", "bool", "object", "array"); a trailing "?" means the value may be null. Every
// field must be present with exactly that kind, and any field NOT in the schema must be listed as an
// allowed addition, so adding or renaming a field fails CI until WEB.md and this table agree.

type schema map[string]string

func checkShape(t *testing.T, what string, got map[string]any, s schema, extras ...string) {
	t.Helper()
	for k, kind := range s {
		v, present := got[k]
		if !present {
			t.Errorf("%s: field %q missing (contract)", what, k)
			continue
		}
		nullable := strings.HasSuffix(kind, "?")
		kind = strings.TrimSuffix(kind, "?")
		if v == nil {
			if !nullable {
				t.Errorf("%s: field %q is null, contract says %s", what, k, kind)
			}
			continue
		}
		var ok bool
		switch kind {
		case "string":
			_, ok = v.(string)
		case "number":
			_, ok = v.(float64)
		case "bool":
			_, ok = v.(bool)
		case "object":
			_, ok = v.(map[string]any)
		case "array":
			_, ok = v.([]any)
		default:
			t.Fatalf("bad schema kind %q", kind)
		}
		if !ok {
			t.Errorf("%s: field %q is %T, contract says %s", what, k, v, kind)
		}
	}
	allowed := map[string]bool{}
	for _, x := range extras {
		allowed[x] = true
	}
	for k := range got {
		if _, in := s[k]; !in && !allowed[k] {
			t.Errorf("%s: field %q is not in the contract table (add it to WEB.md section 4 and to contract_test.go)", what, k)
		}
	}
}

var (
	summarySchema = schema{"server": "object", "now": "string", "counts": "object", "workers": "object"}
	serverSchema  = schema{"version": "string", "started_at": "string", "uptime_s": "number", "store": "string"}
	countsSchema  = schema{"queued": "number", "running": "number", "paused": "number", "succeeded": "number", "failed": "number", "canceled": "number"}
	wcountsSchema = schema{"total": "number", "online": "number", "offline": "number", "draining": "number"}

	workerSchema = schema{
		"id": "string", "name": "string", "state": "string", "last_seen": "string?", "connected_since": "string?", "version": "string?",
		"os": "string?", "arch": "string?", "caps": "object", "slots": "object", "health": "object", "totals": "object", "current": "array",
	}
	capsSchema   = schema{"cpu_slots": "number", "gpus": "array", "mem_bytes": "number?", "labels": "object"}
	gpuSchema    = schema{"index": "number", "name": "string", "type": "string", "memory_bytes": "number?"}
	slotsSchema  = schema{"cpu_used": "number", "cpu_total": "number", "gpu_used": "number", "gpu_total": "number"}
	healthSchema = schema{
		"status": "string", "reasons": "array", "sampled_at": "string?", "load1": "number?", "load5": "number?", "mem_used_bytes": "number?",
		"mem_total_bytes": "number?", "disk_free_bytes": "number?", "disk_total_bytes": "number?", "process_rss_bytes": "number?",
		"uptime_s": "number?", "gpu_device_ok": "bool?",
	}
	healthExtras  = []string{"load15", "cpu_cores", "mem_available_bytes", "host_uptime_s", "received_at"}
	totalsSchema  = schema{"succeeded": "number", "failed": "number", "canceled": "number"}
	currentSchema = schema{"job_id": "string", "name": "string", "phase": "string", "started_at": "string?", "progress": "number?", "eta_s": "number?"}
	eventSchema   = schema{"ts": "string", "text": "string"}

	rowSchema = schema{
		"id": "string", "name": "string", "package": "string", "type": "string", "status": "string", "phase": "string", "attempt": "number",
		"priority": "number", "queue_position": "number?", "queue_reason": "string?", "submitted_at": "string", "started_at": "string?",
		"ended_at": "string?", "queue_wait_s": "number?", "duration_s": "number?", "worker": "object?", "exit_code": "number?", "reason": "string?",
		"error": "string?", "cpu_slots": "number", "gpu": "bool", "input_bytes": "number", "output_bytes": "number?", "progress": "number?",
		"eta": "object?", "checkpoints": "number", "migrations": "number",
	}
	workerRefSchema = schema{"id": "string", "name": "string"}
	etaSchema       = schema{"remaining_s": "number?", "start_in_s": "number?", "basis": "string?", "confidence": "string?"}

	detailSchema   = schema{"job": "object", "spec": "object", "attempts": "array", "metrics": "object", "events": "array", "preview": "object"}
	detailExtras   = []string{"events_total", "events_truncated"}
	specSchema     = schema{"args": "array", "params": "object", "inputs": "array", "limits": "object", "requirements": "object"}
	specExtras     = []string{"inputs_total", "labels", "submitter", "package"}
	inputSchema    = schema{"path": "string", "size": "number?", "source": "string"}
	inputExtras    = []string{"shared", "lazy"}
	attemptSchema  = schema{"attempt": "number", "worker": "string?", "started_at": "string?", "ended_at": "string?", "reason": "string?", "resumed_from_checkpoint": "number?", "exit_code": "number?"}
	attemptExtras  = []string{"worker_id"}
	jobEventSchema = schema{"ts": "string", "type": "string", "text": "string"}
	jobEventExtras = []string{"seq"}
	metricsSchema  = schema{"gpu_seconds": "number?", "dispatches": "number?", "bytes_uploaded": "number?", "bytes_downloaded": "number?", "peak_memory_bytes": "number?"}
	previewObj     = schema{"available": "bool", "reason": "string?"}

	logSchema     = schema{"lines": "array", "next_seq": "number", "truncated": "bool", "total_lines": "number"}
	logExtras     = []string{"has_more", "capped"}
	lineSchema    = schema{"seq": "number", "ts": "string?", "stream": "string", "level": "string?", "text": "string"}
	pageSchema    = schema{"items": "array", "next_cursor": "string?", "total": "number?"}
	prevSchema    = schema{"package": "object", "inputs": "array", "args": "array", "params": "object", "limits": "object", "abi_version": "number", "notes": "array"}
	prevExtras    = []string{"available", "reason", "job_id"}
	prevPkg       = schema{"url": "string", "size": "number", "sha256": "string"}
	prevPkgExtras = []string{"name", "version", "entry"}
	prevInput     = schema{"path": "string", "url": "string", "size": "number"}
	errSchema     = schema{"error": "object"}
)

func asMap(t *testing.T, v any) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("not an object: %T %v", v, v)
	}
	return m
}

func (h *httpc) raw(path string) map[string]any {
	h.t.Helper()
	var m map[string]any
	h.getJSON(path, &m)
	return m
}

func checkWorker(t *testing.T, what string, w map[string]any, detail bool) {
	t.Helper()
	if detail {
		checkShape(t, what, w, workerSchema, "recent_events")
		for _, ev := range w["recent_events"].([]any) {
			checkShape(t, what+".recent_events[]", asMap(t, ev), eventSchema)
		}
	} else {
		checkShape(t, what, w, workerSchema)
	}
	caps := asMap(t, w["caps"])
	checkShape(t, what+".caps", caps, capsSchema)
	for _, g := range caps["gpus"].([]any) {
		checkShape(t, what+".caps.gpus[]", asMap(t, g), gpuSchema)
		if ty := asMap(t, g)["type"]; ty != "discrete" && ty != "integrated" && ty != "cpu" && ty != "unknown" {
			t.Errorf("%s: gpu type %v", what, ty)
		}
	}
	checkShape(t, what+".slots", asMap(t, w["slots"]), slotsSchema)
	checkShape(t, what+".health", asMap(t, w["health"]), healthSchema, healthExtras...)
	checkShape(t, what+".totals", asMap(t, w["totals"]), totalsSchema)
	if st := w["state"]; st != "online" && st != "offline" && st != "draining" {
		t.Errorf("%s: state %v", what, st)
	}
	if st := asMap(t, w["health"])["status"]; st != "ok" && st != "warn" && st != "critical" && st != "unknown" {
		t.Errorf("%s: health status %v", what, st)
	}
	for _, c := range w["current"].([]any) {
		checkShape(t, what+".current[]", asMap(t, c), currentSchema)
	}
}

func checkRow(t *testing.T, what string, r map[string]any) {
	t.Helper()
	checkShape(t, what, r, rowSchema)
	if w, ok := r["worker"].(map[string]any); ok {
		checkShape(t, what+".worker", w, workerRefSchema)
	}
	if e, ok := r["eta"].(map[string]any); ok {
		checkShape(t, what+".eta", e, etaSchema)
	}
	if ty := r["type"]; ty != "cpu" && ty != "gpu" {
		t.Errorf("%s: type %v", what, ty)
	}
	switch r["status"] {
	case "queued", "running", "paused", "succeeded", "failed", "canceled":
	default:
		t.Errorf("%s: status %v", what, r["status"])
	}
	if p, ok := r["progress"].(float64); ok && (p < 0 || p > 1) {
		t.Errorf("%s: progress %v outside 0..1", what, p)
	}
}

func TestContractConformance(t *testing.T) {
	e := newEnv(t)
	c := e.http(tokView)
	wa := e.worker("wa", "alpha", caps(2, 1))
	wa.status(goodHealth())
	e.worker("wb", "beta", caps(1, 0))

	// a succeeded gpu job with output, a failed one, a running one with progress, queued ones
	okID := e.submit(func(sp *pb.JobSpec) { sp.Name = "ok"; sp.Requirements = &pb.Requirements{Gpu: true} })
	o := wa.offer()
	wa.run(o)
	wa.output(o, "stdout", "hi")
	wa.event(o, `{"type":"run_end","exit_code":0,"reason":"ok","elapsed_ms":100,"stats":{"ops":{"dispatch":{"calls":1,"total_ms":1}},"bytes_written":1,"bytes_read":1}}`)
	wa.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_Result{Result: &pb.JobResult{JobId: o.JobId, Attempt: o.Attempt, Reason: "ok", ActiveMs: 100,
		Outputs: []*pb.OutputFile{{Path: "out.bin", Blob: e.putBlob([]byte("result"))}}}}})
	eventually(t, 5*time.Second, "ok done", func() bool { return c.job(okID).Job.EndedAt != nil })
	failID := e.submit(func(sp *pb.JobSpec) { sp.Name = "fail"; sp.Requirements = &pb.Requirements{Gpu: true} })
	o = wa.offer()
	wa.run(o)
	wa.result(o, 3, "guest_exit")
	runID := e.submit(func(sp *pb.JobSpec) { sp.Name = "running"; sp.Requirements = &pb.Requirements{Gpu: true} })
	o = wa.offer()
	wa.run(o)
	wa.progress(o, 0.5, 20)
	eventually(t, 5*time.Second, "progress", func() bool { return c.jobs("state=running").Items[0].Progress != nil })
	e.submit(func(sp *pb.JobSpec) { sp.Name = "queued"; sp.Requirements = &pb.Requirements{CpuSlots: 99} })
	_ = failID

	// summary
	sum := c.raw("/api/v1/summary")
	checkShape(t, "summary", sum, summarySchema)
	checkShape(t, "summary.server", asMap(t, sum["server"]), serverSchema)
	checkShape(t, "summary.counts", asMap(t, sum["counts"]), countsSchema)
	checkShape(t, "summary.workers", asMap(t, sum["workers"]), wcountsSchema)

	// workers
	list := c.raw("/api/v1/workers")
	if len(list["items"].([]any)) != 2 {
		t.Fatalf("workers: %v", list)
	}
	for _, w := range list["items"].([]any) {
		checkWorker(t, "workers[]", asMap(t, w), false)
	}
	checkWorker(t, "worker detail", c.raw("/api/v1/workers/wa"), true)
	checkWorker(t, "worker detail (never reported health)", c.raw("/api/v1/workers/wb"), true)

	// worker history and global table: all four row states
	hist := c.raw("/api/v1/workers/wa/jobs")
	checkShape(t, "history page", hist, pageSchema)
	statuses := map[string]bool{}
	for _, it := range hist["items"].([]any) {
		r := asMap(t, it)
		checkRow(t, "history row", r)
		statuses[r["status"].(string)] = true
	}
	for _, it := range c.raw("/api/v1/jobs?state=&status=&limit=100")["items"].([]any) {
		r := asMap(t, it)
		checkRow(t, "jobs row", r)
		statuses[r["status"].(string)] = true
	}
	for _, want := range []string{"queued", "running", "succeeded", "failed"} {
		if !statuses[want] {
			t.Errorf("the scenario produced no %s row", want)
		}
	}
	checkShape(t, "jobs page", c.raw("/api/v1/jobs"), pageSchema)

	// job detail (finished, running and queued)
	for _, id := range []string{okID, runID, c.jobs("state=queued").Items[0].ID} {
		d := c.raw("/api/v1/jobs/" + id)
		checkShape(t, "detail", d, detailSchema, detailExtras...)
		checkRow(t, "detail.job", asMap(t, d["job"]))
		spec := asMap(t, d["spec"])
		checkShape(t, "detail.spec", spec, specSchema, specExtras...)
		checkShape(t, "detail.spec.limits", asMap(t, spec["limits"]), schema{"timeout_s": "number?", "heartbeat_timeout_s": "number?", "max_output_bytes": "number?", "max_attempts": "number?"}, "max_checkpoint_bytes")
		checkShape(t, "detail.spec.requirements", asMap(t, spec["requirements"]), schema{"gpu": "bool", "cpu_slots": "number", "labels": "object"},
			"min_memory_bytes", "min_cpu_cores", "min_gpu_buffer_bytes", "min_abi_version", "worker")
		for _, in := range spec["inputs"].([]any) {
			checkShape(t, "detail.spec.inputs[]", asMap(t, in), inputSchema, inputExtras...)
		}
		for _, a := range d["attempts"].([]any) {
			checkShape(t, "detail.attempts[]", asMap(t, a), attemptSchema, attemptExtras...)
		}
		for _, ev := range d["events"].([]any) {
			checkShape(t, "detail.events[]", asMap(t, ev), jobEventSchema, jobEventExtras...)
		}
		checkShape(t, "detail.metrics", asMap(t, d["metrics"]), metricsSchema, "elapsed_s", "source", "guest_heartbeats", "host_errors", "ops", "compile_s", "input_bytes_fetched", "input_sources", "events_dropped", "output_dropped_bytes", "log_truncated", "incomplete_scan")
		checkShape(t, "detail.preview", asMap(t, d["preview"]), previewObj)
	}

	// log
	lg := c.raw("/api/v1/jobs/" + okID + "/log")
	checkShape(t, "log", lg, logSchema, logExtras...)
	for _, l := range lg["lines"].([]any) {
		checkShape(t, "log.lines[]", asMap(t, l), lineSchema)
		if s := asMap(t, l)["stream"]; s != "stdout" && s != "stderr" && s != "log" && s != "event" {
			t.Errorf("log stream %v", s)
		}
	}

	// preview
	pv := c.raw("/api/v1/jobs/" + okID + "/preview")
	checkShape(t, "preview", pv, prevSchema, prevExtras...)
	checkShape(t, "preview.package", asMap(t, pv["package"]), prevPkg, prevPkgExtras...)

	// errors
	for _, p := range []string{"/api/v1/jobs/ghost", "/api/v1/workers/ghost", "/api/v1/nonsense"} {
		resp, body := c.get(p)
		var m map[string]any
		if resp.StatusCode != 404 || json.Unmarshal(body, &m) != nil {
			t.Fatalf("%s: %d %s", p, resp.StatusCode, body)
		}
		checkShape(t, "error "+p, m, errSchema)
		checkShape(t, "error.error", asMap(t, m["error"]), schema{"code": "string", "message": "string"})
		if asMap(t, m["error"])["code"] != "not_found" {
			t.Errorf("%s: code %v", p, asMap(t, m["error"])["code"])
		}
	}

	// the stream's events carry the same objects
	resp, closeFn := c.stream("/api/v1/stream")
	defer closeFn()
	st := newSSE(resp.Body)
	e.submit(func(sp *pb.JobSpec) { sp.Name = "triggers-events"; sp.Requirements = &pb.Requirements{CpuSlots: 98} })
	seen := map[string]bool{}
	st.until(5*time.Second, func(ev sseEvent) bool {
		var m map[string]any
		if json.Unmarshal([]byte(ev.Data), &m) != nil {
			return false
		}
		switch ev.Name {
		case "summary":
			checkShape(t, "stream summary", m, summarySchema)
		case "job":
			checkRow(t, "stream job", m)
		case "worker":
			checkWorker(t, "stream worker", m, false)
		}
		seen[ev.Name] = true
		return seen["summary"] && seen["job"] && seen["worker"]
	})
	for _, n := range []string{"summary", "job", "worker"} {
		if !seen[n] {
			t.Errorf("stream never sent %q", n)
		}
	}
	_ = context.Background
	_ = pb.JobStatus_QUEUED
}

// Every field name WEB.md section 4 spells out must exist in the table above, and every contract
// field must be mentioned in WEB.md: the document and the code cannot drift apart silently.
func TestContractMatchesWebMD(t *testing.T) {
	path := filepath.Join("..", "..", "WEB.md")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Skipf("WEB.md not found (%v)", err)
	}
	doc := string(b)
	start := strings.Index(doc, "## 4. API")
	end := strings.Index(doc, "## 5. Pages")
	if start < 0 || end < 0 {
		t.Fatal("cannot find section 4 in WEB.md")
	}
	sec := doc[start:end]

	var all = map[string]bool{}
	for _, x := range healthExtras {
		all[x] = true
	}
	for _, s := range []schema{summarySchema, serverSchema, countsSchema, wcountsSchema, workerSchema, capsSchema, gpuSchema, slotsSchema, healthSchema, totalsSchema,
		currentSchema, eventSchema, rowSchema, workerRefSchema, etaSchema, detailSchema, specSchema, inputSchema, attemptSchema, jobEventSchema, metricsSchema, previewObj,
		logSchema, lineSchema, pageSchema, prevSchema, prevPkg, prevInput, errSchema,
		{"limits": "", "requirements": "", "timeout_s": "", "heartbeat_timeout_s": "", "max_output_bytes": "", "max_attempts": "", "gpu": "", "cpu_slots": "", "labels": "", "max_memory_pages": "",
			"max_checkpoint_bytes": "", "min_memory_bytes": "", "min_cpu_cores": "", "min_gpu_buffer_bytes": "", "min_abi_version": "", "worker": "",
			"timeout_seconds": "", "heartbeat_timeout_seconds": "", "entry": "", "name": "", "version": "", "available": "", "reason": "", "job_id": ""}} {
		for k := range s {
			all[k] = true
		}
	}
	// 1. contract -> code: identifiers in the shapes of section 4
	ident := regexp.MustCompile("[{,]\\s*([a-z][a-z0-9_]*)\\s*(?:[,}:?])")
	words := map[string]bool{}
	for _, m := range ident.FindAllStringSubmatch(sec, -1) {
		words[m[1]] = true
	}
	// words that are not response fields: query parameters, prose, enum members
	notFields := map[string]bool{"from": true, "limit": true, "q": true, "stream": true, "regex": true, "state": true, "status": true, "sort": true, "cursor": true,
		"type": true, "any": true, "known": true, "digest": true, "drain": true, "stderr": true}
	var missing []string
	for w := range words {
		if !all[w] && !notFields[w] && !allowedProse[w] {
			missing = append(missing, w)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("WEB.md section 4 names fields that the conformance table lacks: %v", missing)
	}
	// 2. code -> contract: every table field is mentioned in the section
	var undocumented []string
	for k := range all {
		if !strings.Contains(sec, k) {
			undocumented = append(undocumented, k)
		}
	}
	sort.Strings(undocumented)
	if len(undocumented) > 0 {
		t.Errorf("fields in the conformance table but not in WEB.md section 4: %v", undocumented)
	}
}

// allowedProse are identifiers that look like field names in WEB.md's shorthand but are not response fields.
var allowedProse = map[string]bool{"queue": true, "running": true, "queued": true, "paused": true, "ok": true, "staging": true}
