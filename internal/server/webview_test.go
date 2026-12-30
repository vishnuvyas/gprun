package server

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"gpurun/internal/pb"
)

func TestBulkEvent(t *testing.T) {
	for js, want := range map[string]bool{
		`{"ts":"2026-03-01T10:00:00Z","type":"guest_output","seq":5,"run":"r","line":"x","stream":"stdout"}`: true,
		`{"ts":"2026-03-01T10:00:00Z","type":"guest_log","seq":5,"run":"r","level":"info"}`:                  true,
		`{"type":"guest_heartbeat","step":1}`:                                                                true,
		`{"type":"host_heartbeat","elapsed_ms":5}`:                                                           true,
		`{"type":"job_state","status":"RUNNING"}`:                                                            false,
		`{"type":"run_end","exit_code":0}`:                                                                   false,
		`{"type":"guest_started_marker"}`:                                                                    false,
		`not json`:                                                                                           false,
		`{"line":"` + strings.Repeat("x", 300) + `","type":"guest_output"}`:                                  false, // type beyond the sniffed prefix: treated as non-bulk (a harmless extra dashboard refresh)
	} {
		if got := bulkEvent([]byte(js)); got != want {
			t.Errorf("bulkEvent(%.60q) = %v, want %v", js, got, want)
		}
	}
}

func recvChange(t *testing.T, sub *Subscription, d time.Duration) (Change, bool) {
	t.Helper()
	select {
	case c := <-sub.C:
		return c, true
	case <-time.After(d):
		return Change{}, false
	}
}

func TestHubBatchesChanges(t *testing.T) {
	e := newEnv(t, nil)
	sub := e.srv.Subscribe()
	defer sub.Cancel()
	w := e.connect("w1", defaultCaps(), nil)
	id := e.submit(nil)
	o := w.offer()
	w.run(o)
	var jobs, workers = map[string]bool{}, map[string]bool{}
	summary := false
	eventually(t, 5*time.Second, "batches naming the job and the worker", func() bool {
		if c, ok := recvChange(t, sub, 50*time.Millisecond); ok {
			for _, j := range c.Jobs {
				jobs[j] = true
			}
			for _, x := range c.Workers {
				workers[x] = true
			}
			summary = summary || c.Summary
		}
		return jobs[id] && workers["w1"] && summary
	})
	// guest output is not a change worth a refresh: a burst of it produces no batch naming the job
	for i := 0; i < 50; i++ {
		w.event(o, 1+uint64(i), fmt.Sprintf(`{"type":"guest_output","stream":"stdout","line":"l%d"}`, i))
	}
	time.Sleep(3 * changeInterval)
drain:
	for {
		select {
		case <-sub.C:
		default:
			break drain
		}
	}
	for i := 0; i < 50; i++ {
		w.event(o, 100+uint64(i), fmt.Sprintf(`{"type":"guest_output","stream":"stdout","line":"m%d"}`, i))
	}
	if c, ok := recvChange(t, sub, 4*changeInterval); ok && len(c.Jobs) > 0 {
		t.Errorf("guest output produced a change batch: %+v", c)
	}
	// a state change does
	w.result(o, 0, "ok")
	got := false
	eventually(t, 5*time.Second, "terminal change", func() bool {
		c, ok := recvChange(t, sub, 50*time.Millisecond)
		got = got || (ok && contains(c.Jobs, id))
		return got
	})
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

// A subscriber that never reads must not block the server; its batches are merged (never lost) and
// delivered once it reads again, degrading to Resync only past the bound.
func TestHubSlowSubscriberNeverBlocks(t *testing.T) {
	e := newEnv(t, nil)
	slow := e.srv.Subscribe()
	defer slow.Cancel()
	e.connect("w1", defaultCaps(), nil)
	start := time.Now()
	var ids []string
	for i := 0; i < 40; i++ {
		ids = append(ids, e.submit(nil))
		time.Sleep(changeInterval / 4) // spans many flush ticks: the slow subscriber's 8-slot buffer overflows
	}
	if d := time.Since(start); d > 30*time.Second {
		t.Fatalf("submitting under a stuck subscriber took %v", d)
	}
	// now read: everything that changed is named exactly once across what was merged and queued
	seen := map[string]bool{}
	resync := false
	for {
		c, ok := recvChange(t, slow, 4*changeInterval)
		if !ok {
			break
		}
		resync = resync || c.Resync
		for _, j := range c.Jobs {
			seen[j] = true
		}
	}
	if !resync {
		for _, id := range ids {
			if !seen[id] {
				t.Errorf("job %s was never reported to the slow subscriber", id)
			}
		}
	}
}

func TestMergeBeyondBoundDegradesToResync(t *testing.T) {
	var m Change
	var big []string
	for i := 0; i < maxPendingIDs+1; i++ {
		big = append(big, fmt.Sprintf("j%d", i))
	}
	m.merge(Change{Jobs: big})
	if !m.Resync || !m.Summary || len(m.Jobs) != 0 {
		t.Errorf("merge past the bound: resync=%v jobs=%d", m.Resync, len(m.Jobs))
	}
	m = Change{Jobs: []string{"a", "b"}, Workers: []string{"w"}}
	m.merge(Change{Jobs: []string{"b", "c"}, Summary: true})
	if strings.Join(m.Jobs, ",") != "a,b,c" || !m.Summary || m.Resync {
		t.Errorf("merge: %+v", m)
	}
}

func TestHealthIngestionAndWorkerEvents(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.StatusInterval = 15 * time.Second })
	w := e.connect("w1", defaultCaps(), nil)
	wk := e.srv.Workers()
	if len(wk) != 1 || wk[0].Health.Status != "unknown" || len(wk[0].Health.Reasons) == 0 {
		t.Fatalf("before any report: %+v", wk)
	}
	l1 := 0.5
	w.send(&pb.WorkerMessage{Msg: &pb.WorkerMessage_Status{Status: &pb.Status{Health: &pb.Health{Load1: &l1, CpuCores: 4,
		MemTotalBytes: 1000, MemAvailableBytes: 500, DiskTotalBytes: 1000, DiskFreeBytes: 40}}}})
	eventually(t, 5*time.Second, "critical disk", func() bool {
		wk := e.srv.Workers()
		return wk[0].Health.Status == "critical"
	})
	// the event ring keeps the newest 50 and reports newest first
	e.srv.mu.Lock()
	for i := 0; i < 80; i++ {
		e.srv.workerEventLocked("w1", fmt.Sprintf("event %d", i))
	}
	e.srv.mu.Unlock()
	d, ok := e.srv.WorkerDetail("w1")
	if !ok || len(d.RecentEvents) != maxWorkerEvents || d.RecentEvents[0].Text != "event 79" || d.RecentEvents[maxWorkerEvents-1].Text != "event 30" {
		t.Errorf("ring: %d events, first %q", len(d.RecentEvents), d.RecentEvents[0].Text)
	}
	if _, ok := e.srv.WorkerDetail("nobody"); ok {
		t.Error("unknown worker found")
	}
	// reject events are recorded under the worker id even when the worker never registered
	e.srv.mu.Lock()
	e.srv.workerEventLocked("ghost", "connection rejected: test")
	e.srv.mu.Unlock()
	if len(e.srv.Workers()) != 1 {
		t.Error("an event alone must not create a worker entry")
	}
	// a view token equal to the worker token is refused at construction
	if _, err := New(Config{DataDir: t.TempDir(), WorkerToken: "same", SubmitToken: "s", ViewToken: "same"}); err == nil {
		t.Error("view token == worker token accepted")
	}
}

