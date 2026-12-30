// Command fixtures is a FIXTURE SERVER for developing and testing the gpurun
// dashboard UI without the real server. It implements the WEB.md section 4 API with
// realistic fake data and serves the UI files from the filesystem (not embedded).
//
//	go run ./internal/web/ui/test/fixtures -addr 127.0.0.1:8099
//
// Flags: -ui DIR (default: auto-detected internal/web/ui), -auth (require login with the
// fixed fixture token), -tick DURATION (SSE mutation period, default 1.5s).
package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"hash/fnv"
	"log"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const fixtureToken = "fixture-token-not-a-secret"

const csp = "default-src 'self'; script-src 'self' 'wasm-unsafe-eval'; style-src 'self'; connect-src 'self'; worker-src 'self' blob:; img-src 'self' data:"

// ---------------------------------------------------------------- model

type Worker struct {
	ID             string
	Name           string
	State          string
	LastSeen       time.Time
	ConnectedSince *time.Time
	Version, OS    string
	Arch           string
	CPUSlots       int
	GPUs           []map[string]any
	MemBytes       int64
	Labels         map[string]string
	Health         map[string]any
	Succeeded      int
	Failed         int
	Canceled       int
	Events         []map[string]any
}

type Job struct {
	ID, Name, Package, Type, Status, Phase string
	Attempt, Priority                      int
	Submitted                              time.Time
	Started, Ended                         *time.Time
	QueueWait                              *float64
	Duration                               float64 // for finished jobs
	WorkerID                               string
	ExitCode                               *int
	Reason, Error                          *string
	CPUSlots                               int
	GPU                                    bool
	InBytes, OutBytes                      int64
	Progress                               *float64
	TotalSeconds                           float64 // how long a running job takes
	Checkpoints, Migrations                int
	QueueReason                            string
	Lines                                  int     // static log lines (finished jobs)
	LiveRate                               float64 // lines/second while running
	Kind                                   string  // log flavour
	NoPreview                              string
}

type State struct {
	mu      sync.Mutex
	workers []*Worker
	jobs    []*Job
	byID    map[string]*Job
	started time.Time
	subs    map[chan sseMsg]struct{}
	rng     *rand.Rand
	nextJob int
}

type sseMsg struct {
	event string
	data  []byte
}

var st = &State{byID: map[string]*Job{}, subs: map[chan sseMsg]struct{}{}}

func ptr[T any](v T) *T { return &v }

func rfc(t time.Time) string { return t.UTC().Truncate(time.Second).Format(time.RFC3339) }
func rfcp(t *time.Time) any {
	if t == nil {
		return nil
	}
	return rfc(*t)
}

// ---------------------------------------------------------------- data generation

var jobNames = []string{"render-scene", "matmul-bench", "nbody-sim", "llm-embed-batch", "sha256-sweep", "fft-convolve",
	"mandelbrot-tiles", "kmeans-cluster", "raytrace-frames", "particle-fluid", "cfd-lid-cavity", "hash-crack-demo",
	"image-denoise", "monte-carlo-pi", "wave-propagation", "transcode-clip", "resnet-infer", "cipher-roundtrip"}

