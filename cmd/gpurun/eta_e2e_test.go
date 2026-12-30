package main

import (
	"encoding/json"
	"math"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"gpurun/internal/pb"
)

// etaSizeGuest is a CPU-only guest whose runtime is proportional to the size of its input: it
// "works" 1 ms per KiB under /in. The estimator should learn that from a handful of runs.
const etaSizeGuest = `package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

func main() {
	var total int64
	filepath.WalkDir("/in", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if st, e := d.Info(); e == nil {
				total += st.Size()
			}
		}
		return nil
	})
	time.Sleep(time.Duration(total/1024) * time.Millisecond)
	os.WriteFile("/out/r.txt", []byte("done"), 0o644)
}
`

func kib(n int) string { return strings.Repeat("x", n*1024) }

// Six jobs of a guest with runtime proportional to input size: the sixth job's prior must be
// within a sane factor of its actual runtime, say so in the CLI, and show up in eta-report.
func TestE2ERuntimeEstimateLearnsFromHistory(t *testing.T) {
	tar := slotGuestPackage(t, "etasize", etaSizeGuest)
	env := startE2E(t, true)
	work := t.TempDir()
	sizes := []int{100, 250, 400, 600, 800, 500} // KiB; the last one is the one we predict
	var lastID string
	var firstOut string
	for i, kb := range sizes {
		in := writeFile(t, work, "in.bin", kib(kb))
		out := filepath.Join(work, "out", string(rune('a'+i)))
		code, so, se := env.cli(t, "submit", tar, "--input", "d.bin="+in, "--wait", "--out", out)
		if code != 0 {
			t.Fatalf("job %d: %d\n%s\n%s", i+1, code, so, se)
		}
		lastID = strings.Fields(so)[0]
		if i == 0 {
			firstOut = se
		}
		if i == len(sizes)-1 {
			if !regexp.MustCompile(`estimated runtime: ~\S+ \(p80 ~\S+; history-regression, 5 runs, confidence low\)`).MatchString(se) {
				t.Errorf("submit should print the estimate with its basis and confidence:\n%s", se)
			}
			if !strings.Contains(se, "active=") || !strings.Contains(se, "estimated ~") {
				t.Errorf("--wait summary should compare actual and estimate:\n%s", se)
			}
		}
	}
	// the first job had nothing to go on but the input size: a heuristic, labelled as such
	if !strings.Contains(firstOut, "estimated runtime: ~") || !strings.Contains(firstOut, "heuristic") || !strings.Contains(firstOut, "confidence low") {
		t.Errorf("first job's estimate:\n%s", firstOut)
	}

	info, err := env.client(t).Get(t.Context(), lastID)
	if err != nil {
		t.Fatal(err)
	}
	prior, actual := info.GetEta().GetPrior(), info.GetEta().GetActualActiveS()
	if !prior.GetKnown() || prior.GetBasis() != "history-regression" || prior.GetNSamples() != 5 {
		t.Fatalf("prior of the 6th job: %+v", prior)
	}
	if actual < 0.3 || actual > 3 {
		t.Fatalf("a 500 KiB job should run ~0.5 s of active time, got %.3f", actual)
	}
	if ratio := prior.GetP50Seconds() / actual; ratio < 0.6 || ratio > 1.7 {
		t.Errorf("prior p50 %.3fs vs actual %.3fs (ratio %.2f): not within a sane factor", prior.GetP50Seconds(), actual, ratio)
	}
	if prior.GetP80Seconds() <= prior.GetP50Seconds() {
		t.Errorf("p80 %.3f must exceed p50 %.3f", prior.GetP80Seconds(), prior.GetP50Seconds())
	}
	t.Logf("6th job: prior p50 %.3fs p80 %.3fs, actual %.3fs (%d runs, %s)", prior.GetP50Seconds(), prior.GetP80Seconds(), actual, prior.GetNSamples(), prior.GetConfidence())

	// jobs get shows the detail
	code, so, _ := env.cli(t, "jobs", "get", lastID)
	if code != 0 || !strings.Contains(so, "est. runtime:") || !strings.Contains(so, "history-regression") || !strings.Contains(so, "actual:") {
		t.Errorf("jobs get:\n%s", so)
	}
	// jobs list has an ETA column ("-" for finished jobs)
	code, so, _ = env.cli(t, "jobs", "list")
	if code != 0 || !strings.Contains(strings.SplitN(so, "\n", 2)[0], " ETA ") {
		t.Errorf("jobs list header:\n%s", so)
	}

	// eta-report: the prior stage of the package, with MAPE / bias / p80 coverage
	code, so, se := env.cli(t, "eta-report", "--package", "etasize")
	if code != 0 {
		t.Fatalf("eta-report: %d %s", code, se)
	}
	for _, want := range []string{"PACKAGE", "MAPE", "BIAS", "P80 COVERAGE", "etasize", "prior", "history-regression", "heuristic"} {
		if !strings.Contains(so, want) {
			t.Errorf("eta-report output lacks %q:\n%s", want, so)
		}
	}
	code, so, _ = env.cli(t, "eta-report", "--json")
	var rep struct {
		Runs int
		Rows []map[string]any
	}
	if code != 0 || json.Unmarshal([]byte(so), &rep) != nil || rep.Runs != 6 || len(rep.Rows) < 2 {
		t.Errorf("eta-report --json: %d %s", code, so)
	}
	for _, row := range rep.Rows {
		if row["stage"] == "prior" && row["basis"] == "history-regression" {
			if mape, _ := row["mape"].(float64); math.IsNaN(mape) || mape > 1.0 {
				t.Errorf("regression prior MAPE %v is absurd: %v", mape, row)
			}
		}
	}
	if code, so, _ = env.cli(t, "eta-report", "--package", "nope"); code != 0 || !strings.Contains(so, "no scored runs") && !strings.Contains(so, "no finished runs") {
		t.Errorf("unknown package: %d %q", code, so)
	}
}

