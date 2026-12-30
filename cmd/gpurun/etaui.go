package main

import (
	"fmt"
	"io"
	"math"
	"strings"
	"text/tabwriter"
	"time"

	"gpurun/internal/pb"
)

// Rendering of runtime estimates (DIST.md section 15). Estimates are shown with a "~" and at most
// two significant figures; an unknown ingredient is shown as "?" or "unknown", never as a number.

// approxDur renders seconds as "~45s", "~12m", "~2.5h", "~3d".
func approxDur(sec float64) string {
	switch {
	case math.IsNaN(sec) || math.IsInf(sec, 0) || sec < 0:
		return "?"
	case sec < 10:
		return fmt.Sprintf("~%.0fs", math.Max(math.Round(sec), 1))
	case sec < 90:
		return fmt.Sprintf("~%.0fs", 5*math.Round(sec/5))
	case sec < 90*60:
		return fmt.Sprintf("~%.0fm", math.Round(sec/60))
	case sec < 48*3600:
		h := sec / 3600
		if h < 10 {
			return fmt.Sprintf("~%.1fh", math.Round(h*10)/10)
		}
		return fmt.Sprintf("~%.0fh", math.Round(h))
	}
	return fmt.Sprintf("~%.0fd", math.Round(sec/86400))
}

// etaCell is the ETA column of `gpurun jobs list`: time left for a running job, "starts ~12m" for a
// queued one, "?" when it cannot be said, "-" once finished.
func etaCell(j *pb.JobInfo, now time.Time) string {
	e := j.GetEta()
	switch j.GetStatus() {
	case pb.JobStatus_QUEUED:
		q := e.GetQueue()
		if q == nil || !q.GetKnown() {
			return "?"
		}
		if q.GetStartP50S() < 1 {
			return "starts now"
		}
		return "starts " + approxDur(q.GetStartP50S())
	case pb.JobStatus_RUNNING, pb.JobStatus_UPLOADING, pb.JobStatus_STAGING, pb.JobStatus_OFFERED, pb.JobStatus_PAUSING, pb.JobStatus_PAUSED:
		if j.GetStatus() == pb.JobStatus_PAUSING || j.GetStatus() == pb.JobStatus_PAUSED {
			return "paused"
		}
		if l := e.GetLive(); l != nil && l.GetRemainingKnown() {
			rem := l.GetRemainingP50S()
			if t, ok := tsTime(l.GetReported()); ok { // age the report: it is up to 30 s old
				rem = math.Max(rem-math.Max(now.Sub(t).Seconds(), 0), 0)
			}
			if rem < 1 {
				return "finishing"
			}
			return approxDur(rem) + " left"
		}
		return "?"
	}
	return "-"
}

func conf(s string) string {
	if s == "" {
		return "low"
	}
	return s
}