func (s *State) init() {
	s.rng = rand.New(rand.NewSource(42))
	now := time.Now().UTC()
	s.started = now.Add(-26 * time.Hour)
	mk := func(id, name, state, os, arch string, cpu int, gpus []map[string]any, health string, reasons []string) *Worker {
		cs := now.Add(-time.Duration(s.rng.Intn(70)+2) * time.Hour)
		w := &Worker{ID: id, Name: name, State: state, LastSeen: now, ConnectedSince: &cs, Version: "v0.14.2", OS: os, Arch: arch,
			CPUSlots: cpu, GPUs: gpus, MemBytes: int64(cpu) * 4 << 30, Labels: map[string]string{"arch": arch, "zone": "lab-" + string(rune('a'+s.rng.Intn(3)))}}
		w.Health = map[string]any{"status": health, "reasons": reasons, "sampled_at": rfc(now), "load1": 1.0, "load5": 1.0,
			"mem_used_bytes": w.MemBytes / 3, "mem_total_bytes": w.MemBytes, "disk_free_bytes": int64(400) << 30, "disk_total_bytes": int64(1000) << 30,
			"process_rss_bytes": int64(800) << 20, "uptime_s": 86400.0 * 3, "gpu_device_ok": len(gpus) > 0}
		if state == "offline" {
			w.ConnectedSince = nil
			w.LastSeen = now.Add(-47 * time.Minute)
			w.Health["status"] = "unknown"
			w.Health["reasons"] = []string{"no heartbeat for 47 minutes"}
			w.Health["gpu_device_ok"] = nil
			delete(w.Health, "load1")
			w.Health["load1"] = nil
			w.Health["load5"] = nil
		}
		w.Events = []map[string]any{
			{"ts": rfc(now.Add(-3 * time.Hour)), "text": "worker connected from 10.0.4." + strconv.Itoa(s.rng.Intn(200)+2)},
			{"ts": rfc(now.Add(-90 * time.Minute)), "text": "rejected job: requires gpu type discrete"},
			{"ts": rfc(now.Add(-20 * time.Minute)), "text": "health sample: load within limits"},
		}
		if state == "draining" {
			w.Events = append(w.Events, map[string]any{"ts": rfc(now.Add(-5 * time.Minute)), "text": "drain requested by operator; finishing current jobs"})
		}
		if state == "offline" {
			w.Events = append(w.Events, map[string]any{"ts": rfc(now.Add(-47 * time.Minute)), "text": "disconnected: connection reset by peer"})
		}
		s.workers = append(s.workers, w)
		return w
	}
	gpu := func(name, typ string, mem int64) map[string]any {
		return map[string]any{"index": 0, "name": name, "type": typ, "memory_bytes": mem}
	}
	g2 := []map[string]any{gpu("NVIDIA GeForce RTX 4090", "discrete", 24<<30), gpu("NVIDIA GeForce RTX 4090", "discrete", 24<<30)}
	g2[1]["index"] = 1
	mk("w-7f3a1c", "gpu-box-01", "online", "linux", "amd64", 32, g2, "ok", []string{})
	mk("w-2b9e40", "mac-studio-02", "online", "darwin", "arm64", 16, []map[string]any{gpu("Apple M2 Ultra", "integrated", 96<<30)}, "warn",
		[]string{"load 14.2 > 12 cores", "disk free 9% < 10%"})
	mk("w-c04d77", "cpu-farm-03", "online", "linux", "amd64", 64, []map[string]any{gpu("llvmpipe (LLVM 17.0.6, 256 bits)", "cpu", 0)}, "critical",
		[]string{"memory 97% used", "load 71.8 > 64 cores", "gpu device lost 2 min ago"})
	mk("w-91d2e5", "edge-04-with-a-really-long-hostname-for-wrapping-tests", "offline", "linux", "arm64", 8, []map[string]any{gpu("unknown adapter", "unknown", 0)}, "unknown", nil)
	mk("w-55aa10", "draining-05", "draining", "linux", "amd64", 24, []map[string]any{gpu("AMD Radeon RX 7900 XTX", "discrete", 24<<30)}, "ok", []string{})
	mk("w-0e6b3d", "nogpu-06", "online", "linux", "amd64", 12, []map[string]any{}, "ok", []string{})

	kinds := []string{"normal", "normal", "normal", "warnings", "errors", "unicode"}
	newJob := func(id string) *Job {
		name := fmt.Sprintf("%s-%04d", jobNames[s.rng.Intn(len(jobNames))], s.rng.Intn(9999))
		isGPU := s.rng.Intn(100) < 65
		j := &Job{ID: id, Name: name, Package: strings.SplitN(name, "-", 2)[0] + "-" + []string{"v1", "v2", "v3.1"}[s.rng.Intn(3)] + ".tar",
			Type: map[bool]string{true: "gpu", false: "cpu"}[isGPU], GPU: isGPU, CPUSlots: []int{1, 1, 2, 4, 8}[s.rng.Intn(5)],
			Priority: []int{0, 0, 0, 1, 5, 10}[s.rng.Intn(6)], Attempt: 1, InBytes: int64(s.rng.Intn(900)+1) << 20, Kind: kinds[s.rng.Intn(len(kinds))]}
		return j
	}
	addJob := func(j *Job) { s.jobs = append(s.jobs, j); s.byID[j.ID] = j }
	hexid := func() string { return fmt.Sprintf("job-%08x", s.rng.Uint32()) }

	// historical jobs
	finish := func(j *Job, w *Worker, endedAgo time.Duration) {
		r := s.rng.Intn(100)
		dur := float64(s.rng.Intn(1800)+3) + s.rng.Float64()
		if s.rng.Intn(20) == 0 {
			dur = float64(s.rng.Intn(40000) + 4000)
		}
		wait := float64(s.rng.Intn(600)) + s.rng.Float64()
		end := now.Add(-endedAgo)
		start := end.Add(-time.Duration(dur * float64(time.Second)))
		j.Submitted = start.Add(-time.Duration(wait * float64(time.Second)))
		j.Started, j.Ended, j.QueueWait, j.Duration = &start, &end, &wait, dur
		j.WorkerID = w.ID
		j.OutBytes = int64(s.rng.Intn(500)+1) << 18
		j.Lines = 20 + s.rng.Intn(600)
		switch {
		case r < 82:
			j.Status, j.Phase, j.ExitCode = "succeeded", "done", ptr(0)
			w.Succeeded++
		case r < 94:
			j.Status, j.Phase, j.ExitCode = "failed", "done", ptr(1+s.rng.Intn(3))
			j.Reason = ptr([]string{"guest_exit", "gpu_error", "timeout", "oom"}[s.rng.Intn(4)])
			j.Error = ptr("job failed: " + *j.Reason + " after " + fmt.Sprintf("%.0f", dur) + " s")
			w.Failed++
			j.Kind = "errors"
		default:
			j.Status, j.Phase = "canceled", "done"
			j.Reason = ptr("canceled by user")
			w.Canceled++
		}
		if s.rng.Intn(8) == 0 {
			j.Checkpoints = s.rng.Intn(6) + 1
		}
	}
	endedAgo := 4 * time.Minute
	for i := 0; i < 5230; i++ { // worker 1: pagination
		j := newJob(hexid())
		endedAgo += time.Duration(s.rng.Intn(300)+20) * time.Second
		finish(j, s.workers[0], endedAgo)
		addJob(j)
	}
	for wi := 1; wi < 6; wi++ {
		n := 30 + s.rng.Intn(50)
		if wi == 3 {
			n = 12
		}
		endedAgo = 6 * time.Minute
		for i := 0; i < n; i++ {
			j := newJob(hexid())
			endedAgo += time.Duration(s.rng.Intn(3000)+60) * time.Second
			finish(j, s.workers[wi], endedAgo)
			addJob(j)
		}
	}
	// running jobs
	run := func(j *Job, w *Worker, prog float64, phase string) {
		total := float64(s.rng.Intn(600) + 240)
		start := now.Add(-time.Duration(prog*total) * time.Second)
		j.Status, j.Phase, j.WorkerID, j.Started = "running", phase, w.ID, &start
		j.TotalSeconds = total
		j.Progress = ptr(prog)
		j.Submitted = start.Add(-time.Duration(s.rng.Intn(900)+30) * time.Second)
		j.QueueWait = ptr(start.Sub(j.Submitted).Seconds())
		j.Lines = 0
		j.LiveRate = 2 + s.rng.Float64()*3
		j.Kind = "normal"
		addJob(j)
	}
	for i, wi := range []int{0, 0, 0, 1, 1, 2, 4, 5, 5} {
		j := newJob(hexid())
		if wi == 5 {
			j.GPU, j.Type = false, "cpu"
		}
		if wi == 0 && i == 0 {
			j.ID, j.Name, j.GPU, j.Type = "job-livetail", "live-tail-demo-0001", true, "gpu"
		}
		run(j, s.workers[wi], 0.1+s.rng.Float64()*0.8, []string{"running", "running", "running", "staging", "stopping"}[i%5])
		if j.ID == "job-livetail" {
			j.TotalSeconds = 36000
			j.Progress = ptr(0.37)
			j.LiveRate = 20
		}
		if i == 3 {
			j.Progress = nil // indeterminate
		}
	}
	// paused
	for i := 0; i < 3; i++ {
		j := newJob(hexid())
		run(j, s.workers[1], 0.3, "paused")
		j.Status = "paused"
		j.LiveRate = 0
		j.Lines = 300
	}
	// queued
	reasons := []string{
		"waiting for a gpu slot: gpu-box-01 has 2/2 gpus busy",
		"waiting for 8 cpu slots: best candidate mac-studio-02 has 5 free",
		"no online worker has a discrete gpu with 24 GiB; offline: edge-04",
		"7 higher-priority jobs are ahead in the queue",
		"fair-share: submitter has used 42% of the last hour's capacity",
		"requires label zone=lab-c; no online worker matches",
	}
	for i := 0; i < 137; i++ {
		j := newJob(hexid())
		j.Status, j.Phase, j.Submitted = "queued", "queued", now.Add(-time.Duration(s.rng.Intn(7200)+30)*time.Second)
		j.QueueReason = reasons[s.rng.Intn(len(reasons))]
		j.Lines = 0
		addJob(j)
	}
	// special jobs
	big := newJob("job-biglog0")
	big.Name = "huge-log-200k"
	finish(big, s.workers[0], 12*time.Minute)
	big.Status, big.Phase, big.ExitCode, big.Reason, big.Error = "succeeded", "done", ptr(0), nil, nil
	big.Lines, big.Kind = 200000, "normal"
	addJob(big)
	x := newJob("job-xss0000")
	x.Name = `<img src=x onerror=alert(1)> xss-probe`
	finish(x, s.workers[0], 14*time.Minute)
	x.Status, x.Phase, x.ExitCode, x.Reason, x.Error = "succeeded", "done", ptr(0), nil, nil
	x.Lines, x.Kind = 400, "xss"
	addJob(x)
	np := newJob("job-nopreview")
	finish(np, s.workers[5], 20*time.Minute)
	np.Name, np.NoPreview = "cpu-only-no-preview", "this job type has no wasm package"
	addJob(np)
	s.nextJob = 1000
	s.recompute(now)
}

