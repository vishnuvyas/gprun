package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"gpurun/internal/client"
	"gpurun/internal/gpu"
	"gpurun/internal/server"
)

// prioServer is a real server on loopback over a fixed data directory that can be stopped and
// started again (a restart), with the CLI pointed at whatever address it currently has.
type prioServer struct {
	t       *testing.T
	dataDir string
	tok     string
	addr    string
	stop    func()
}

func (p *prioServer) start() {
	p.t.Helper()
	srv, err := server.New(server.Config{DataDir: p.dataDir, WorkerToken: e2eWorkerToken, SubmitToken: e2eSubmitToken, Store: p.storeKind()})
	if err != nil {
		p.t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		srv.Close()
		p.t.Skipf("cannot listen on loopback: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); srv.Serve(ctx, lis) }()
	p.addr = lis.Addr().String()
	p.stop = func() { cancel(); wg.Wait(); srv.Close() }
}

func (p *prioServer) storeKind() string { return "" }

func (p *prioServer) cli(args ...string) (int, string, string) {
	p.t.Helper()
	full := append([]string{args[0], "--server", p.addr, "--insecure", "--token-file", p.tok}, args[1:]...)
	var so, se bytes.Buffer
	code := realMain(full, &so, &se)
	return code, so.String(), se.String()
}

func (p *prioServer) mustCLI(args ...string) string {
	p.t.Helper()
	code, so, se := p.cli(args...)
	if code != 0 {
		p.t.Fatalf("%v: exit %d\n%s\n%s", args, code, so, se)
	}
	return so
}

type listedJob struct {
	JobID         string `json:"jobId"`
	Status        string `json:"status"`
	Priority      int    `json:"priority"`
	QueuePosition int    `json:"queuePosition"`
	Started       string `json:"started"`
}

func (p *prioServer) list() []listedJob {
	p.t.Helper()
	so := p.mustCLI("jobs", "list", "--json", "--limit", "100")
	var r struct{ Jobs []listedJob }
	if err := json.Unmarshal([]byte(so), &r); err != nil {
		p.t.Fatalf("%v: %s", err, so)
	}
	return r.Jobs
}

func (p *prioServer) queued() []string {
	var q []listedJob
	for _, j := range p.list() {
		if j.Status == "QUEUED" {
			q = append(q, j)
		}
	}
	sort.Slice(q, func(a, b int) bool { return q[a].QueuePosition < q[b].QueuePosition })
	var ids []string
	for i, j := range q {
		if j.QueuePosition != i+1 {
			p.t.Fatalf("positions %v", q)
		}
		ids = append(ids, j.JobID)
	}
	return ids
}

func TestE2EPriorityCLIAndRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e skipped in -short mode")
	}
	cpuTar := slotGuestPackage(t, "slotcpu", slotCPUGuest)
	dir := t.TempDir()
	p := &prioServer{t: t, dataDir: filepath.Join(dir, "data"), tok: writeFile(t, dir, "submit.token", e2eSubmitToken+"\n")}
	p.start()
	defer func() { p.stop() }()

	// no worker yet: jobs queue up
	prios := []string{"0", "5", "0", "5", "-1"}
	var ids []string
	for _, pr := range prios {
		so := p.mustCLI("submit", cpuTar, "--priority", pr, "--", "20")
		ids = append(ids, strings.TrimSpace(so))
	}
	sameStrings(t, "submit order", p.queued(), []string{ids[1], ids[3], ids[0], ids[2], ids[4]})

	// jobs priority: N, +N, -N, top, bottom (a leading '-' is a value, not a flag)
	check := func(want string, args ...string) {
		t.Helper()
		so := p.mustCLI(append([]string{"jobs", "priority"}, args...)...)
		if !strings.Contains(so, want) {
			t.Fatalf("%v: want %q in %q", args, want, so)
		}
	}
	check("priority 0 -> 6 (queue position 1)", ids[2], "top")
	check("priority 6 -> 7 (queue position 1)", ids[2], "+1")
	check("priority 7 -> 2 (queue position 3)", ids[2], "-5")
	check("priority 2 -> 9 (queue position 1)", ids[2], "9")
	check("priority 5 -> -2 (queue position 5)", ids[1], "-7")
	check("priority -1 -> -3 (queue position 5)", ids[4], "bottom")
	check("priority stays 5", ids[3], "5")
	check("priority stays 9", "--", ids[2], "top") // already first
	expect := []string{ids[2], ids[3], ids[0], ids[1], ids[4]}
	sameStrings(t, "queue after priority changes", p.queued(), expect)

	// jobs get: priority and its history; jobs list: PRIO and the queue position
	so := p.mustCLI("jobs", "get", ids[2])
	for _, w := range []string{"priority:", "9 (submitted with 0)", "priority history:", "0 -> 6", "6 -> 7", "7 -> 2", "2 -> 9", "position 1"} {
		if !strings.Contains(so, w) {
			t.Fatalf("jobs get missing %q:\n%s", w, so)
		}
	}
	if strings.Count(so, " -> ") != 4 {
		t.Fatalf("history should have 4 changes (a no-op leaves none):\n%s", so)
	}
	so = p.mustCLI("jobs", "list")
	if !strings.Contains(so, "PRIO") || !strings.Contains(so, "QUEUED #1") || !strings.Contains(so, "QUEUED #5") {
		t.Fatalf("jobs list:\n%s", so)
	}

	// mistakes
	if code, _, _ := p.cli("jobs", "priority", ids[0]); code != 2 {
		t.Fatalf("missing value: %d", code)
	}
	if code, _, se := p.cli("jobs", "priority", ids[0], "banana"); code != 2 || !strings.Contains(se, "banana") {
		t.Fatalf("bad value: %d %s", code, se)
	}
	if code, _, _ := p.cli("jobs", "priority", ids[0], "99999999999"); code != 2 {
		t.Fatalf("overflow: %d", code)
	}
	if code, _, se := p.cli("jobs", "priority", "no-such-job", "3"); code != 1 || !strings.Contains(se, "not found") {
		t.Fatalf("unknown job: %d %s", code, se)
	}
	if code, _, _ := p.cli("submit", cpuTar, "--priority", "x"); code != 2 {
		t.Fatalf("bad --priority: %d", code)
	}

	// restart: the queue is the same, priorities and history included
	p.stop()
	p.start()
	sameStrings(t, "queue after restart", p.queued(), expect)
	for _, j := range p.list() {
		want := map[string]int{ids[0]: 0, ids[1]: -2, ids[2]: 9, ids[3]: 5, ids[4]: -3}[j.JobID]
		if j.Priority != want {
			t.Fatalf("%s priority %d want %d", j.JobID, j.Priority, want)
		}
	}
	if so := p.mustCLI("jobs", "get", ids[2]); !strings.Contains(so, "7 -> 2") {
		t.Fatalf("history lost in restart:\n%s", so)
	}

	// a worker that connects after the restart runs the jobs in queue order
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		client.Run(ctx, client.Config{ServerAddr: p.addr, Token: e2eWorkerToken, Insecure: true, Name: "w-prio", WorkDir: filepath.Join(dir, "worker"),
			CPUSlots: 1, NoGPU: true, Version: "e2e", NewDevice: func() (gpu.Device, error) { return gpu.NewFake(), nil }})
	}()
	defer func() { cancel(); wg.Wait() }()
	deadline := time.Now().Add(60 * time.Second)
	var done []listedJob
	for {
		done = done[:0]
		for _, j := range p.list() {
			if j.Status == "SUCCEEDED" {
				done = append(done, j)
			}
		}
		if len(done) == len(ids) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("jobs did not finish: %v", p.list())
		}
		time.Sleep(50 * time.Millisecond)
	}
	sort.Slice(done, func(a, b int) bool {
		ta, _ := time.Parse(time.RFC3339Nano, done[a].Started)
		tb, _ := time.Parse(time.RFC3339Nano, done[b].Started)
		return ta.Before(tb)
	})
	var ran []string
	for _, j := range done {
		ran = append(ran, j.JobID)
	}
	sameStrings(t, "execution order", ran, expect)

	// a finished job's priority cannot change
	if code, _, se := p.cli("jobs", "priority", ids[0], "1"); code != 1 || !strings.Contains(se, "finished") {
		t.Fatalf("finished job: %d %s", code, se)
	}
}

func sameStrings(t *testing.T, what string, got, want []string) {
	t.Helper()
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("%s:\n got %v\nwant %v", what, got, want)
	}
}
