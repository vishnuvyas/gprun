package storetest

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"gpurun/internal/pb"
	"gpurun/internal/store"
)

const crashEnv = "GPURUN_STORETEST_CRASH_DIR"

// CrashChild is the body of the child process of the crash test. A backend's test file must have
//
//	func TestCrashChild(t *testing.T) { storetest.CrashChild(t, factory) }
//
// which does nothing in a normal run. In the child it opens the store in $GPURUN_STORETEST_CRASH_DIR
// and writes forever: for every job n it PutJobs a QUEUED record (n is printed as "job n" only after
// PutJob returned, i.e. after the store promised durability), appends a few events, PutJobs the
// record again as RUNNING ("state n" afterwards) and so on, until the parent kills it with SIGKILL.
func CrashChild(t *testing.T, f Factory) {
	dir := os.Getenv(crashEnv)
	if dir == "" {
		t.Skip("only runs as the crash-test child")
	}
	s := f(t, dir)
	w := bufio.NewWriter(os.Stdout)
	say := func(format string, a ...any) {
		fmt.Fprintf(w, format+"\n", a...)
		w.Flush()
	}
	// continue after the jobs earlier children wrote (ids are contiguous: job n+1 is only started
	// after job n's second PutJob returned)
	start := 0
	if recs, err := s.LoadJobs(); err == nil {
		for _, r := range recs {
			if strings.HasPrefix(r.ID(), "crash-0") {
				start++
			}
		}
	}
	say("ready")
	for n := start; ; n++ {
		id := fmt.Sprintf("crash-%06d", n)
		r := Rec(id, time.Duration(n)*time.Millisecond, pb.JobStatus_QUEUED, int32(n%5))
		if err := s.PutJob(r); err != nil {
			say("error %v", err)
			os.Exit(3)
		}
		say("job %d", n)
		for k := 0; k < 5; k++ {
			if _, err := s.AppendEvent(id, 0, []byte(fmt.Sprintf(`{"n":%d,"k":%d}`, n, k))); err != nil {
				say("error %v", err)
				os.Exit(3)
			}
		}
		r2 := Rec(id, time.Duration(n)*time.Millisecond, pb.JobStatus_RUNNING, int32(n%5))
		r2.Attempt = 2
		if err := s.PutJob(r2); err != nil {
			say("error %v", err)
			os.Exit(3)
		}
		say("state %d", n) // all 5 events are durable now: PutJob persists the events before it
	}
}

// RunCrash kills a writer process with SIGKILL while it is mid-write, several times in a row on the
// same directory, and checks after each reopen that nothing acknowledged was lost and that the
// store is consistent. childTest is the name of the backend's CrashChild test function.
func RunCrash(t *testing.T, childTest string, f Factory, rounds int) {
	dir := t.TempDir()
	ackedJobs := map[int]bool{}
	acked := -1              // highest job n whose PutJob returned in some child
	stated := map[int]bool{} // jobs whose second PutJob (and so its 5 events) returned
	for round := 0; round < rounds; round++ {
		cmd := exec.Command(os.Args[0], "-test.run=^"+childTest+"$", "-test.v")
		cmd.Env = append(os.Environ(), crashEnv+"="+dir)
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(out)
		target := 40 + 40*round // job number to reach before the kill (jobs accumulate across rounds)
		lastJob, statePut := -1, -1
		for sc.Scan() {
			line := sc.Text()
			var n int
			switch {
			case strings.HasPrefix(line, "error"):
				t.Fatalf("child: %s", line)
			case strings.HasPrefix(line, "job "):
				n, _ = strconv.Atoi(strings.TrimPrefix(line, "job "))
				lastJob = n
				ackedJobs[n] = true
				if n > acked {
					acked = n
				}
			case strings.HasPrefix(line, "state "):
				n, _ = strconv.Atoi(strings.TrimPrefix(line, "state "))
				stated[n] = true
				statePut = n
			}
			if statePut >= target {
				break
			}
		}
		// The child keeps writing while we stop reading (its stdout pipe has room for thousands of
		// lines), so the kill lands in the middle of whatever it is doing, not at a quiet point.
		time.Sleep(time.Duration(3+7*round) * time.Millisecond)
		cmd.Process.Signal(syscall.SIGKILL)
		cmd.Wait()
		if lastJob < 0 {
			t.Fatal("child never acknowledged a job")
		}
		// reopen and verify
		s := f(t, dir)
		recs, err := s.LoadJobs()
		if err != nil {
			t.Fatalf("round %d: reopen/load after SIGKILL: %v", round, err)
		}
		have := map[string]*store.JobRecord{}
		for _, r := range recs {
			have[r.ID()] = r
		}
		for _, r := range recs { // everything on disk, acknowledged or not, must be self-consistent
			var seq uint64
			if _, err := s.ReadEvents(r.ID(), 0, func(ev store.Event) error {
				seq++
				if ev.Seq != seq {
					return fmt.Errorf("gap at %d", ev.Seq)
				}
				return nil
			}); err != nil && seq > 0 {
				t.Fatalf("round %d: events of %s: %v", round, r.ID(), err)
			}
			if r.Events != seq {
				t.Fatalf("round %d: %s Events=%d but %d readable", round, r.ID(), r.Events, seq)
			}
		}
		for n := 0; n <= acked; n++ {
			id := fmt.Sprintf("crash-%06d", n)
			r := have[id]
			if r == nil {
				if !ackedJobs[n] {
					continue // an earlier child's partial job numbering gap
				}
				t.Fatalf("round %d: acknowledged job %s lost after SIGKILL (have %d jobs)", round, id, len(have))
			}
			if stated[n] && (r.Info.Status != pb.JobStatus_RUNNING || r.Attempt != 2 || r.Events != 5) {
				t.Fatalf("round %d: job %s after its second PutJob: status %v attempt %d events %d", round, id, r.Info.Status, r.Attempt, r.Events)
			}
		}
		// the store is writable again
		if _, err := s.AppendEvent("crash-after", 0, []byte(`{"after":"crash"}`)); err != nil {
			t.Fatalf("round %d: append after recovery: %v", round, err)
		}
		if err := s.Sync(); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		t.Logf("round %d: killed after job %d acknowledged; %d acknowledged jobs, %d jobs on disk (%d written but not yet acknowledged), all consistent", round, lastJob, acked+1, len(have), len(have)-acked-1)
	}
}