func (s *State) recompute(now time.Time) {}

// ---------------------------------------------------------------- serialization

func (s *State) worker(id string) *Worker {
	for _, w := range s.workers {
		if w.ID == id {
			return w
		}
	}
	return nil
}

func (s *State) queuePositions() map[string]int {
	var q []*Job
	for _, j := range s.jobs {
		if j.Status == "queued" {
			q = append(q, j)
		}
	}
	sort.SliceStable(q, func(a, b int) bool {
		if q[a].Priority != q[b].Priority {
			return q[a].Priority > q[b].Priority
		}
		return q[a].Submitted.Before(q[b].Submitted)
	})
	m := map[string]int{}
	for i, j := range q {
		m[j.ID] = i + 1
	}
	return m
}

func (j *Job) row(s *State, now time.Time, pos map[string]int) map[string]any {
	r := map[string]any{"id": j.ID, "name": j.Name, "package": j.Package, "type": j.Type, "status": j.Status, "phase": j.Phase,
		"attempt": j.Attempt, "priority": j.Priority, "queue_position": nil, "queue_reason": nil,
		"submitted_at": rfc(j.Submitted), "started_at": rfcp(j.Started), "ended_at": rfcp(j.Ended), "queue_wait_s": nil, "duration_s": nil,
		"worker": nil, "exit_code": nil, "reason": nil, "error": nil, "cpu_slots": j.CPUSlots, "gpu": j.GPU, "input_bytes": j.InBytes,
		"output_bytes": nil, "progress": nil, "eta": nil, "checkpoints": j.Checkpoints, "migrations": j.Migrations}
	if j.QueueWait != nil {
		r["queue_wait_s"] = *j.QueueWait
	}
	switch j.Status {
	case "queued":
		p := pos[j.ID]
		r["queue_position"] = p
		r["queue_reason"] = j.QueueReason
		r["queue_wait_s"] = now.Sub(j.Submitted).Seconds()
		r["eta"] = map[string]any{"remaining_s": nil, "start_in_s": float64(p) * 95.5, "basis": "median of last 50 jobs of this type", "confidence": []string{"low", "medium", "high"}[p%3]}
	case "running", "paused":
		r["duration_s"] = now.Sub(*j.Started).Seconds()
		if j.Progress != nil {
			r["progress"] = *j.Progress
			rem := (1 - *j.Progress) * j.TotalSeconds
			r["eta"] = map[string]any{"remaining_s": rem, "start_in_s": nil, "basis": "progress rate", "confidence": "medium"}
		}
		r["output_bytes"] = int64(0)
	default:
		r["duration_s"] = j.Duration
		r["output_bytes"] = j.OutBytes
		r["exit_code"] = j.ExitCode
		r["reason"] = j.Reason
		r["error"] = j.Error
	}
	if j.WorkerID != "" {
		if w := s.worker(j.WorkerID); w != nil {
			r["worker"] = map[string]any{"id": w.ID, "name": w.Name}
		}
	}
	return r
}

