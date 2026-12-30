package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gpurun/internal/client"
	"gpurun/internal/gpu"
	"gpurun/internal/pb"
	"gpurun/internal/server"
	"gpurun/internal/submit"
)

// End-to-end tests: a real in-process server, a real worker (fake GPU device) and the CLI
// driven through realMain, with a real wasm guest. They skip while any dependency is a stub.

const (
	e2eWorkerToken = "worker-secret-token"
	e2eSubmitToken = "submit-secret-token"
)

type e2eEnv struct {
	srv     *server.Server
	addr    string
	tokFile string
	dir     string
}

func isStub(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "not implemented") || strings.Contains(err.Error(), "Unimplemented"))
}

func startE2E(t *testing.T, withWorker bool) *e2eEnv { return startE2EShares(t, withWorker, nil) }

// startE2EShares is startE2E with the worker mounting the given logical shares.
func startE2EShares(t *testing.T, withWorker bool, workerShares map[string]string) *e2eEnv {
	return startE2EOpts(t, withWorker, workerShares, nil)
}

// startE2EOpts is startE2EShares with a hook to adjust the worker's config (slots, GPUs, ...).
func startE2EOpts(t *testing.T, withWorker bool, workerShares map[string]string, mod func(*client.Config)) *e2eEnv {
	t.Helper()
	if testing.Short() {
		t.Skip("e2e skipped in -short mode")
	}
	dir := t.TempDir()
	srv, err := server.New(server.Config{DataDir: filepath.Join(dir, "data"), WorkerToken: e2eWorkerToken, SubmitToken: e2eSubmitToken})
	if isStub(err) {
		t.Skipf("server is still a stub: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot listen on loopback: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	serveErr := make(chan error, 1)
	wg.Add(1)
	go func() { defer wg.Done(); serveErr <- srv.Serve(ctx, lis) }()
	t.Cleanup(func() {
		cancel()
		wg.Wait()
		srv.Close()
	})
	select {
	case err := <-serveErr:
		if isStub(err) {
			t.Skipf("server is still a stub: %v", err)
		}
		t.Fatalf("server stopped: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	env := &e2eEnv{srv: srv, addr: lis.Addr().String(), dir: dir}
	env.tokFile = writeFile(t, dir, "submit.token", e2eSubmitToken+"\n")

	if withWorker {
		workErr := make(chan error, 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			wcfg := client.Config{
				ServerAddr: env.addr, Token: e2eWorkerToken, Insecure: true, Name: "w-e2e", WorkDir: filepath.Join(dir, "worker"),
				MaxJobs: 1, Labels: map[string]string{"site": "test"}, Version: "e2e", Shares: workerShares,
				NewDevice: func() (gpu.Device, error) { return gpu.NewFake(), nil },
			}
			if mod != nil {
				mod(&wcfg)
			}
			workErr <- client.Run(ctx, wcfg)
		}()
		select {
		case err := <-workErr:
			if isStub(err) {
				t.Skipf("client is still a stub: %v", err)
			}
			t.Fatalf("worker stopped: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
		// wait for the worker to register
		deadline := time.Now().Add(20 * time.Second)
		for {
			code, so, _ := env.cli(t, "workers", "--json")
			var ws struct{ Workers []struct{ Connected bool } }
			if code == 0 && json.Unmarshal([]byte(so), &ws) == nil && len(ws.Workers) == 1 && ws.Workers[0].Connected {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("worker never registered (workers: %d %s)", code, so)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	return env
}

// cli runs `gpurun <cmd> --server ... [rest]` through realMain.
func (e *e2eEnv) cli(t *testing.T, cmd string, rest ...string) (int, string, string) {
	t.Helper()
	return e.cliTok(t, e.tokFile, cmd, rest...)
}

func (e *e2eEnv) cliTok(t *testing.T, tok, cmd string, rest ...string) (int, string, string) {
	t.Helper()
	args := append([]string{cmd, "--server", e.addr, "--insecure", "--token-file", tok}, rest...)
	type res struct {
		code int
		so   string
		se   string
	}
	ch := make(chan res, 1)
	go func() {
		var so, se bytes.Buffer
		c := realMain(args, &so, &se)
		ch <- res{c, so.String(), se.String()}
	}()
	select {
	case r := <-ch:
		if strings.Contains(r.se, "goroutine ") {
			t.Errorf("stack trace on stderr: %s", r.se)
		}
		for _, secret := range []string{e2eSubmitToken, e2eWorkerToken} {
			if strings.Contains(r.so+r.se, secret) {
				t.Errorf("token leaked in output of %v: %q", cmd, r.so+r.se)
			}
		}
		return r.code, r.so, r.se
	case <-time.After(90 * time.Second):
		t.Fatalf("timeout running %v", args)
		return 0, "", ""
	}
}

func (e *e2eEnv) client(t *testing.T) *submit.Client {
	t.Helper()
	c, err := submit.Dial(context.Background(), submit.Options{Addr: e.addr, Token: e2eSubmitToken, Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func TestE2ESubmitWaitFetch(t *testing.T) {
	tar := guestPackage(t)
	env := startE2E(t, true)

	work := t.TempDir()
	greet := writeFile(t, work, "greeting.txt", "hello e2e")
	inDir := filepath.Join(work, "indir")
	writeFile(t, inDir, "nested/deep.txt", "deep")
	out := filepath.Join(work, "out")

	code, so, se := env.cli(t, "submit", tar, "--input", "greeting.txt="+greet, "--input-dir", inDir, "--param", "who=bob",
		"--label", "team=x", "--name", "e2e-job", "--wait", "--out", out, "--", "extra-arg")
	if code != 0 {
		t.Fatalf("submit --wait: code %d\nstdout:\n%s\nstderr:\n%s", code, so, se)
	}
	lines := strings.Split(strings.TrimSpace(so), "\n")
	jobID := lines[0]
	if jobID == "" || strings.ContainsAny(jobID, " \t") {
		t.Fatalf("first stdout line should be the job id: %q", so)
	}
	if !strings.Contains(so, "hello from guest [extra-arg]") {
		t.Errorf("guest stdout not streamed: %q", so)
	}
	if !strings.Contains(se, "guest stderr line") || !strings.Contains(se, "SUCCEEDED") || !strings.Contains(se, "uploaded ") {
		t.Errorf("stderr missing guest stderr / summary / upload progress: %q", se)
	}
	if got, _ := os.ReadFile(filepath.Join(out, "result.txt")); string(got) != "HELLO E2E|bob|"+jobID {
		t.Errorf("result.txt=%q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(out, "sub", "inputs.txt")); string(got) != "greeting.txt,nested/deep.txt" {
		t.Errorf("inputs.txt=%q", got)
	}

	// jobs list / get / watch / fetch / workers
	code, so, se = env.cli(t, "jobs", "list")
	if code != 0 || !strings.Contains(so, jobID) || !strings.Contains(so, "SUCCEEDED") || !strings.Contains(so, "e2e-job") || !strings.Contains(so, "w-e2e") {
		t.Errorf("jobs list: %d\n%s\n%s", code, so, se)
	}
	if code, so, _ = env.cli(t, "jobs", "list", "--status", "queued,running"); code != 0 || strings.Contains(so, jobID) {
		t.Errorf("status filter: %d %s", code, so)
	}
	code, so, _ = env.cli(t, "jobs", "list", "--json")
	var listed struct{ Jobs []map[string]any }
	if code != 0 || json.Unmarshal([]byte(so), &listed) != nil || len(listed.Jobs) != 1 {
		t.Errorf("jobs list --json: %d %s", code, so)
	}
	code, so, _ = env.cli(t, "jobs", "get", jobID)
	if code != 0 || !strings.Contains(so, "SUCCEEDED") || !strings.Contains(so, "result.txt") {
		t.Errorf("jobs get: %d %s", code, so)
	}
	code, so, _ = env.cli(t, "jobs", "get", jobID, "--json")
	var info map[string]any
	if code != 0 || json.Unmarshal([]byte(so), &info) != nil || info["status"] != "SUCCEEDED" {
		t.Errorf("jobs get --json: %d %s", code, so)
	}
	code, so, se = env.cli(t, "jobs", "watch", jobID)
	if code != 0 || !strings.Contains(so, "hello from guest") || !strings.Contains(se, "[job_state]") {
		t.Errorf("jobs watch replay: %d\n%s\n%s", code, so, se)
	}
	code, so, _ = env.cli(t, "jobs", "watch", jobID, "--from", "1000000")
	if code != 0 || strings.Contains(so, "hello") {
		t.Errorf("jobs watch --from: %d %s", code, so)
	}
	fetchDir := filepath.Join(work, "fetched")
	code, so, se = env.cli(t, "jobs", "fetch", jobID, "--out", fetchDir)
	if code != 0 {
		t.Fatalf("jobs fetch: %d %s %s", code, so, se)
	}
	if got, _ := os.ReadFile(filepath.Join(fetchDir, "result.txt")); string(got) != "HELLO E2E|bob|"+jobID {
		t.Errorf("fetched result.txt=%q", got)
	}
	code, so, _ = env.cli(t, "workers")
	if code != 0 || !strings.Contains(so, "w-e2e") || !strings.Contains(so, "connected") || !strings.Contains(so, "site=test") {
		t.Errorf("workers: %d\n%s", code, so)
	}
	if code, so, _ = env.cli(t, "jobs", "get", "no-such-job"); code != 1 || !strings.Contains(so+"", "") {
		t.Errorf("unknown job: %d", code)
	}

	// the submit token must be required
	badTok := writeFile(t, env.dir, "bad.token", "wrong\n")
	code, _, se = env.cliTok(t, badTok, "workers")
	if code != 1 || !strings.Contains(se, "refused the token") {
		t.Errorf("bad token: %d %q", code, se)
	}
	// the worker token is not a submit token
	wtok := writeFile(t, env.dir, "worker.token", e2eWorkerToken+"\n")
	if code, _, _ = env.cliTok(t, wtok, "workers"); code == 0 {
		t.Error("worker token accepted for the Jobs service")
	}
}

func TestE2EFailureExitCodeAndPartialOutputs(t *testing.T) {
	tar := guestPackage(t)
	env := startE2E(t, true)
	out := filepath.Join(t.TempDir(), "out")
	code, so, se := env.cli(t, "submit", tar, "--wait", "--out", out, "--", "fail")
	if code != 3 {
		t.Fatalf("exit code %d (want 3)\n%s\n%s", code, so, se)
	}
	if !strings.Contains(se, "FAILED") || !strings.Contains(se, "reason=guest_exit") {
		t.Errorf("summary: %q", se)
	}
	if got, _ := os.ReadFile(filepath.Join(out, "partial.txt")); string(got) != "p" {
		t.Errorf("partial output not fetched: %q", got)
	}
}

func TestE2ECancelRunning(t *testing.T) {
	tar := guestPackage(t)
	env := startE2E(t, true)

	type res struct {
		code int
		so   string
		se   string
	}
	done := make(chan res, 1)
	go func() {
		var so, se bytes.Buffer
		c := realMain([]string{"submit", "--server", env.addr, "--insecure", "--token-file", env.tokFile, "--wait", "--out", filepath.Join(t.TempDir(), "o"), tar, "--", "sleep"}, &so, &se)
		done <- res{c, so.String(), se.String()}
	}()

	cl := env.client(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var jobID string
	for jobID == "" {
		jobs, err := cl.List(ctx, []pb.JobStatus{pb.JobStatus_RUNNING}, 0, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(jobs) > 0 {
			jobID = jobs[0].JobId
		}
		select {
		case <-ctx.Done():
			t.Fatal("job never reached RUNNING")
		case <-time.After(50 * time.Millisecond):
		}
	}
	code, so, se := env.cli(t, "jobs", "cancel", jobID)
	if code != 0 {
		t.Fatalf("cancel: %d %s %s", code, so, se)
	}
	select {
	case r := <-done:
		if r.code != 130 {
			t.Fatalf("submit --wait exit %d (want 130)\n%s\n%s", r.code, r.so, r.se)
		}
		if !strings.Contains(r.se, "CANCELED") {
			t.Errorf("summary: %q", r.se)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("submit --wait did not return after cancel")
	}
	if code, so, _ := env.cli(t, "jobs", "get", jobID); code != 0 || !strings.Contains(so, "CANCELED") {
		t.Errorf("job after cancel: %d %s", code, so)
	}
}

func TestE2EQueuedWithoutWorker(t *testing.T) {
	tar := guestPackage(t)
	env := startE2E(t, false)
	code, so, se := env.cli(t, "submit", tar, "--name", "waiting", "--require-gpu")
	if code != 0 {
		t.Fatalf("submit: %d %s", code, se)
	}
	jobID := strings.TrimSpace(so)
	if jobID == "" || strings.Contains(jobID, "\n") {
		t.Fatalf("stdout should be exactly the job id: %q", so)
	}
	time.Sleep(200 * time.Millisecond)
	code, so, _ = env.cli(t, "jobs", "get", jobID)
	if code != 0 || !strings.Contains(so, "QUEUED") {
		t.Fatalf("job should stay queued: %d %s", code, so)
	}
	if code, so, _ = env.cli(t, "jobs", "list", "--status", "queued"); code != 0 || !strings.Contains(so, "QUEUED #1") || !strings.Contains(so, "waiting") {
		t.Errorf("list queued: %d %s", code, so)
	}
	if code, so, _ = env.cli(t, "workers"); code != 0 || !strings.Contains(so, "no workers") {
		t.Errorf("workers: %d %s", code, so)
	}
	// fetch of an unfinished job is an error, not a hang
	if code, _, se = env.cli(t, "jobs", "fetch", jobID, "--out", t.TempDir()); code != 1 || !strings.Contains(se, "still QUEUED") {
		t.Errorf("fetch unfinished: %d %q", code, se)
	}
	// the dedupe path: a second identical submit uploads nothing new
	if code, _, se = env.cli(t, "submit", tar); code != 0 || strings.Contains(se, "uploaded ") || !strings.Contains(se, "on server") {
		t.Errorf("second submit should dedupe: %d %q", code, se)
	}
	// queued jobs cancel at once
	code, so, _ = env.cli(t, "jobs", "cancel", jobID)
	if code != 0 || !strings.Contains(so, "CANCELED") {
		t.Fatalf("cancel queued: %d %s", code, so)
	}
	// rejoining a finished (canceled) job via watch reports 130
	if code, _, _ = env.cli(t, "jobs", "watch", jobID); code != 130 {
		t.Errorf("watch canceled job exit %d (want 130)", code)
	}
}