// estimateLine describes a runtime prior: "~12m (p80 ~20m; history-regression, 14 runs, confidence medium)".
func estimateLine(p *pb.EtaEstimate) string {
	if !p.GetKnown() {
		d := p.GetDetail()
		if d == "" {
			d = "no estimate"
		}
		return "unknown (" + d + ")"
	}
	runs := ""
	if p.GetNSamples() > 0 {
		runs = fmt.Sprintf(", %d run%s", p.GetNSamples(), plural(int(p.GetNSamples())))
	}
	return fmt.Sprintf("%s (p80 %s; %s%s, confidence %s)", approxDur(p.GetP50Seconds()), approxDur(p.GetP80Seconds()), p.GetBasis(), runs, conf(p.GetConfidence()))
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// queueLine describes a queue estimate.
func queueLine(q *pb.QueueEta) string {
	if q == nil {
		return ""
	}
	if !q.GetKnown() {
		return "start unknown (" + q.GetDetail() + ")"
	}
	var b strings.Builder
	if q.GetStartP50S() < 1 && q.GetStartP80S() < 1 {
		b.WriteString("starts now")
	} else {
		fmt.Fprintf(&b, "starts %s (p80 %s)", approxDur(q.GetStartP50S()), approxDur(q.GetStartP80S()))
	}
	if q.GetFinishKnown() {
		fmt.Fprintf(&b, ", finishes %s (p80 %s)", approxDur(q.GetFinishP50S()), approxDur(q.GetFinishP80S()))
	} else {
		b.WriteString(", finish unknown (its own runtime cannot be estimated)")
	}
	fmt.Fprintf(&b, "; confidence %s", conf(q.GetConfidence()))
	return b.String()
}

// liveLine describes the latest live report of a running job.
func liveLine(l *pb.JobProgress, now time.Time) string {
	if l == nil {
		return ""
	}
	var parts []string
	if l.GetRemainingKnown() {
		rem, rem80 := l.GetRemainingP50S(), l.GetRemainingP80S()
		if t, ok := tsTime(l.GetReported()); ok {
			age := math.Max(now.Sub(t).Seconds(), 0)
			rem, rem80 = math.Max(rem-age, 0), math.Max(rem80-age, 0)
		}
		parts = append(parts, fmt.Sprintf("%s left (p80 %s)", approxDur(rem), approxDur(math.Max(rem80, rem))))
	} else {
		parts = append(parts, "remaining time unknown")
	}
	if l.GetHasFraction() {
		parts = append(parts, fmt.Sprintf("%.0f%% done", 100*l.GetFraction()))
	}
	parts = append(parts, fmt.Sprintf("%s of active run time", approxDur(l.GetElapsedActiveS())))
	if l.GetPausedS() > 1 {
		parts = append(parts, fmt.Sprintf("%s paused (not counted)", approxDur(l.GetPausedS())))
	}
	s := strings.Join(parts, ", ") + "; basis " + l.GetBasis()
	if t, ok := tsTime(l.GetReported()); ok {
		s += ", reported " + humanDuration(now.Sub(t)) + " ago"
	}
	return s
}

// printEtaDetail adds the ETA rows of `jobs get`.
func printEtaDetail(tw io.Writer, j *pb.JobInfo, now time.Time) {
	e := j.GetEta()
	if e == nil {
		return
	}
	row := func(k string, v any) { fmt.Fprintf(tw, "%s:\t%v\n", k, v) }
	switch {
	case j.GetStatus() == pb.JobStatus_QUEUED && e.GetQueue() != nil:
		row("eta", queueLine(e.GetQueue()))
		if d := e.GetQueue().GetDetail(); d != "" && e.GetQueue().GetKnown() {
			row("eta basis", e.GetQueue().GetBasis()+"; "+d)
		}
	case e.GetLive() != nil && !isTerminal(j.GetStatus()):
		row("eta", liveLine(e.GetLive(), now))
	}
	if p := e.GetPrior(); p != nil {
		row("est. runtime", estimateLine(p))
		if d := p.GetDetail(); d != "" && p.GetKnown() {
			row("est. detail", d)
		}
	}
	if isTerminal(j.GetStatus()) && e.GetActualActiveS() > 0 {
		msg := fmt.Sprintf("ran %s of active time", approxDur(e.GetActualActiveS()))
		if p := e.GetPrior(); p.GetKnown() {
			within := "within"
			if e.GetActualActiveS() > p.GetP80Seconds() {
				within = "beyond"
			}
			msg += fmt.Sprintf(" (estimate was %s, p80 %s: %s p80)", approxDur(p.GetP50Seconds()), approxDur(p.GetP80Seconds()), within)
		}
		row("actual", msg)
	}
}

// etaSubmitLines are the estimate lines `gpurun submit` prints after queueing a job.
func etaSubmitLines(j *pb.JobInfo, now time.Time) []string {
	e := j.GetEta()
	var out []string
	if p := e.GetPrior(); p != nil {
		out = append(out, "estimated runtime: "+estimateLine(p))
	}
	if j.GetStatus() == pb.JobStatus_QUEUED && e.GetQueue() != nil {
		out = append(out, "queue estimate: "+queueLine(e.GetQueue()))
	}
	return out
}

func pct(v float64) string { return fmt.Sprintf("%.0f%%", 100*v) }

func signedPct(v float64) string { return fmt.Sprintf("%+.0f%%", 100*v) }

const etaReportUsage = `usage: gpurun eta-report [--server HOST:PORT ...] [--package NAME] [--json]
Compares the server's runtime estimates with what finished jobs really took, per package, per kind
of estimate (basis) and per stage:
  prior    the estimate made when the job started (basis: history-regression, history-same-package,
           hint, heuristic)
  live25/50/75   the live prediction of the TOTAL runtime when the job was 25/50/75 % done (jobs
           whose guest reports progress with heartbeat(step, total) only)
Columns: N runs scored; MAPE = mean absolute error as a share of the actual time; BIAS = mean signed
error (+ means estimates were too long, - too short); P80 = share of runs that finished within the
predicted p80 (it should be near 80 %; prior stage only).
Needs the sqlite store (run history); with --store files there is nothing to report.
`

func printEtaReport(w io.Writer, r *pb.EtaReportResponse) {
	if len(r.GetRows()) == 0 {
		msg := r.GetNote()
		if msg == "" {
			msg = "no scored runs yet"
		}
		fmt.Fprintln(w, msg)
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "PACKAGE\tSTAGE\tBASIS\tN\tMAPE\tBIAS\tP80 COVERAGE\tNOTE")
	for _, x := range r.GetRows() {
		cov, note := "-", ""
		if x.GetHasCoverage() {
			cov = pct(x.GetP80Coverage())
		}
		if x.GetN() < 10 {
			note = "few runs: not conclusive"
		}
		basis := x.GetBasis()
		if basis == "" {
			basis = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\n", x.GetPackage(), x.GetStage(), basis, x.GetN(), pct(x.GetMape()), signedPct(x.GetBias()), cov, note)
	}
	tw.Flush()
	fmt.Fprintf(w, "%d finished run(s) in the history. BIAS +: estimates too long; -: too short. P80 should be about 80%%.\n", r.GetRuns())
	if n := r.GetNote(); n != "" {
		fmt.Fprintln(w, n)
	}
}

func cmdEtaReport(args []string, stdout, stderr io.Writer) int {
	var cf connFlags
	fl := newFlagSet("eta-report", stderr, etaReportUsage)
	cf.bind(fl)
	pkgName := fl.String("package", "", "")
	asJSON := fl.Bool("json", false, "")
	if ok, code := parseFlags(fl, args); !ok {
		return code
	}
	if fl.NArg() != 0 {
		return usageErr(stderr, "eta-report takes no arguments")
	}
	return withClient(&cf, stdout, stderr, func(c *clientCtx) int {
		r, err := c.cli.EtaReport(c.ctx, *pkgName)
		if err != nil {
			return fail(stderr, rpcErr(err, &cf))
		}
		if *asJSON {
			return printJSON(stdout, stderr, r)
		}
		printEtaReport(stdout, r)
		return 0
	})
}