func (w *Worker) obj(s *State, now time.Time) map[string]any {
	cpuUsed, gpuUsed := 0, 0
	cur := []map[string]any{}
	for _, j := range s.jobs {
		if j.WorkerID == w.ID && (j.Status == "running" || j.Status == "paused") {
			cpuUsed += j.CPUSlots
			if j.GPU {
				gpuUsed++
			}
			var prog any
			var eta any
			if j.Progress != nil {
				prog = *j.Progress
				eta = (1 - *j.Progress) * j.TotalSeconds
			}
			cur = append(cur, map[string]any{"job_id": j.ID, "name": j.Name, "phase": j.Phase, "started_at": rfcp(j.Started), "progress": prog, "eta_s": eta})
		}
	}
	if w.State == "offline" {
		cpuUsed, gpuUsed = 0, 0
	}
	realGPUs := 0
	for _, g := range w.GPUs {
		if g["type"] != "cpu" && g["type"] != "unknown" {
			realGPUs++
		}
	}
	if len(w.GPUs) > 0 && realGPUs == 0 {
		realGPUs = len(w.GPUs)
	}
	o := map[string]any{"id": w.ID, "name": w.Name, "state": w.State, "last_seen": rfc(w.LastSeen), "connected_since": rfcp(w.ConnectedSince),
		"version": w.Version, "os": w.OS, "arch": w.Arch,
		"caps":   map[string]any{"cpu_slots": w.CPUSlots, "gpus": w.GPUs, "mem_bytes": w.MemBytes, "labels": w.Labels},
		"slots":  map[string]any{"cpu_used": cpuUsed, "cpu_total": w.CPUSlots, "gpu_used": gpuUsed, "gpu_total": realGPUs},
		"health": w.Health, "totals": map[string]any{"succeeded": w.Succeeded, "failed": w.Failed, "canceled": w.Canceled}, "current": cur}
	return o
}

func (s *State) summary(now time.Time) map[string]any {
	c := map[string]int{"queued": 0, "running": 0, "paused": 0, "succeeded": 0, "failed": 0, "canceled": 0}
	for _, j := range s.jobs {
		c[j.Status]++
	}
	wc := map[string]int{"total": len(s.workers), "online": 0, "offline": 0, "draining": 0}
	for _, w := range s.workers {
		wc[w.State]++
	}
	return map[string]any{"server": map[string]any{"version": "v0.14.2-fixture", "started_at": rfc(s.started), "uptime_s": now.Sub(s.started).Seconds(), "store": "sqlite"},
		"now": rfc(now), "counts": c, "workers": wc}
}

// ---------------------------------------------------------------- log generation

var xssLines = []string{
	`<img src=x onerror=alert(1)>`, `<script>alert("xss")</script>`, `</pre><h1 id="injected">INJECTED HEADING</h1>`,
	`<svg onload=alert(1)>`, `"><iframe src="javascript:alert(1)"></iframe>`, `&lt;b&gt;entity&lt;/b&gt; &amp; <b>bold?</b>`,
	`<a href="javascript:alert(1)">click me</a>`, `{{constructor.constructor('alert(1)')()}} ${7*7} %s %n`,
}

var normalMsgs = []string{"dispatch kernel step=%d groups=%dx%dx1", "uploaded buffer %d bytes (%d KiB)", "heartbeat step=%d total=%d",
	"checkpoint skipped: not enabled", "shader compiled in %d ms", "reading input tile %d of 4096", "synchronizing queue depth=%d",
	"frame %d rendered samples=%d", "residual=%d.%03d e-6 iteration=%d", "writing /out/part-%d.bin"}

func hash(id string, seq int) uint32 {
	h := fnv.New32a()
	h.Write([]byte(id))
	var b [8]byte
	for i := 0; i < 8; i++ {
		b[i] = byte(seq >> (8 * i))
	}
	h.Write(b[:])
	return h.Sum32()
}

func (j *Job) logLine(seq int) map[string]any {
	h := hash(j.ID, seq)
	stream := "stdout"
	level := "info"
	switch h % 17 {
	case 0, 1:
		stream = "stderr"
		level = "warn"
	case 2:
		stream = "log"
		level = "debug"
	case 3:
		stream = "event"
	}
	var base time.Time
	if j.Started != nil {
		base = *j.Started
	} else {
		base = j.Submitted
	}
	ts := base.Add(time.Duration(seq) * 120 * time.Millisecond)
	if j.LiveRate > 0 {
		ts = base.Add(time.Duration(float64(seq) / j.LiveRate * float64(time.Second)))
	}
	text := ""
	switch {
	case seq == 0:
		text, stream, level = "job started attempt=1 package="+j.Package, "event", "info"
	case seq%997 == 0:
		text = "long line: " + strings.Repeat("0123456789abcdef ", 190)
	case seq%211 == 0:
		text = "unicode: 日本語のログ 你好，世界 😀 emoji 🚀 عربى עברית café naïve — ‘quotes’"
	case seq%137 == 0:
		text = "\x1b[31merror:\x1b[0m \x1b[1;33mcolored\x1b[0m output with ANSI codes seq=" + strconv.Itoa(seq)
	case seq%89 == 0 || (j.Kind == "xss" && seq%3 == 0):
		text = xssLines[int(h/7)%len(xssLines)]
	case seq%503 == 0:
		text, stream, level = "ERROR: gpu validation failed: buffer 7 out of range (needle-in-haystack)", "stderr", "error"
	case seq%400 == 0:
		text = "\ttabbed\tcolumns\there   multiple   spaces   preserved"
	default:
		m := normalMsgs[int(h>>3)%len(normalMsgs)]
		n := strings.Count(m, "%")
		args := make([]any, n)
		for i := range args {
			args[i] = int(h>>uint(i*3))%4096 + seq%100
		}
		text = fmt.Sprintf(m, args...)
		if j.Kind == "warnings" && h%5 == 0 {
			text, stream, level = "warning: slow dispatch took "+strconv.Itoa(int(h%900)+100)+" ms", "stderr", "warn"
		}
		if j.Kind == "errors" && h%9 == 0 {
			text, stream, level = "error: retrying after transient failure code="+strconv.Itoa(int(h%50)), "stderr", "error"
		}
	}
	return map[string]any{"seq": seq, "ts": ts.UTC().Format("2006-01-02T15:04:05.000Z"), "stream": stream, "level": level, "text": text}
}

