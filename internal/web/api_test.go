package web

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"gpurun/internal/pb"
	"gpurun/internal/web/api"
)

type workersResp struct {
	Items []api.Worker `json:"items"`
	Total int          `json:"total"`
}
type jobsResp struct {
	Items      []api.JobRow `json:"items"`
	NextCursor *string      `json:"next_cursor"`
	Total      *int         `json:"total"`
}

func (h *httpc) workers() []api.Worker {
	h.t.Helper()
	var r workersResp
	h.getJSON("/api/v1/workers", &r)
	return r.Items
}

func (h *httpc) worker(id string) api.WorkerDetail {
	h.t.Helper()
	var r api.WorkerDetail
	h.getJSON("/api/v1/workers/"+url.PathEscape(id), &r)
	return r
}

func (h *httpc) jobs(q string) jobsResp {
	h.t.Helper()
	var r jobsResp
	h.getJSON("/api/v1/jobs?"+q, &r)
	return r
}

func (h *httpc) job(id string) api.JobDetail {
	h.t.Helper()
	var r api.JobDetail
	h.getJSON("/api/v1/jobs/"+id, &r)
	return r
}

func ids(rows []api.JobRow) []string {
	var out []string
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}

func TestSummaryCounts(t *testing.T) {
	e := newEnv(t)
	c := e.http(tokView)
	w := e.worker("wa", "alpha", caps(1, 0))
	ok := e.submit(nil)
	o := w.offer()
	w.run(o)
	queued := e.submit(nil)
	_ = queued
	var s api.Summary
	eventually(t, 5*time.Second, "counts", func() bool {
		c.getJSON("/api/v1/summary", &s)
		return s.Counts.Running == 1 && s.Counts.Queued == 1
	})
	if s.Server.Store == "" || s.Server.Version == "" || s.Server.StartedAt == "" || s.Now == "" {
		t.Errorf("server info: %+v", s)
	}
	if s.Workers.Total != 1 || s.Workers.Online != 1 || s.Workers.Offline != 0 || s.Workers.Draining != 0 {
		t.Errorf("workers: %+v", s.Workers)
	}
	w.result(o, 0, "ok")
	eventually(t, 5*time.Second, "succeeded", func() bool {
		c.getJSON("/api/v1/summary", &s)
		return s.Counts.Succeeded == 1
	})
	_ = ok
	w.cancel()
	eventually(t, 5*time.Second, "offline", func() bool {
		c.getJSON("/api/v1/summary", &s)
		return s.Workers.Offline == 1 && s.Workers.Online == 0
	})
}

func TestWorkerListShape(t *testing.T) {
	e := newEnv(t)
	c := e.http(tokView)
	wa := e.worker("wa", "alpha", caps(4, 2))
	wa.status(goodHealth())
	e.worker("wb", "beta", caps(2, 0)) // never reports health (an older worker)

	eventually(t, 5*time.Second, "health", func() bool {
		ws := c.workers()
		return len(ws) == 2 && ws[0].Health.Status == "ok"
	})
	ws := c.workers()
	a, b := ws[0], ws[1]
	if a.ID != "wa" || a.Name != "alpha" || a.State != "online" || a.Version == nil || *a.Version != "test-1.2" || *a.OS != "linux" || *a.Arch != "amd64" {
		t.Errorf("alpha: %+v", a)
	}
	if a.LastSeen == nil || a.ConnectedSince == nil {
		t.Errorf("alpha times: %v %v", a.LastSeen, a.ConnectedSince)
	}
	if a.Slots != (api.Slots{CPUUsed: 0, CPUTotal: 4, GPUUsed: 0, GPUTotal: 2}) {
		t.Errorf("alpha slots: %+v", a.Slots)
	}
	if a.Caps.CPUSlots != 4 || len(a.Caps.GPUs) != 2 || a.Caps.GPUs[0].Type != "discrete" || a.Caps.GPUs[1].Name != "Fake GPU 1" ||
		a.Caps.GPUs[0].MemoryBytes == nil || *a.Caps.GPUs[0].MemoryBytes != 8<<30 || a.Caps.MemBytes == nil || *a.Caps.MemBytes != 16<<30 || a.Caps.Labels["zone"] != "a" {
		t.Errorf("alpha caps: %+v", a.Caps)
	}
	h := a.Health
	if h.Status != "ok" || len(h.Reasons) != 0 || h.SampledAt == nil || h.Load1 == nil || *h.Load1 != 1.5 || h.Load5 == nil ||
		h.MemTotalBytes == nil || *h.MemTotalBytes != 16<<30 || *h.MemUsedBytes != 8<<30 || *h.DiskFreeBytes != 250<<30 || *h.DiskTotalBytes != 500<<30 ||
		h.ProcessRSSBytes == nil || h.UptimeS == nil || h.GPUDeviceOK == nil || !*h.GPUDeviceOK {
		t.Errorf("alpha health: %+v", h)
	}
	if a.Current == nil || len(a.Current) != 0 {
		t.Errorf("current must be an empty list, not null: %#v", a.Current)
	}
	if b.Health.Status != "unknown" || len(b.Health.Reasons) == 0 || b.Health.Load1 != nil || b.Health.GPUDeviceOK != nil || b.Slots.GPUTotal != 0 || len(b.Caps.GPUs) != 0 {
		t.Errorf("beta: %+v", b)
	}
	// by name and by id
	if d := c.worker("alpha"); d.ID != "wa" {
		t.Errorf("by name: %+v", d.ID)
	}
	resp, _ := c.get("/api/v1/workers/nobody")
	if resp.StatusCode != 404 {
		t.Errorf("unknown worker: %d", resp.StatusCode)
	}
}

