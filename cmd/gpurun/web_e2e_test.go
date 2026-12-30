package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gpurun/internal/client"
	"gpurun/internal/gpu"
	"gpurun/internal/server"
	"gpurun/internal/web"
)

// webCPUGuest imports nothing from the gpu module: a CPU job. It prints on both streams, then sleeps.
const webCPUGuest = `package main

import (
	"fmt"
	"os"
	"strconv"
	"time"
)

func main() {
	fmt.Println("cpu guest says hi")
	fmt.Fprintln(os.Stderr, "cpu guest warns \x1b[33mloudly\x1b[0m")
	n, _ := strconv.Atoi(os.Args[len(os.Args)-1])
	time.Sleep(time.Duration(n) * time.Millisecond)
	fmt.Println("cpu guest done")
}
`

const e2eViewToken = "view-secret-token"

// startWebE2E is startE2E with the dashboard on a loopback port and a view token; no worker yet.
func startWebE2E(t *testing.T) (*e2eEnv, string) {
	t.Helper()
	if testing.Short() {
		t.Skip("e2e skipped in -short mode")
	}
	dir := t.TempDir()
	srv, err := server.New(server.Config{DataDir: filepath.Join(dir, "data"), WorkerToken: e2eWorkerToken, SubmitToken: e2eSubmitToken, ViewToken: e2eViewToken})
	if err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot listen on loopback: %v", err)
	}
	hlis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot listen on loopback: %v", err)
	}
	ws, err := web.New(web.Config{Server: srv, Tokens: srv.Tokens(), Addr: hlis.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); srv.Serve(ctx, lis) }()
	go func() { defer wg.Done(); ws.Serve(ctx, hlis) }()
	t.Cleanup(func() {
		cancel()
		wg.Wait()
		srv.Close()
	})
	env := &e2eEnv{srv: srv, addr: lis.Addr().String(), dir: dir}
	env.tokFile = writeFile(t, dir, "submit.token", e2eSubmitToken+"\n")
	return env, "http://" + hlis.Addr().String()
}

type apiGet struct {
	t    *testing.T
	base string
}