func (j *Job) totalLines(now time.Time) int {
	if j.Status == "running" && j.Started != nil {
		return 30 + int(now.Sub(*j.Started).Seconds()*j.LiveRate)
	}
	if j.Status == "queued" {
		return 0
	}
	return j.Lines
}

// ---------------------------------------------------------------- HTTP

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func apiErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": msg}})
}

func page[T any](items []T, r *http.Request) (out []T, next any, total int) {
	total = len(items)
	limit := 50
	if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && v > 0 {
		limit = v
	}
	if limit > 500 {
		limit = 500
	}
	off := 0
	if c := r.URL.Query().Get("cursor"); c != "" {
		b, err := base64.RawURLEncoding.DecodeString(c)
		if err == nil {
			off, _ = strconv.Atoi(strings.TrimPrefix(string(b), "o:"))
		}
	}
	if off > len(items) {
		off = len(items)
	}
	end := off + limit
	if end >= len(items) {
		end = len(items)
	} else {
		next = base64.RawURLEncoding.EncodeToString([]byte("o:" + strconv.Itoa(end)))
	}
	return items[off:end], next, total
}

func csvSet(v string) map[string]bool {
	m := map[string]bool{}
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			m[p] = true
		}
	}
	return m
}

func (s *State) filterJobs(r *http.Request, base func(*Job) bool, defStates map[string]bool) []*Job {
	q := r.URL.Query()
	stat := csvSet(q.Get("status"))
	if len(stat) == 0 {
		stat = csvSet(q.Get("state"))
	}
	if len(stat) == 0 {
		stat = defStates
	}
	typ := q.Get("type")
	text := strings.ToLower(q.Get("q"))
	var out []*Job
	for _, j := range s.jobs {
		if base != nil && !base(j) {
			continue
		}
		if len(stat) > 0 && !stat[j.Status] {
			continue
		}
		if typ != "" && j.Type != typ {
			continue
		}
		if text != "" && !strings.Contains(strings.ToLower(j.Name+" "+j.Package+" "+j.ID), text) {
			continue
		}
		out = append(out, j)
	}
	return out
}

func (s *State) sortJobs(js []*Job, sortKey string, pos map[string]int, defaultFn func(a, b *Job) bool) {
	desc := strings.HasPrefix(sortKey, "-")
	key := strings.TrimPrefix(sortKey, "-")
	wname := func(j *Job) string {
		if w := s.worker(j.WorkerID); w != nil {
			return w.Name
		}
		return ""
	}
	var less func(a, b *Job) bool
	switch key {
	case "name":
		less = func(a, b *Job) bool { return a.Name < b.Name }
	case "status":
		less = func(a, b *Job) bool { return a.Status < b.Status }
	case "priority":
		less = func(a, b *Job) bool { return a.Priority < b.Priority }
	case "worker":
		less = func(a, b *Job) bool { return wname(a) < wname(b) }
	case "submitted":
		less = func(a, b *Job) bool { return a.Submitted.Before(b.Submitted) }
	case "type":
		less = func(a, b *Job) bool { return a.Type < b.Type }
	case "position":
		less = func(a, b *Job) bool { return pos[a.ID] < pos[b.ID] }
	case "duration":
		less = func(a, b *Job) bool { return a.Duration < b.Duration }
	case "started":
		less = func(a, b *Job) bool {
			at, bt := a.Submitted, b.Submitted
			if a.Started != nil {
				at = *a.Started
			}
			if b.Started != nil {
				bt = *b.Started
			}
			return at.Before(bt)
		}
	default:
		less = defaultFn
		desc = false
	}
	sort.SliceStable(js, func(a, b int) bool {
		if desc {
			return less(js[b], js[a])
		}
		return less(js[a], js[b])
	})
}