// Queue estimates through the CLI: a queued job behind a running one shows "starts ~Ns" in the list
// and a start/finish estimate in jobs get; a job nobody can estimate shows "?".
func TestE2EQueueEtaInCLI(t *testing.T) {
	tar := slotGuestPackage(t, "etasize", etaSizeGuest)
	env := startE2E(t, true)
	work := t.TempDir()
	// teach the estimator: 3 short runs
	for i, kb := range []int{100, 200, 400} {
		in := writeFile(t, work, "in.bin", kib(kb))
		if code, so, se := env.cli(t, "submit", tar, "--input", "d.bin="+in, "--wait", "--out", filepath.Join(work, "o", string(rune('a'+i)))); code != 0 {
			t.Fatalf("%d %s %s", code, so, se)
		}
	}
	big := writeFile(t, work, "big.bin", kib(2500))
	small := writeFile(t, work, "small.bin", kib(300))
	code, so, _ := env.cli(t, "submit", tar, "--input", "d.bin="+big)
	if code != 0 {
		t.Fatal(so)
	}
	bigID := strings.TrimSpace(so)
	code, so, se := env.cli(t, "submit", tar, "--input", "d.bin="+small)
	if code != 0 {
		t.Fatal(so, se)
	}
	smallID := strings.TrimSpace(so)
	if !strings.Contains(se, "queue estimate:") {
		t.Logf("the second job may have been offered already: %s", se)
	}
	// wait until the big job runs and has reported; then the small one is queued behind it
	deadline := time.Now().Add(20 * time.Second)
	var qinfo *pb.JobInfo
	for time.Now().Before(deadline) {
		b, _ := env.client(t).Get(t.Context(), bigID)
		s, _ := env.client(t).Get(t.Context(), smallID)
		if b.GetStatus() == pb.JobStatus_RUNNING && b.GetEta().GetLive() != nil && s.GetStatus() == pb.JobStatus_QUEUED {
			qinfo = s
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if qinfo == nil {
		t.Skip("could not catch the second job queued behind the running one (timing)")
	}
	q := qinfo.GetEta().GetQueue()
	if !q.GetKnown() || q.GetStartP50S() <= 0 || q.GetStartP50S() > 10 || !q.GetFinishKnown() || q.GetFinishP50S() <= q.GetStartP50S() {
		t.Errorf("queue eta: %+v", q)
	}
	code, so, _ = env.cli(t, "jobs", "list", "--status", "queued")
	if code != 0 || !regexp.MustCompile(`starts (now|~\d+s)`).MatchString(so) {
		t.Errorf("jobs list should show when the queued job starts:\n%s", so)
	}
	code, so, _ = env.cli(t, "jobs", "get", smallID)
	if code != 0 || !strings.Contains(so, "eta:") || !strings.Contains(so, "starts") || !strings.Contains(so, "confidence") {
		t.Errorf("jobs get on a queued job:\n%s", so)
	}
	code, so, _ = env.cli(t, "jobs", "get", bigID)
	if code != 0 || !strings.Contains(so, "left") && !strings.Contains(so, "est. runtime") {
		t.Errorf("jobs get on the running job:\n%s", so)
	}
}

func TestE2EExpectedDurationHint(t *testing.T) {
	tar := slotGuestPackage(t, "etasize", etaSizeGuest)
	env := startE2E(t, true)
	work := t.TempDir()
	in := writeFile(t, work, "in.bin", kib(100))
	code, so, se := env.cli(t, "submit", tar, "--input", "d.bin="+in, "--expected-duration", "90m")
	if code != 0 {
		t.Fatal(so, se)
	}
	if !strings.Contains(se, "estimated runtime: ~1.5h (p80 ~2.3h; hint") || !strings.Contains(se, "confidence low") {
		t.Errorf("the hint should be used and labelled as a hint:\n%s", se)
	}
	if code, _, se = env.cli(t, "submit", tar, "--expected-duration", "soon"); code != 2 || !strings.Contains(se, "want seconds or a duration") {
		t.Errorf("bad duration: %d %s", code, se)
	}
}