func TestJobsQueryValidation(t *testing.T) {
	e := newEnv(t, nil)
	for _, q := range []JobsQuery{{Sort: "bogus"}, {Sort: "-queue"}, {States: []string{"nope"}}, {Statuses: []string{"x"}}, {Type: "tpu"}} {
		if _, err := e.srv.Jobs(q); err == nil || !strings.Contains(err.Error(), "bad query") {
			t.Errorf("%+v: %v", q, err)
		}
	}
	// a cursor from one sort is refused by another
	e.submit(nil)
	e.submit(nil)
	p, err := e.srv.Jobs(JobsQuery{Sort: "submitted", Limit: 1})
	if err != nil || p.Next == nil || p.Total != 2 {
		t.Fatalf("page: %+v %v", p, err)
	}
	if _, err := e.srv.Jobs(JobsQuery{Sort: "-submitted", Limit: 1, Cursor: p.Next}); err == nil {
		t.Error("cursor of another sort accepted")
	}
}

func TestViewBlobOnlyReferenced(t *testing.T) {
	e := newEnv(t, nil)
	id := e.submit(nil)
	_ = id
	ji := e.get(id)
	rc, err := e.srv.OpenViewBlob(ji.Spec.Package.Digest)
	if err != nil {
		t.Fatal(err)
	}
	rc.Close()
	stray := e.putBlob([]byte("nobody references this"))
	if _, err := e.srv.OpenViewBlob(stray.Digest); err != ErrBlobNotServed {
		t.Errorf("stray blob: %v", err)
	}
	if _, err := e.srv.OpenViewBlob("../../etc/passwd"); err != ErrBlobNotServed {
		t.Errorf("bad digest: %v", err)
	}
}