func (s *State) handleAPI(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/v1")
	now := time.Now().UTC()
	if path == "/stream" {
		s.handleStream(w, r)
		return
	}
	if strings.HasSuffix(path, "/log/stream") {
		s.handleLogStream(w, r, strings.TrimSuffix(strings.TrimPrefix(path, "/jobs/"), "/log/stream"))
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	pos := s.queuePositions()
	switch {
	case path == "/summary":
		writeJSON(w, 200, s.summary(now))
	case path == "/workers":
		items := []any{}
		for _, wk := range s.workers {
			items = append(items, wk.obj(s, now))
		}
		writeJSON(w, 200, map[string]any{"items": items})
	case strings.HasPrefix(path, "/workers/"):
		rest := strings.TrimPrefix(path, "/workers/")
		id, sub, _ := strings.Cut(rest, "/")
		wk := s.worker(id)
		if wk == nil {
			apiErr(w, 404, "not_found", "no such worker: "+id)
			return
		}
		if sub == "" {
			o := wk.obj(s, now)
			o["recent_events"] = wk.Events
			writeJSON(w, 200, o)
			return
		}
		if sub == "jobs" {
			js := s.filterJobs(r, func(j *Job) bool { return j.WorkerID == wk.ID }, nil)
			s.sortJobs(js, r.URL.Query().Get("sort"), pos, func(a, b *Job) bool {
				at, bt := a.Submitted, b.Submitted
				if a.Started != nil {
					at = *a.Started
				}
				if b.Started != nil {
					bt = *b.Started
				}
				return at.After(bt)
			})
			pg, next, total := page(js, r)
			items := []any{}
			for _, j := range pg {
				items = append(items, j.row(s, now, pos))
			}
			writeJSON(w, 200, map[string]any{"items": items, "next_cursor": next, "total": total})
			return
		}
		apiErr(w, 404, "not_found", "unknown path")
	case path == "/jobs":
		js := s.filterJobs(r, nil, map[string]bool{"queued": true, "running": true, "paused": true})
		rank := func(j *Job) int {
			switch j.Status {
			case "running":
				return 0
			case "paused":
				return 1
			}
			return 2
		}
		s.sortJobs(js, r.URL.Query().Get("sort"), pos, func(a, b *Job) bool {
			if rank(a) != rank(b) {
				return rank(a) < rank(b)
			}
			if pos[a.ID] != pos[b.ID] {
				return pos[a.ID] < pos[b.ID]
			}
			return a.Started != nil && b.Started != nil && a.Started.Before(*b.Started)
		})
		pg, next, total := page(js, r)
		items := []any{}
		for _, j := range pg {
			items = append(items, j.row(s, now, pos))
		}
		writeJSON(w, 200, map[string]any{"items": items, "next_cursor": next, "total": total})
	case strings.HasPrefix(path, "/jobs/"):
		rest := strings.TrimPrefix(path, "/jobs/")
		id, sub, _ := strings.Cut(rest, "/")
		j := s.byID[id]
		if j == nil {
			apiErr(w, 404, "not_found", "no such job: "+id)
			return
		}
		switch sub {
		case "":
			s.jobDetail(w, j, now, pos)
		case "log":
			s.jobLog(w, r, j, now)
		case "preview":
			if j.NoPreview != "" {
				apiErr(w, 409, "preview_unavailable", j.NoPreview)
				return
			}
			sum := sha256.Sum256([]byte(j.ID))
			writeJSON(w, 200, map[string]any{"package": map[string]any{"url": "/blobs/sha256-" + hex.EncodeToString(sum[:]), "size": 123456, "sha256": hex.EncodeToString(sum[:])},
				"inputs": []any{}, "args": []string{}, "params": map[string]any{}, "limits": map[string]any{"max_memory_pages": 4096}, "abi_version": 1, "notes": []string{}})
		default:
			apiErr(w, 404, "not_found", "unknown path")
		}
	default:
		apiErr(w, 404, "not_found", "unknown endpoint")
	}
}

func (s *State) jobDetail(w http.ResponseWriter, j *Job, now time.Time, pos map[string]int) {
	row := j.row(s, now, pos)
	attempts := []any{}
	wk := row["worker"]
	if j.Started != nil {
		attempts = append(attempts, map[string]any{"attempt": 1, "worker": wname(wk), "worker_id": wid(wk), "started_at": rfcp(j.Started), "ended_at": rfcp(j.Ended), "reason": j.Reason, "resumed_from_checkpoint": false, "exit_code": j.ExitCode})
		if j.Checkpoints > 0 {
			attempts[0].(map[string]any)["ended_at"] = rfc(j.Started.Add(time.Duration(j.Duration/2) * time.Second))
			attempts[0].(map[string]any)["reason"] = "worker drained; migrated"
			attempts[0].(map[string]any)["exit_code"] = nil
			attempts = append(attempts, map[string]any{"attempt": 2, "worker": wk, "started_at": rfc(j.Started.Add(time.Duration(j.Duration/2+5) * time.Second)), "ended_at": rfcp(j.Ended), "reason": j.Reason, "resumed_from_checkpoint": true, "exit_code": j.ExitCode})
			row["attempt"] = 2
			row["migrations"] = 1
		}
	}
	events := []any{map[string]any{"ts": rfc(j.Submitted), "type": "submitted", "text": "job submitted by user fixture@example.test"}}
	if j.Started != nil {
		events = append(events, map[string]any{"ts": rfc(j.Started.Add(-2 * time.Second)), "type": "scheduled", "text": "scheduled on worker " + fmt.Sprint(wk.(map[string]any)["name"])},
			map[string]any{"ts": rfc(*j.Started), "type": "started", "text": "guest started"})
	}
	if j.Ended != nil {
		events = append(events, map[string]any{"ts": rfc(*j.Ended), "type": j.Status, "text": "job " + j.Status + ": " + fmt.Sprint(valOr(j.Reason, "exit 0"))})
	}
	m := map[string]any{"gpu_seconds": j.Duration * 0.8, "dispatches": int(j.Duration) * 40, "bytes_uploaded": j.InBytes, "bytes_downloaded": j.OutBytes, "peak_memory_bytes": j.InBytes * 3}
	spec := map[string]any{"args": []string{"--steps", "2000", "--tile", "64"}, "params": map[string]any{"seed": 7, "quality": "high"},
		"inputs": []any{map[string]any{"path": "/in/scene.bin", "size": j.InBytes, "source": "upload"}, map[string]any{"path": "/in/params.json", "size": 412, "source": "inline"}},
		"limits": map[string]any{"max_memory_pages": 4096, "wall_clock_s": 7200, "heartbeat_s": 60}, "requirements": map[string]any{"gpu": j.GPU, "cpu_slots": j.CPUSlots}}
	pv := map[string]any{"available": j.NoPreview == "", "reason": nil}
	if j.NoPreview != "" {
		pv["reason"] = j.NoPreview
	}
	writeJSON(w, 200, map[string]any{"job": row, "spec": spec, "attempts": attempts, "metrics": m, "events": events, "preview": pv})
}

func valOr(p *string, d string) string {
	if p == nil {
		return d
	}
	return *p
}

func (s *State) jobLog(w http.ResponseWriter, r *http.Request, j *Job, now time.Time) {
	q := r.URL.Query()
	from, _ := strconv.Atoi(q.Get("from"))
	limit := 1000
	if v, err := strconv.Atoi(q.Get("limit")); err == nil && v > 0 {
		limit = v
	}
	if limit > 5000 {
		limit = 5000
	}
	text := q.Get("q")
	streams := csvSet(q.Get("stream"))
	var re *regexp.Regexp
	if q.Get("regex") == "1" && text != "" {
		var err error
		re, err = regexp.Compile("(?i)" + text)
		if err != nil {
			apiErr(w, 400, "bad_regex", err.Error())
			return
		}
	}
	total := j.totalLines(now)
	lines := []map[string]any{}
	seq := from
	for ; seq < total && len(lines) < limit; seq++ {
		l := j.logLine(seq)
		if len(streams) > 0 && !streams[l["stream"].(string)] {
			continue
		}
		if text != "" {
			t := l["text"].(string)
			if re != nil {
				if !re.MatchString(t) {
					continue
				}
			} else if !strings.Contains(strings.ToLower(t), strings.ToLower(text)) {
				continue
			}
		}
		lines = append(lines, l)
	}
	writeJSON(w, 200, map[string]any{"lines": lines, "next_seq": seq, "truncated": seq < total, "total_lines": total})
}

// ---------------------------------------------------------------- SSE

func sseHeaders(w http.ResponseWriter) http.Flusher {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	fl, _ := w.(http.Flusher)
	return fl
}

func (s *State) handleStream(w http.ResponseWriter, r *http.Request) {
	fl := sseHeaders(w)
	ch := make(chan sseMsg, 256)
	s.mu.Lock()
	s.subs[ch] = struct{}{}
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.subs, ch); s.mu.Unlock() }()
	fmt.Fprint(w, "retry: 3000\n\n")
	fl.Flush()
	hb := time.NewTicker(15 * time.Second)
	defer hb.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case m := <-ch:
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", m.event, m.data)
			fl.Flush()
		case <-hb.C:
			fmt.Fprint(w, ": heartbeat\n\n")
			fl.Flush()
		}
	}
}