func (a apiGet) get(path string, hdr ...string) (*http.Response, []byte) {
	a.t.Helper()
	req, _ := http.NewRequest("GET", a.base+path, nil)
	req.Header.Set("Authorization", "Bearer "+e2eViewToken)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func (a apiGet) json(path string, v any) {
	a.t.Helper()
	resp, b := a.get(path)
	if resp.StatusCode != 200 {
		a.t.Fatalf("GET %s: %d %s", path, resp.StatusCode, b)
	}
	if err := json.Unmarshal(b, v); err != nil {
		a.t.Fatalf("GET %s: %v\n%s", path, err, b)
	}
}

type webRow struct {
	ID, Name, Package, Type, Status, Phase string
	QueuePosition                          *int    `json:"queue_position"`
	QueueReason                            *string `json:"queue_reason"`
	ExitCode                               *int    `json:"exit_code"`
	Reason                                 *string
	DurationS                              *float64 `json:"duration_s"`
	QueueWaitS                             *float64 `json:"queue_wait_s"`
	OutputBytes                            *uint64  `json:"output_bytes"`
	InputBytes                             uint64   `json:"input_bytes"`
	Worker                                 *struct{ ID, Name string }
	GPU                                    bool
	CPUSlots                               int `json:"cpu_slots"`
}

type webPage struct {
	Items      []webRow
	NextCursor *string `json:"next_cursor"`
	Total      *int
}

func ptrStr(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

func rowIDs(rows []webRow) []string {
	var out []string
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}

func TestE2EWebDashboard(t *testing.T) {
	gpuTar := guestPackage(t)
	cpuTar := slotGuestPackage(t, "webcpu", webCPUGuest)
	env, base := startWebE2E(t)
	api := apiGet{t, base}

	// two real workers: a CPU-only one and one with a (fake) GPU slot
	env.startWorkerSlots(t, "w-cpu", 2, func(c *client.Config) { c.NoGPU = true })
	env.startWorkerSlots(t, "w-gpu", 2, func(c *client.Config) { c.GPUs = &gpu.FakeProvider{N: 1} })

	// ---- workers: capacity, health telemetry from the real sampler ----
	type wk struct {
		ID, Name, State string
		Caps            struct {
			CPUSlots int `json:"cpu_slots"`
			GPUs     []struct{ Name, Type string }
		}
		Slots struct {
			CPUUsed  int `json:"cpu_used"`
			CPUTotal int `json:"cpu_total"`
			GPUUsed  int `json:"gpu_used"`
			GPUTotal int `json:"gpu_total"`
		}
		Health struct {
			Status        string
			Reasons       []string
			Load1         *float64
			MemTotalBytes *uint64  `json:"mem_total_bytes"`
			DiskTotal     *uint64  `json:"disk_total_bytes"`
			RSS           *uint64  `json:"process_rss_bytes"`
			UptimeS       *float64 `json:"uptime_s"`
			GPUOK         *bool    `json:"gpu_device_ok"`
		}
		Totals  struct{ Succeeded, Failed, Canceled int }
		Current []struct {
			JobID string `json:"job_id"`
			Name  string
			Phase string
		}
	}
	var ws struct{ Items []wk }
	waitUntil(t, 20*time.Second, "both workers online with health", func() bool {
		api.json("/api/v1/workers", &ws)
		return len(ws.Items) == 2 && ws.Items[0].Health.Status != "unknown" && ws.Items[1].Health.Status != "unknown"
	})
	byName := map[string]wk{}
	for _, w := range ws.Items {
		byName[w.Name] = w
	}
	cw, gw := byName["w-cpu"], byName["w-gpu"]
	if cw.State != "online" || cw.Slots.CPUTotal != 2 || cw.Slots.GPUTotal != 0 || len(cw.Caps.GPUs) != 0 || cw.Health.GPUOK != nil {
		t.Errorf("cpu worker: %+v", cw)
	}
	if gw.State != "online" || gw.Slots.CPUTotal != 2 || gw.Slots.GPUTotal != 1 || len(gw.Caps.GPUs) != 1 || gw.Caps.GPUs[0].Name != "Fake GPU 0" || gw.Health.GPUOK == nil || !*gw.Health.GPUOK {
		t.Errorf("gpu worker: %+v", gw)
	}
	for _, w := range ws.Items {
		h := w.Health
		if (h.Status != "ok" && h.Status != "warn" && h.Status != "critical") || h.Load1 == nil || h.MemTotalBytes == nil || h.DiskTotal == nil || h.RSS == nil || h.UptimeS == nil {
			t.Errorf("%s health from the real sampler: %+v", w.Name, h)
		}
		if h.Status != "ok" && len(h.Reasons) == 0 {
			t.Errorf("%s: status %s without reasons", w.Name, h.Status)
		}
	}

	// ---- jobs: cpu success (prints), gpu success (input+param+output), failure, cancel ----
	work := t.TempDir()
	greet := writeFile(t, work, "greeting.txt", "hello dashboard")
	cpuJob := env.submitJob(t, cpuTar, []string{"--name", "cpu-printer"}, "50")
	waitUntil(t, 60*time.Second, "cpu job to finish", func() bool { return env.status(t, cpuJob).String() == "SUCCEEDED" })
	okJob := env.submitJob(t, gpuTar, []string{"--name", "gpu-ok", "--input", "greeting.txt=" + greet, "--param", "who=web"}, "arg1")
	waitUntil(t, 60*time.Second, "gpu job to finish", func() bool { return env.status(t, okJob).String() == "SUCCEEDED" })
	failJob := env.submitJob(t, gpuTar, []string{"--name", "gpu-fail", "--input", "greeting.txt=" + greet}, "fail")
	waitUntil(t, 60*time.Second, "failing job to finish", func() bool { return env.status(t, failJob).String() == "FAILED" })

	// long job holds the only GPU slot; two more queue behind it; one is cancelled while running first
	sleepJob := env.submitJob(t, gpuTar, []string{"--name", "gpu-sleep", "--input", "greeting.txt=" + greet}, "sleep")
	waitUntil(t, 60*time.Second, "sleep job running", func() bool { return env.status(t, sleepJob).String() == "RUNNING" })
	q1 := env.submitJob(t, gpuTar, []string{"--name", "gpu-queued-1", "--input", "greeting.txt=" + greet}, "sleep")
	q2 := env.submitJob(t, gpuTar, []string{"--name", "gpu-queued-2", "--priority", "5", "--input", "greeting.txt=" + greet}, "sleep")

	// the SSE stream sees the live state change when the running job is cancelled
	req, _ := http.NewRequest("GET", base+"/api/v1/stream", nil)
	req.Header.Set("Authorization", "Bearer "+e2eViewToken)
	sresp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer sresp.Body.Close()
	events := make(chan [2]string, 256)
	go func() {
		sc := bufio.NewScanner(sresp.Body)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		var name string
		for sc.Scan() {
			l := sc.Text()
			if strings.HasPrefix(l, "event: ") {
				name = l[7:]
			} else if strings.HasPrefix(l, "data: ") {
				events <- [2]string{name, l[6:]}
			}
		}
		close(events)
	}()

	// ---- queue/running table: running first, then queued in scheduling order (priority 5 jumps ahead) ----
	var tbl webPage
	waitUntil(t, 20*time.Second, "queue table", func() bool {
		api.json("/api/v1/jobs", &tbl)
		return len(tbl.Items) == 3 && tbl.Items[2].QueuePosition != nil
	})
	if got, want := rowIDs(tbl.Items), []string{sleepJob, q2, q1}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("queue/running order: %v, want %v", got, want)
	}
	if r := tbl.Items[0]; r.Status != "running" || r.Type != "gpu" || r.Worker == nil || r.Worker.Name != "w-gpu" || r.QueuePosition != nil {
		t.Errorf("running row: %+v", r)
	}
	for i, r := range tbl.Items[1:] {
		if r.Status != "queued" || r.QueuePosition == nil || *r.QueuePosition != i+1 || r.QueueReason == nil || !strings.Contains(strings.ToLower(*r.QueueReason), "gpu") || r.Worker != nil {
			t.Errorf("queued row %d: %+v (reason %q)", i, r, ptrStr(r.QueueReason))
		}
	}
	if *tbl.Total != 3 {
		t.Errorf("total %d", *tbl.Total)
	}
	// the worker shows its current job and a full GPU slot
	api.json("/api/v1/workers", &ws)
	for _, w := range ws.Items {
		if w.Name == "w-gpu" && (len(w.Current) != 1 || w.Current[0].JobID != sleepJob || w.Current[0].Name != "gpu-sleep" || w.Slots.GPUUsed != 1) {
			t.Errorf("w-gpu while running: %+v", w)
		}
	}
	// page 2 of the table
	var pg1, pg2 webPage
	api.json("/api/v1/jobs?limit=2", &pg1)
	api.json("/api/v1/jobs?limit=2&cursor="+url.QueryEscape(*pg1.NextCursor), &pg2)
	if len(pg1.Items) != 2 || len(pg2.Items) != 1 || pg2.NextCursor != nil || pg2.Items[0].ID != q1 {
		t.Errorf("table paging: %v | %v", rowIDs(pg1.Items), rowIDs(pg2.Items))
	}

	// cancel the running one: the stream carries the change, the queue advances
	if code, _, se := env.cli(t, "jobs", "cancel", sleepJob); code != 0 {
		t.Fatalf("cancel: %d %s", code, se)
	}
	sawCanceled, sawQ2Running := false, false
	deadline := time.After(30 * time.Second)
	for !(sawCanceled && sawQ2Running) {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatal("stream closed")
			}
			if ev[0] != "job" {
				continue
			}
			var r webRow
			json.Unmarshal([]byte(ev[1]), &r)
			sawCanceled = sawCanceled || (r.ID == sleepJob && r.Status == "canceled")
			sawQ2Running = sawQ2Running || (r.ID == q2 && r.Status == "running")
		case <-deadline:
			t.Fatalf("live updates missing: canceled=%v q2 running=%v", sawCanceled, sawQ2Running)
		}
	}
	for _, id := range []string{q2, q1} {
		env.cli(t, "jobs", "cancel", id)
	}
	waitUntil(t, 30*time.Second, "all cancelled", func() bool {
		return env.status(t, q1).String() == "CANCELED" && env.status(t, q2).String() == "CANCELED"
	})

	// ---- worker history: filters and pagination, lifetime totals ----
	var hist webPage
	api.json("/api/v1/workers/w-gpu/jobs", &hist)
	if len(hist.Items) != 4 || *hist.Total != 4 {
		t.Fatalf("w-gpu history: %v total %v (a job cancelled while queued has no worker)", rowIDs(hist.Items), hist.Total)
	}
	var failed, cpuOnly, firstPage, secondPage, byName2 webPage
	api.json("/api/v1/workers/w-gpu/jobs?status=failed", &failed)
	if len(failed.Items) != 1 || failed.Items[0].ID != failJob || failed.Items[0].ExitCode == nil || *failed.Items[0].ExitCode != 3 || failed.Items[0].Reason == nil || *failed.Items[0].Reason != "guest_exit" {
		t.Errorf("failed filter: %+v", failed.Items)
	}
	api.json("/api/v1/workers/w-gpu/jobs?type=cpu", &cpuOnly)
	if len(cpuOnly.Items) != 0 {
		t.Errorf("cpu jobs on the gpu worker: %v", rowIDs(cpuOnly.Items))
	}
	var cpuHist webPage
	api.json("/api/v1/workers/w-cpu/jobs?type=cpu&status=succeeded", &cpuHist)
	if len(cpuHist.Items) != 1 || cpuHist.Items[0].ID != cpuJob || cpuHist.Items[0].Type != "cpu" || cpuHist.Items[0].DurationS == nil {
		t.Errorf("cpu history: %+v", cpuHist.Items)
	}
	api.json("/api/v1/workers/w-gpu/jobs?limit=3", &firstPage)
	api.json("/api/v1/workers/w-gpu/jobs?limit=3&cursor="+url.QueryEscape(*firstPage.NextCursor), &secondPage)
	if len(firstPage.Items) != 3 || len(secondPage.Items) != 1 || secondPage.NextCursor != nil {
		t.Errorf("history paging: %v | %v", rowIDs(firstPage.Items), rowIDs(secondPage.Items))
	}
	if strings.Join(append(rowIDs(firstPage.Items), rowIDs(secondPage.Items)...), ",") != strings.Join(rowIDs(hist.Items), ",") {
		t.Error("pages do not add up to the whole history")
	}
	api.json("/api/v1/workers/w-gpu/jobs?q=gpu-ok", &byName2)
	if len(byName2.Items) != 1 || byName2.Items[0].ID != okJob || byName2.Items[0].OutputBytes == nil || *byName2.Items[0].OutputBytes == 0 || byName2.Items[0].InputBytes != uint64(len("hello dashboard")) {
		t.Errorf("q filter: %+v", byName2.Items)
	}
	waitUntil(t, 10*time.Second, "totals", func() bool {
		api.json("/api/v1/workers", &ws)
		for _, w := range ws.Items {
			if w.Name == "w-gpu" {
				return w.Totals.Succeeded == 1 && w.Totals.Failed == 1 && w.Totals.Canceled == 2
			}
		}
		return false
	})
	for _, w := range ws.Items {
		if w.Name == "w-cpu" && w.Totals.Succeeded != 1 {
			t.Errorf("w-cpu totals: %+v", w.Totals)
		}
	}

	// ---- job detail, metrics, attempts ----
	var det struct {
		Job  webRow
		Spec struct {
			Args   []string
			Params map[string]string
			Inputs []struct {
				Path string
				Size *uint64
			}
		}
		Attempts []struct {
			Attempt  int
			Worker   string
			ExitCode *int `json:"exit_code"`
		}
		Events []struct {
			Seq        int
			Type, Text string
		}
		Metrics map[string]any
		Preview struct {
			Available bool
			Reason    *string
		}
	}
	api.json("/api/v1/jobs/"+okJob, &det)
	if det.Job.Status != "succeeded" || det.Job.Name != "gpu-ok" || det.Job.Worker == nil || det.Job.Worker.Name != "w-gpu" || strings.Join(det.Spec.Args, " ") != "arg1" ||
		det.Spec.Params["who"] != "web" || len(det.Spec.Inputs) != 1 || det.Spec.Inputs[0].Path != "greeting.txt" || *det.Spec.Inputs[0].Size != 15 {
		t.Errorf("detail: %+v", det)
	}
	if len(det.Attempts) != 1 || det.Attempts[0].Worker != "w-gpu" || det.Attempts[0].ExitCode == nil || *det.Attempts[0].ExitCode != 0 {
		t.Errorf("attempts: %+v", det.Attempts)
	}
	var types []string
	for _, e := range det.Events {
		types = append(types, e.Type)
	}
	for _, want := range []string{"job_state", "run_start", "input_source", "run_end"} {
		if !strings.Contains(strings.Join(types, ","), want) {
			t.Errorf("detail events lack %s: %v", want, types)
		}
	}
	if _, ok := det.Metrics["dispatches"]; !ok || det.Metrics["elapsed_s"] == nil || det.Metrics["peak_memory_bytes"] != nil {
		t.Errorf("metrics: %v", det.Metrics)
	}
	if !det.Preview.Available {
		t.Errorf("preview: %+v", det.Preview)
	}

	// ---- log lines of the jobs that print ----
	var lg struct {
		Lines []struct {
			Seq          uint64
			Stream, Text string
			Level        *string
		}
		NextSeq    uint64 `json:"next_seq"`
		TotalLines uint64 `json:"total_lines"`
	}
	api.json("/api/v1/jobs/"+okJob+"/log?stream=stdout,stderr", &lg)
	var txt []string
	for _, l := range lg.Lines {
		txt = append(txt, l.Stream+"|"+l.Text)
	}
	all := strings.Join(txt, "\n")
	if !strings.Contains(all, "stdout|hello from guest [arg1]") || !strings.Contains(all, "stderr|guest stderr line") {
		t.Errorf("gpu job log:\n%s", all)
	}
	api.json("/api/v1/jobs/"+cpuJob+"/log?stream=stdout,stderr", &lg)
	txt = nil
	for _, l := range lg.Lines {
		txt = append(txt, l.Stream+"|"+l.Text)
	}
	all = strings.Join(txt, "\n")
	if !strings.Contains(all, "stdout|cpu guest says hi") || !strings.Contains(all, "stderr|cpu guest warns loudly") || strings.Contains(all, "\x1b") || !strings.Contains(all, "stdout|cpu guest done") {
		t.Errorf("cpu job log (ANSI must be stripped):\n%s", all)
	}
	var grep struct{ Lines []struct{ Text string } }
	api.json("/api/v1/jobs/"+cpuJob+"/log?regex=1&q="+url.QueryEscape(`^cpu guest (says|done)`), &grep)
	if len(grep.Lines) != 2 {
		t.Errorf("regex grep: %+v", grep.Lines)
	}
	api.json("/api/v1/jobs/"+cpuJob+"/log?q=job_state&stream=event", &grep)
	if len(grep.Lines) < 3 {
		t.Errorf("event lines: %+v", grep.Lines)
	}

	// ---- preview and the Range download of the package blob ----
	var pv struct {
		Available bool
		Package   struct {
			URL    string
			Size   int64
			SHA256 string
		}
		Inputs []struct{ Path, URL string }
	}
	api.json("/api/v1/jobs/"+okJob+"/preview", &pv)
	if !pv.Available || len(pv.Inputs) != 1 {
		t.Fatalf("preview: %+v", pv)
	}
	whole, err := os.ReadFile(gpuTar)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(whole)) != pv.Package.Size {
		t.Errorf("package size %d vs tar %d", pv.Package.Size, len(whole))
	}
	resp, body := api.get(pv.Package.URL)
	if resp.StatusCode != 200 || !bytes.Equal(body, whole) {
		t.Fatalf("package download: %d, %d bytes (want %d)", resp.StatusCode, len(body), len(whole))
	}
	resp, body = api.get(pv.Package.URL, "Range", "bytes=100-299")
	if resp.StatusCode != 206 || !bytes.Equal(body, whole[100:300]) || resp.Header.Get("Content-Range") == "" {
		t.Errorf("range: %d, %d bytes, Content-Range %q", resp.StatusCode, len(body), resp.Header.Get("Content-Range"))
	}
	resp, _ = api.get(pv.Package.URL, "If-None-Match", resp.Header.Get("ETag"))
	if resp.StatusCode != 304 {
		t.Errorf("conditional: %d", resp.StatusCode)
	}
	resp, body = api.get(pv.Inputs[0].URL)
	if resp.StatusCode != 200 || string(body) != "hello dashboard" {
		t.Errorf("input blob: %d %q", resp.StatusCode, body)
	}

	// ---- summary ----
	var sum struct {
		Counts  struct{ Queued, Running, Paused, Succeeded, Failed, Canceled int }
		Workers struct{ Total, Online int }
	}
	api.json("/api/v1/summary", &sum)
	if sum.Counts.Succeeded != 2 || sum.Counts.Failed != 1 || sum.Counts.Canceled != 3 || sum.Counts.Queued != 0 || sum.Counts.Running != 0 || sum.Workers.Online != 2 {
		t.Errorf("summary: %+v", sum)
	}

	// ---- the credentials matrix against a real server ----
	for tok, want := range map[string]int{e2eViewToken: 200, e2eSubmitToken: 200, e2eWorkerToken: 403, "wrong": 401} {
		req, _ := http.NewRequest("GET", base+"/api/v1/summary", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("token %q: %d, want %d", tok, resp.StatusCode, want)
		}
	}
	// and the view token does not open the gRPC side
	vf := writeFile(t, work, "view.token", e2eViewToken+"\n")
	if code, _, se := env.cliTok(t, vf, "jobs", "list"); code == 0 || !strings.Contains(se, "refused the token") {
		t.Errorf("a view token must not open the gRPC jobs API: %d %q", code, se)
	}
}