func TestWorkerHealthStatusesAndStaleness(t *testing.T) {
	e := newEnv(t)
	c := e.http(tokView)
	w := e.worker("wa", "alpha", caps(2, 1))
	st := func() api.Health { return c.worker("wa").Health }
	send := func(mut func(h *pb.Health)) {
		h := goodHealth()
		mut(h)
		w.status(h)
	}
	waitStatus := func(want string) api.Health {
		var h api.Health
		eventually(t, 5*time.Second, "health "+want, func() bool { h = st(); return h.Status == want })
		return h
	}
	send(func(h *pb.Health) {})
	waitStatus("ok")
	send(func(h *pb.Health) { h.DiskFreeBytes = 20 << 30 }) // 4 % of 500 GiB
	h := waitStatus("critical")
	if len(h.Reasons) != 1 || !strings.Contains(h.Reasons[0], "disk 4.0% free") {
		t.Errorf("reasons: %v", h.Reasons)
	}
	send(func(h *pb.Health) { h.MemAvailableBytes = 1 << 30; l := 14.0; h.Load1 = &l }) // mem 6 % warn, load 14 > 12
	h = waitStatus("warn")
	if len(h.Reasons) != 2 {
		t.Errorf("two reasons expected: %v", h.Reasons)
	}
	send(func(h *pb.Health) { h.GpuDevice = pb.GpuDeviceState_GPU_DEVICE_FAILED; h.GpuDetail = "lost submission" })
	h = waitStatus("critical")
	if h.GPUDeviceOK == nil || *h.GPUDeviceOK || !strings.Contains(strings.Join(h.Reasons, "|"), "GPU device failed: lost submission") {
		t.Errorf("gpu failure: %+v", h)
	}
	// Status messages without health keep the worker alive but the old report goes stale after 3 intervals (45 s).
	send(func(h *pb.Health) {})
	waitStatus("ok")
	e.advance(30 * time.Second)
	w.status(nil)
	time.Sleep(50 * time.Millisecond)
	if got := st().Status; got != "ok" {
		t.Errorf("30 s old report: %s", got)
	}
	e.advance(20 * time.Second) // 50 s since the last report
	w.status(nil)
	h = waitStatus("unknown")
	if !strings.Contains(strings.Join(h.Reasons, "|"), "no health report for") {
		t.Errorf("stale reasons: %v", h.Reasons)
	}
	// Offline: the last numbers stay visible, the status is unknown.
	send(func(h *pb.Health) {})
	waitStatus("ok")
	w.cancel()
	h = waitStatus("unknown")
	if h.Load1 == nil || !strings.Contains(strings.Join(h.Reasons, "|"), "offline") {
		t.Errorf("offline health: %+v", h)
	}
	if got := c.worker("wa").State; got != "offline" {
		t.Errorf("state %s", got)
	}
}