func (s *State) publish(event string, v any) {
	b, _ := json.Marshal(v)
	for ch := range s.subs {
		select {
		case ch <- sseMsg{event, b}:
		default:
		}
	}
}

func (s *State) handleLogStream(w http.ResponseWriter, r *http.Request, id string) {
	s.mu.Lock()
	j := s.byID[id]
	s.mu.Unlock()
	if j == nil {
		apiErr(w, 404, "not_found", "no such job")
		return
	}
	fl := sseHeaders(w)
	fmt.Fprint(w, "retry: 3000\n\n")
	s.mu.Lock()
	next := j.totalLines(time.Now())
	s.mu.Unlock()
	if v, err := strconv.Atoi(r.URL.Query().Get("from")); err == nil {
		next = v
	}
	tk := time.NewTicker(250 * time.Millisecond)
	defer tk.Stop()
	for {
		s.mu.Lock()
		total := j.totalLines(time.Now())
		running := j.Status == "running"
		s.mu.Unlock()
		for ; next < total; next++ {
			b, _ := json.Marshal(j.logLine(next))
			fmt.Fprintf(w, "event: line\ndata: %s\n\n", b)
		}
		fl.Flush()
		if !running {
			fmt.Fprint(w, "event: end\ndata: {}\n\n")
			fl.Flush()
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-tk.C:
		}
	}
}

// ---------------------------------------------------------------- mutation loop

func (s *State) tick() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	changedJobs := map[string]*Job{}
	changedWorkers := map[string]bool{}
	pos := s.queuePositions()
	for _, j := range s.jobs {
		if j.Status != "running" || j.Progress == nil || j.ID == "job-livetail" {
			continue
		}
		*j.Progress += 1.5 / j.TotalSeconds * (0.5 + s.rng.Float64())
		changedJobs[j.ID] = j
		if *j.Progress >= 1 {
			j.Status, j.Phase = "succeeded", "done"
			j.ExitCode = ptr(0)
			w := s.worker(j.WorkerID)
			w.Succeeded++
			if s.rng.Intn(6) == 0 {
				j.Status, j.ExitCode, j.Reason = "failed", ptr(1), ptr("gpu_error")
				j.Error = ptr("job failed: gpu_error (device lost)")
				w.Succeeded--
				w.Failed++
			}
			j.Progress = nil
			end := now
			j.Ended = &end
			j.Duration = now.Sub(*j.Started).Seconds()
			j.OutBytes = int64(s.rng.Intn(400)+1) << 18
			j.Lines = j.totalLines(now.Add(-time.Second))
			j.Lines = 30 + int(j.Duration*j.LiveRate)
			changedWorkers[w.ID] = true
		}
	}
	// promote queued jobs to idle capacity
	pos = s.queuePositions()
	for id, p := range pos {
		_ = id
		_ = p
	}
	for _, j := range s.jobs {
		if j.Status != "queued" || pos[j.ID] > 3 {
			continue
		}
		for _, w := range s.workers {
			if w.State != "online" {
				continue
			}
			o := w.obj(s, now)
			sl := o["slots"].(map[string]any)
			if sl["cpu_used"].(int)+j.CPUSlots <= sl["cpu_total"].(int) && (!j.GPU || sl["gpu_used"].(int) < sl["gpu_total"].(int)) {
				start := now
				j.Status, j.Phase, j.WorkerID, j.Started = "running", "staging", w.ID, &start
				j.TotalSeconds = float64(s.rng.Intn(300) + 120)
				j.Progress = ptr(0.0)
				j.LiveRate = 3
				qw := now.Sub(j.Submitted).Seconds()
				j.QueueWait = &qw
				changedJobs[j.ID] = j
				changedWorkers[w.ID] = true
				break
			}
		}
	}
	for _, j := range s.jobs {
		if j.Status == "running" && j.Phase == "staging" && j.Progress != nil && *j.Progress > 0.05 {
			j.Phase = "running"
		}
	}
	// new submission now and then
	s.nextJob++
	if s.nextJob%4 == 0 {
		j := &Job{ID: fmt.Sprintf("job-%08x", s.rng.Uint32()), Name: fmt.Sprintf("%s-%04d", jobNames[s.rng.Intn(len(jobNames))], s.rng.Intn(9999)), Type: "gpu", GPU: true,
			CPUSlots: 2, Attempt: 1, Status: "queued", Phase: "queued", Submitted: now, InBytes: 50 << 20, QueueReason: "waiting for a gpu slot: all gpus busy", Kind: "normal"}
		j.Package = "live-v1.tar"
		s.jobs = append(s.jobs, j)
		s.byID[j.ID] = j
		changedJobs[j.ID] = j
	}
	// health flips
	if s.nextJob%7 == 0 {
		w := s.workers[s.rng.Intn(3)]
		cur := w.Health["status"].(string)
		next := map[string]string{"ok": "warn", "warn": "ok", "critical": "critical"}[cur]
		if next != cur {
			w.Health["status"] = next
			if next == "warn" {
				w.Health["reasons"] = []string{"load 13.0 > 12 cores"}
			} else {
				w.Health["reasons"] = []string{}
			}
			changedWorkers[w.ID] = true
		}
	}
	// jitter numbers
	for _, w := range s.workers {
		if w.State == "online" || w.State == "draining" {
			w.Health["load1"] = float64(w.CPUSlots)*0.4 + s.rng.Float64()*3
			w.Health["load5"] = float64(w.CPUSlots) * 0.4
			w.Health["mem_used_bytes"] = w.MemBytes/3 + int64(s.rng.Intn(1<<28))
			if w.Name == "cpu-farm-03" {
				w.Health["mem_used_bytes"] = w.MemBytes * 97 / 100
			}
			if w.Name == "mac-studio-02" {
				w.Health["disk_free_bytes"] = int64(90) << 30
			}
			w.Health["sampled_at"] = rfc(now)
			w.LastSeen = now
			changedWorkers[w.ID] = true
		}
	}
	pos = s.queuePositions()
	for _, j := range changedJobs {
		s.publish("job", j.row(s, now, pos))
	}
	for id := range changedWorkers {
		s.publish("worker", s.worker(id).obj(s, now))
	}
	s.publish("summary", s.summary(now))
}

