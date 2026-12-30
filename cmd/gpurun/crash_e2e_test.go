package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestHelperServe turns the test binary into `gpurun <args>` for the kill -9 test below.
func TestHelperServe(t *testing.T) {
	args := os.Getenv("GPURUN_HELPER_ARGS")
	if args == "" {
		t.Skip("helper process only")
	}
	os.Exit(realMain(strings.Split(args, "\x1f"), os.Stdout, os.Stderr))
}

type serverProc struct {
	cmd  *exec.Cmd
	addr string
}

func startServerProc(t *testing.T, dataDir, tokFile string) *serverProc {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot listen on loopback: %v", err)
	}
	addr := l.Addr().String()
	l.Close()
	args := []string{"serve", "--data-dir", dataDir, "--listen", addr, "--token-file", tokFile, "--no-http"}
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperServe$")
	cmd.Env = append(os.Environ(), "GPURUN_HELPER_ARGS="+strings.Join(args, "\x1f"))
	stderr, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(stderr)
		once := sync.Once{}
		for sc.Scan() {
			if strings.Contains(sc.Text(), "listening") {
				once.Do(func() { close(ready) })
			}
		}
	}()
	select {
	case <-ready:
	case <-time.After(30 * time.Second):
		cmd.Process.Kill()
		t.Fatal("server process did not start")
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	return &serverProc{cmd: cmd, addr: addr}
}

func (s *serverProc) kill9() {
	s.cmd.Process.Signal(syscall.SIGKILL)
	s.cmd.Wait()
}

// A real `gpurun serve` process is SIGKILLed while submitters are mid-Submit; after a restart every
// job whose Submit was acknowledged is there, queued, in priority order, and the database passes
// db-check. (The store-level version of this is storetest.RunCrash.)
func TestKill9ServerKeepsAcknowledgedSubmits(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e skipped in -short mode")
	}
	cpuTar := slotGuestPackage(t, "slotcpu", slotCPUGuest)
	dir := t.TempDir()
	tok := writeFile(t, dir, "tok", "kill-test-token\n")
	data := filepath.Join(dir, "data")
	cli := func(addr string, args ...string) (int, string, string) {
		full := append([]string{args[0], "--server", addr, "--insecure", "--token-file", tok}, args[1:]...)
		var so, se bytes.Buffer
		code := realMain(full, &so, &se)
		return code, so.String(), se.String()
	}

	srv := startServerProc(t, data, tok)
	var mu sync.Mutex
	acked := map[string]int{} // job id -> priority
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				prio := (w*7+i*3)%11 - 5
				code, so, _ := cli(srv.addr, "submit", cpuTar, "--priority", itoa(prio), "--", "10")
				if code != 0 {
					return // the server died under us: this submit was not acknowledged
				}
				mu.Lock()
				acked[strings.TrimSpace(so)] = prio
				mu.Unlock()
			}
		}()
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		mu.Lock()
		n := len(acked)
		mu.Unlock()
		if n >= 25 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(15 * time.Millisecond) // land the kill among in-flight submits
	srv.kill9()
	close(stop)
	wg.Wait()
	mu.Lock()
	n := len(acked)
	mu.Unlock()
	if n < 10 {
		t.Fatalf("only %d submits were acknowledged before the kill", n)
	}

	srv2 := startServerProc(t, data, tok)
	code, so, se := cli(srv2.addr, "jobs", "list", "--json", "--limit", "5000")
	if code != 0 {
		t.Fatalf("list: %d %s", code, se)
	}
	var r struct{ Jobs []listedJob }
	if err := json.Unmarshal([]byte(so), &r); err != nil {
		t.Fatal(err)
	}
	have := map[string]listedJob{}
	for _, j := range r.Jobs {
		have[j.JobID] = j
	}
	for id, prio := range acked {
		j, ok := have[id]
		if !ok {
			t.Fatalf("acknowledged job %s lost by kill -9 (%d acked, %d on disk)", id, n, len(have))
		}
		if j.Status != "QUEUED" || j.Priority != prio {
			t.Fatalf("job %s after restart: %s priority %d, want QUEUED %d", id, j.Status, j.Priority, prio)
		}
	}
	// queue order: priority desc, then submit order (ids embed the submit time)
	var order []listedJob
	for _, j := range r.Jobs {
		if j.Status == "QUEUED" {
			order = append(order, j)
		}
	}
	for a := 0; a < len(order); a++ {
		for b := a + 1; b < len(order); b++ {
			if order[a].QueuePosition > order[b].QueuePosition {
				order[a], order[b] = order[b], order[a]
			}
		}
	}
	for i := 1; i < len(order); i++ {
		if order[i-1].Priority < order[i].Priority {
			t.Fatalf("queue not in priority order at %d: %d then %d", i, order[i-1].Priority, order[i].Priority)
		}
	}
	t.Logf("kill -9 with %d acknowledged submits: all %d present after restart (%d jobs on disk), queue in priority order", n, n, len(have))
	// the database is healthy (db-check also works while the server runs)
	var dso, dse bytes.Buffer
	if c := realMain([]string{"db-check", "--data-dir", data}, &dso, &dse); c != 0 || !strings.Contains(dso.String(), "integrity     ok") {
		t.Fatalf("db-check: %d\n%s\n%s", c, dso.String(), dse.String())
	}
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}