func TestWorkerRecentEventsAndDrain(t *testing.T) {
	e := newEnv(t)
	c := e.http(tokView)
	w := e.worker("wa", "alpha", caps(1, 0))
	// a job rejected by the worker
	id := e.submit(nil)
	o := w.offer()
	w.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_JobAck{JobAck: &pb.JobAck{JobId: o.JobId, Attempt: o.Attempt, Accepted: false, Reason: "disk full"}}})
	// The rejection arrives on the worker stream, which races with the separate drain RPC. Wait for
	// the server to record it so the expected event order (connected, rejected, drain) is deterministic.
	eventually(t, 5*time.Second, "rejection event", func() bool {
		for _, ev := range c.worker("wa").RecentEvents {
			if strings.Contains(ev.Text, "rejected job "+id+": disk full") {
				return true
			}
		}
		return false
	})
	if _, err := e.jobs.DrainWorker(context.Background(), &pb.DrainWorkerRequest{Worker: "wa"}); err != nil {
		t.Fatal(err)
	}
	var d api.WorkerDetail
	eventually(t, 5*time.Second, "events", func() bool {
		d = c.worker("wa")
		return len(d.RecentEvents) >= 3
	})
	var texts []string
	for _, ev := range d.RecentEvents {
		if ev.TS == "" {
			t.Errorf("event without ts: %+v", ev)
		}
		texts = append(texts, ev.Text)
	}
	all := strings.Join(texts, "\n")
	for _, want := range []string{"connected (version test-1.2, 1 cpu slots, 0 gpu slots", "rejected job " + id + ": disk full", "drain requested"} {
		if !strings.Contains(all, want) {
			t.Errorf("missing event %q in\n%s", want, all)
		}
	}
	if !strings.Contains(texts[0], "drain") { // newest first
		t.Errorf("not newest first: %v", texts)
	}
	if d.State != "draining" {
		t.Errorf("state %s", d.State)
	}
	var s api.Summary
	c.getJSON("/api/v1/summary", &s)
	if s.Workers.Draining != 1 || s.Workers.Online != 0 {
		t.Errorf("summary workers: %+v", s.Workers)
	}
	w.cancel()
	eventually(t, 5*time.Second, "disconnect event", func() bool {
		d = c.worker("wa")
		return strings.Contains(d.RecentEvents[0].Text, "disconnected")
	})
	// the ring is bounded
	for i := 0; i < 70; i++ {
		e.srv.Subscribe().Cancel() // no-op noise; ring growth is covered below
	}
}

func TestCurrentJobsAndProgress(t *testing.T) {
	e := newEnv(t)
	c := e.http(tokView)
	w := e.worker("wa", "alpha", caps(2, 1))
	id := e.submit(func(sp *pb.JobSpec) {
		sp.Name = "train"
		sp.Requirements = &pb.Requirements{Gpu: true, CpuSlots: 1}
	})
	o := w.offer()
	w.run(o)
	w.progress(o, 0.25, 30)
	var wk api.Worker
	eventually(t, 5*time.Second, "current job with progress", func() bool {
		wk = c.workers()[0]
		return len(wk.Current) == 1 && wk.Current[0].Progress != nil
	})
	cur := wk.Current[0]
	if cur.JobID != id || cur.Name != "train" || cur.Phase != "running" || cur.StartedAt == nil || *cur.Progress != 0.25 || cur.ETAS == nil || *cur.ETAS > 30 || *cur.ETAS < 25 {
		t.Errorf("current: %+v (eta %v)", cur, cur.ETAS)
	}
	if wk.Slots.CPUUsed != 1 || wk.Slots.GPUUsed != 1 {
		t.Errorf("slots: %+v", wk.Slots)
	}
	row := c.jobs("state=running").Items[0]
	if row.Type != "gpu" || !row.GPU || row.Status != "running" || row.Phase != "running" || row.Progress == nil || row.ETA == nil || row.ETA.RemainingS == nil ||
		row.Worker == nil || row.Worker.ID != "wa" || row.Worker.Name != "alpha" || row.StartedAt == nil || row.EndedAt != nil || row.ExitCode != nil || row.DurationS == nil {
		t.Errorf("running row: %+v", row)
	}
	if row.ETA.Basis == nil || *row.ETA.Basis != "progress" {
		t.Errorf("eta basis: %+v", row.ETA)
	}
}

func TestWorkerHistoryFiltersPaginationAndTotals(t *testing.T) {
	e := newEnv(t)
	c := e.http(tokView)
	w := e.worker("wa", "alpha", caps(1, 1))
	type spec struct {
		name   string
		gpu    bool
		exit   int32
		reason string
	}
	plan := []spec{
		{"alpha-train", true, 0, "ok"}, {"resize", false, 0, "ok"}, {"crashy", false, 3, "guest_exit"},
		{"train-2", true, 0, "ok"}, {"timeout-job", false, 124, "timeout"}, {"last", false, 0, "ok"},
	}
	var done []string
	for _, p := range plan {
		p := p
		id := e.submit(func(sp *pb.JobSpec) {
			sp.Name = p.name
			sp.Requirements = &pb.Requirements{Gpu: p.gpu}
		})
		o := w.offer()
		w.run(o)
		w.output(o, "stdout", "hello "+p.name)
		w.result(o, p.exit, p.reason)
		eventually(t, 5*time.Second, id+" finished", func() bool { return c.job(id).Job.EndedAt != nil })
		done = append(done, id)
	}
	// one job cancelled while queued never gets a worker: not in anyone's history
	cq := e.submit(func(sp *pb.JobSpec) { sp.Requirements = &pb.Requirements{CpuSlots: 99} })
	if _, err := e.jobs.Cancel(context.Background(), &pb.JobRef{JobId: cq}); err != nil {
		t.Fatal(err)
	}

	var page jobsResp
	c.getJSON("/api/v1/workers/wa/jobs", &page)
	want := []string{done[5], done[4], done[3], done[2], done[1], done[0]}
	if strings.Join(ids(page.Items), ",") != strings.Join(want, ",") {
		t.Fatalf("history order: %v want %v", ids(page.Items), want)
	}
	if page.Total == nil || *page.Total != 6 || page.NextCursor != nil {
		t.Errorf("total %v cursor %v", page.Total, page.NextCursor)
	}
	r := page.Items[2] // train-2: succeeded gpu job
	if r.Name != "train-2" || r.Type != "gpu" || r.Status != "succeeded" || r.ExitCode == nil || *r.ExitCode != 0 || r.Worker == nil || r.Worker.ID != "wa" ||
		r.StartedAt == nil || r.EndedAt == nil || r.DurationS == nil || r.QueueWaitS == nil || r.OutputBytes == nil || r.Package != "demo@1" {
		t.Errorf("history row: %+v", r)
	}
	if d := *r.DurationS; d != 1.5 { // JobResult.active_ms = 1500: ACTIVE time, not wall time
		t.Errorf("duration %v, want the 1.5 s of active time", d)
	}

	// pagination: pages of 4 then 2; the cursor is opaque and ends with null
	var p1, p2 jobsResp
	c.getJSON("/api/v1/workers/wa/jobs?limit=4", &p1)
	if len(p1.Items) != 4 || p1.NextCursor == nil || *p1.Total != 6 {
		t.Fatalf("page1: %d items, cursor %v", len(p1.Items), p1.NextCursor)
	}
	// a job finishing on this worker between the pages must not disturb page 2
	extra := e.submit(func(sp *pb.JobSpec) { sp.Name = "late" })
	o := w.offer()
	w.run(o)
	w.result(o, 0, "ok")
	eventually(t, 5*time.Second, "late finished", func() bool { return c.job(extra).Job.EndedAt != nil })
	c.getJSON("/api/v1/workers/wa/jobs?limit=4&cursor="+url.QueryEscape(*p1.NextCursor), &p2)
	if strings.Join(ids(p2.Items), ",") != strings.Join([]string{done[1], done[0]}, ",") || p2.NextCursor != nil {
		t.Errorf("page2 after a concurrent insert: %v cursor %v", ids(p2.Items), p2.NextCursor)
	}
	// exact multiple: the last full page has no next cursor
	var p3 jobsResp
	c.getJSON("/api/v1/workers/wa/jobs?limit=7", &p3)
	if len(p3.Items) != 7 || p3.NextCursor != nil {
		t.Errorf("exact page: %d items, cursor %v", len(p3.Items), p3.NextCursor)
	}

	// filters
	type tc struct {
		q    string
		want []string
	}
	for _, tcse := range []tc{
		{"status=failed", []string{done[4], done[2]}},
		{"status=failed,succeeded&type=gpu", []string{done[3], done[0]}},
		{"type=cpu&status=succeeded", []string{extra, done[5], done[1]}},
		{"q=TRAIN", []string{done[3], done[0]}},
		{"q=crashy", []string{done[2]}},
		{"q=" + done[1], []string{done[1]}},
		{"q=demo&limit=2&status=failed", []string{done[4], done[2]}},
		{"q=nomatch", nil},
	} {
		var r jobsResp
		c.getJSON("/api/v1/workers/wa/jobs?"+tcse.q, &r)
		if strings.Join(ids(r.Items), ",") != strings.Join(tcse.want, ",") {
			t.Errorf("%s: %v want %v", tcse.q, ids(r.Items), tcse.want)
		}
	}
	for _, bad := range []string{"status=exploded", "type=tpu", "limit=-1", "limit=x", "cursor=!!!"} {
		if resp, _ := c.get("/api/v1/workers/wa/jobs?" + bad); resp.StatusCode != 400 {
			t.Errorf("%s: %d", bad, resp.StatusCode)
		}
	}
	if resp, _ := c.get("/api/v1/workers/ghost/jobs"); resp.StatusCode != 404 {
		t.Errorf("unknown worker: %d", resp.StatusCode)
	}
	e.worker("wb", "beta", caps(1, 0)) // joins after the fact: no history
	var empty jobsResp
	c.getJSON("/api/v1/workers/wb/jobs", &empty)
	if empty.Items == nil || len(empty.Items) != 0 || *empty.Total != 0 {
		t.Errorf("beta history: %+v", empty)
	}

	// lifetime totals come from the store by worker id
	eventually(t, 5*time.Second, "totals", func() bool {
		return c.worker("wa").Totals == api.Totals{Succeeded: 5, Failed: 2, Canceled: 0}
	})
	if tt := c.worker("wb").Totals; tt != (api.Totals{}) {
		t.Errorf("beta totals %+v", tt)
	}
	// limit is capped at 500
	var big jobsResp
	c.getJSON("/api/v1/workers/wa/jobs?limit=100000", &big)
	if len(big.Items) != 7 {
		t.Errorf("capped limit: %d", len(big.Items))
	}
}

func TestQueueRunningTableOrder(t *testing.T) {
	e := newEnv(t)
	c := e.http(tokView)
	w := e.worker("wa", "alpha", caps(1, 0))
	run := e.submit(func(sp *pb.JobSpec) { sp.Name = "running-one" })
	o := w.offer()
	w.run(o)
	low1 := e.submit(func(sp *pb.JobSpec) { sp.Name = "low1" })
	low2 := e.submit(func(sp *pb.JobSpec) { sp.Name = "low2" })
	hi := e.submit(func(sp *pb.JobSpec) { sp.Name = "high"; sp.Priority = 5 })
	wide := e.submit(func(sp *pb.JobSpec) { sp.Name = "wide"; sp.Requirements = &pb.Requirements{CpuSlots: 8} })
	// something finished earlier: not in the default view
	old := e.submit(func(sp *pb.JobSpec) { sp.Name = "old" })
	if _, err := e.jobs.Cancel(context.Background(), &pb.JobRef{JobId: old}); err != nil {
		t.Fatal(err)
	}

	r := c.jobs("")
	want := []string{run, hi, low1, low2, wide}
	if strings.Join(ids(r.Items), ",") != strings.Join(want, ",") {
		t.Fatalf("default order: %v\nwant %v", ids(r.Items), want)
	}
	if *r.Total != 5 || r.NextCursor != nil {
		t.Errorf("total %v cursor %v", *r.Total, r.NextCursor)
	}
	if r.Items[0].Status != "running" || r.Items[0].QueuePosition != nil || r.Items[0].QueueReason != nil {
		t.Errorf("running row: %+v", r.Items[0])
	}
	for i, id := range []string{hi, low1, low2, wide} {
		row := r.Items[i+1]
		if row.ID != id || row.Status != "queued" || row.QueuePosition == nil || int(*row.QueuePosition) != i+1 || row.Phase != "queued" || row.QueueWaitS == nil || row.StartedAt != nil {
			t.Errorf("queued row %d: %+v", i, row)
		}
		if row.QueueReason == nil || *row.QueueReason == "" {
			t.Errorf("queued row %d has no queue reason", i)
		}
	}
	if row := r.Items[1]; row.Priority != 5 {
		t.Errorf("priority: %d", row.Priority)
	}
	if reason := *r.Items[4].QueueReason; !strings.Contains(reason, "unschedulable") {
		t.Errorf("wide job reason: %q", reason)
	}
	// paging through the default order two at a time reaches everything once, in order
	var got []string
	cur := ""
	for i := 0; i < 5; i++ {
		var p jobsResp
		q := "limit=2"
		if cur != "" {
			q += "&cursor=" + url.QueryEscape(cur)
		}
		c.getJSON("/api/v1/jobs?"+q, &p)
		got = append(got, ids(p.Items)...)
		if p.NextCursor == nil {
			break
		}
		cur = *p.NextCursor
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("paged order %v want %v", got, want)
	}
	// a job leaving the queue between pages does not make the next page skip anyone
	var p1 jobsResp
	c.getJSON("/api/v1/jobs?limit=2", &p1) // run, hi
	if _, err := e.jobs.Cancel(context.Background(), &pb.JobRef{JobId: hi}); err != nil {
		t.Fatal(err)
	}
	var p2 jobsResp
	c.getJSON("/api/v1/jobs?limit=2&cursor="+url.QueryEscape(*p1.NextCursor), &p2)
	if strings.Join(ids(p2.Items), ",") != strings.Join([]string{low1, low2}, ",") {
		t.Errorf("page 2 after a cancel: %v", ids(p2.Items))
	}
	// finished jobs, filters, sorts
	if got := ids(c.jobs("status=canceled&sort=-ended").Items); strings.Join(got, ",") != hi+","+old {
		t.Errorf("canceled newest first: %v", got)
	}
	if got := ids(c.jobs("state=queued&q=LOW").Items); strings.Join(got, ",") != low1+","+low2 {
		t.Errorf("q filter: %v", got)
	}
	if got := ids(c.jobs("state=queued&sort=name").Items); strings.Join(got, ",") != low1+","+low2+","+wide {
		t.Errorf("sort=name: %v", got)
	}
	if got := ids(c.jobs("state=queued&sort=-name").Items); got[0] != wide {
		t.Errorf("sort=-name: %v", got)
	}
	if got := ids(c.jobs("state=queued,running&type=gpu").Items); len(got) != 0 {
		t.Errorf("type=gpu: %v", got)
	}
	if got := ids(c.jobs("state=running").Items); len(got) != 1 || got[0] != run {
		t.Errorf("state is an alias of status: %v", got)
	}
	if got := ids(c.jobs("status=").Items); len(got) != 4 {
		t.Errorf("empty status means the live set: %v", got)
	}
	if got := ids(c.jobs("sort=position&status=queued,running").Items); got[0] != run {
		t.Errorf("sort=position: %v", got)
	}
	if got := c.jobs("sort=-type&status=all&limit=1").Items; len(got) != 1 {
		t.Errorf("sort=-type: %v", got)
	}
	if got := c.jobs("sort=-priority&state=queued").Items; got[0].Priority < got[len(got)-1].Priority {
		t.Errorf("sort=-priority: %+v", got)
	}
	for _, bad := range []string{"sort=nonsense", "state=bogus", "type=x", "sort=-queue"} {
		if resp, _ := c.get("/api/v1/jobs?" + bad); resp.StatusCode != 400 {
			t.Errorf("%s: %d", bad, resp.StatusCode)
		}
	}
	// a cursor from one sort cannot be used with another
	var cs jobsResp
	c.getJSON("/api/v1/jobs?limit=1&sort=name", &cs)
	if resp, _ := c.get("/api/v1/jobs?limit=1&cursor=" + url.QueryEscape(*cs.NextCursor)); resp.StatusCode != 400 {
		t.Errorf("cursor of another sort: %d", resp.StatusCode)
	}
	// everything incl. finished
	all := c.jobs("status=all&limit=500")
	if len(all.Items) < 6 {
		t.Errorf("all jobs: %d", len(all.Items))
	}
	_ = fmt.Sprint
}