// ---------------------------------------------------------------- auth, static, main

type limiter struct {
	mu    sync.Mutex
	fails []time.Time
}

var lim limiter

func (l *limiter) blocked() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	cut := time.Now().Add(-time.Minute)
	n := l.fails[:0]
	for _, t := range l.fails {
		if t.After(cut) {
			n = append(n, t)
		}
	}
	l.fails = n
	return len(n) >= 8
}

func main() {
	addr := flag.String("addr", "127.0.0.1:8099", "listen address")
	uiDir := flag.String("ui", "", "directory with the UI files (default: auto-detect internal/web/ui)")
	needAuth := flag.Bool("auth", false, "require login with the fixture token (\""+fixtureToken+"\")")
	stub := flag.Bool("stub-preview", true, "serve test/stub-player.js at /preview/player.js when ui/preview/player.js does not exist")
	tickEvery := flag.Duration("tick", 1500*time.Millisecond, "state mutation period")
	flag.Parse()
	if *uiDir == "" {
		for _, c := range []string{"internal/web/ui", "../..", "../../.."} {
			if _, err := os.Stat(filepath.Join(c, "index.html")); err == nil {
				*uiDir = c
				break
			}
		}
		if *uiDir == "" {
			*uiDir = "internal/web/ui"
		}
	}
	st.init()
	go func() {
		for range time.Tick(*tickEvery) {
			st.tick()
		}
	}()
	mux := http.NewServeMux()
	cookieName := "gpurun_session"
	authed := func(r *http.Request) bool {
		if !*needAuth {
			return true
		}
		c, err := r.Cookie(cookieName)
		return err == nil && c.Value == "ok-fixture-session"
	}
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") })
	mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			apiErr(w, 405, "method_not_allowed", "POST a JSON body {\"token\": ...}")
			return
		}
		if lim.blocked() {
			apiErr(w, 429, "rate_limited", "too many failed logins; wait a minute")
			return
		}
		var body struct{ Token string }
		ct := r.Header.Get("Content-Type")
		if strings.Contains(ct, "json") {
			var raw map[string]string
			json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&raw)
			body.Token = raw["token"]
		} else {
			r.ParseForm()
			body.Token = r.PostFormValue("token")
		}
		if body.Token != fixtureToken {
			lim.mu.Lock()
			lim.fails = append(lim.fails, time.Now())
			lim.mu.Unlock()
			apiErr(w, 401, "unauthenticated", "invalid token")
			return
		}
		http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "ok-fixture-session", Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: 12 * 3600})
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/logout", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: -1})
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/v1/session", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"authenticated":%v,"auth_required":%v,"role":"view","expires_at":null}`, authed(r), *needAuth)
	})
	mux.HandleFunc("/api/v1/", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			apiErr(w, 401, "unauthenticated", "login required")
			return
		}
		if r.Method != http.MethodGet {
			apiErr(w, 405, "method_not_allowed", "read-only API")
			return
		}
		st.handleAPI(w, r)
	})
	mux.HandleFunc("/preview/player.js", func(w http.ResponseWriter, r *http.Request) {
		// The fixture's jobs have no real packages: serve the stub player unless -stub-preview=false (then the real runtime,
		// which only makes sense against a real server).
		if *stub {
			w.Header().Set("Content-Type", "text/javascript")
			http.ServeFile(w, r, filepath.Join(*uiDir, "test", "stub-player.js"))
			return
		}
		if real := filepath.Join(*uiDir, "preview", "player.js"); fileExists(real) {
			http.ServeFile(w, r, real)
			return
		}
		http.NotFound(w, r)
	})
	mux.Handle("/", http.FileServer(http.Dir(*uiDir)))
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Cross-Origin-Opener-Policy", "same-origin")
		hd.Set("Cross-Origin-Embedder-Policy", "require-corp")
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Referrer-Policy", "no-referrer")
		hd.Set("Content-Security-Policy", csp)
		if !strings.HasPrefix(r.URL.Path, "/api/") {
			hd.Set("Cache-Control", "no-cache")
		}
		mux.ServeHTTP(w, r)
	})
	log.Printf("fixture server on http://%s (ui=%s auth=%v token=%s)", *addr, *uiDir, *needAuth, fixtureToken)
	log.Fatal(http.ListenAndServe(*addr, h))
}

// attempts[].worker is the worker name and worker_id its id (WEB.md, as built by the real server).
func wname(wk any) any {
	if m, ok := wk.(map[string]any); ok {
		return m["name"]
	}
	return nil
}
func wid(wk any) any {
	if m, ok := wk.(map[string]any); ok {
		return m["id"]
	}
	return nil
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }
