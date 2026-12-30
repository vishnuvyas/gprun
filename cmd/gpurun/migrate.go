package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"gpurun/internal/pb"
)

const migrateUsage = `usage: gpurun jobs migrate ID [--to WORKER] [--force] [--restart] [--migrate-timeout DUR] [--wait-timeout DUR] [--allow-source] [--no-wait]
Moves a RUNNING job to another worker through a checkpoint (DIST.md section 15):
  1. the server tells the job's worker to stop it; the worker raises STOP_REQUESTED for the guest;
  2. the guest finishes its step, commits a checkpoint and exits 75; the worker uploads the checkpoint;
  3. the job is re-queued as a new attempt that resumes from that checkpoint, with its ORIGINAL submit
     time and priority (it keeps its place), not on the source worker, pinned to --to if given.
This is not a failure: the retry budget is not consumed. The package must declare checkpoint support.
  --to WORKER             destination, by name or id (it must be able to run the job: GPU slot, cpu slots,
                          labels, GPU memory ...). The job waits at the front of the queue for it.
  --wait-timeout DUR      how long the re-queued job waits for its destination (default 10m); then the pin
                          and the exclusion of the source are dropped and any suitable worker may take it
  --migrate-timeout DUR   how long the guest gets to checkpoint and stop (default 5m). A guest that never
                          polls control cannot stop. If it does not stop in time the migration is ABORTED and
                          the job keeps running on the source (nothing is lost) ...
  --force                 ... unless --force: then the attempt is killed after --migrate-timeout and the job
                          resumes from its latest EXISTING checkpoint (work since then is lost); with no
                          checkpoint the migration is aborted unless --restart is also given
  --restart               allow starting from scratch: for a package without checkpoint support the attempt
                          is cancelled and the job re-runs from the beginning elsewhere (all progress lost)
  --allow-source          the source worker may take the job back (implied by --to naming it)
  --no-wait               return once the stop was requested; by default the command follows the migration
                          until the job runs on its destination (exit 0) or the migration fails (exit 1)
A paused job is resumed and then stopped (its pause does not follow it).
`

// errMigrationDone ends the event watch of `jobs migrate` once the outcome is known.
var errMigrationDone = errors.New("migration finished")

func cmdJobsMigrate(cf *connFlags, fl *flag.FlagSet, rest []string, stdout, stderr io.Writer) int {
	fl.Usage = func() { fmt.Fprint(stderr, migrateUsage) }
	to := fl.String("to", "", "")
	force := fl.Bool("force", false, "")
	restart := fl.Bool("restart", false, "")
	allowSrc := fl.Bool("allow-source", false, "")
	noWait := fl.Bool("no-wait", false, "")
	var migTO, waitTO secondsFlag
	fl.Var(&migTO, "migrate-timeout", "")
	fl.Var(&waitTO, "wait-timeout", "")
	pos, ok, code := parseInterspersed(fl, rest)
	if !ok {
		return code
	}
	if len(pos) != 1 {
		return usageErr(stderr, "jobs migrate: want exactly one job ID")
	}
	id := pos[0]
	return withClient(cf, stdout, stderr, func(c *clientCtx) int {
		info, err := c.cli.Get(c.ctx, id)
		if err != nil {
			return fail(stderr, rpcErr(err, cf))
		}
		from := info.GetLastEventSeq()
		resp, err := c.cli.Migrate(c.ctx, &pb.MigrateRequest{JobId: id, TargetWorker: *to, Force: *force, Restart: *restart,
			AllowSource: *allowSrc, MigrateTimeoutS: uint32(migTO.secs), WaitTimeoutS: uint32(waitTO.secs)})
		if err != nil {
			return fail(stderr, rpcErr(err, cf))
		}
		fmt.Fprintln(stdout, resp.GetMessage())
		if *noWait {
			return 0
		}
		outcome := 1
		err = c.cli.Watch(c.ctx, id, from, true, func(ev *pb.JobEvent) error {
			line, done, ok := migrationEventLine(ev.GetJson())
			if line != "" {
				fmt.Fprintln(stdout, line)
			}
			if done {
				if ok {
					outcome = 0
				}
				return errMigrationDone
			}
			return nil
		})
		switch {
		case errors.Is(err, errMigrationDone):
			return outcome
		case err != nil:
			if c.ctx.Err() != nil {
				fmt.Fprintf(stderr, "interrupted; the migration continues on the server (gpurun jobs get %s)\n", id)
				return 130
			}
			return fail(stderr, rpcErr(err, cf))
		}
		// The job ended without the migration completing (event stream ended at a terminal status).
		info, err = c.cli.Get(c.ctx, id)
		if err == nil {
			fmt.Fprintf(stdout, "job %s ended: %s\n", id, jobSummary(info, ""))
		}
		return 1
	})
}

// migrationEventLine turns one server event into a progress line for `jobs migrate`: done reports
// the outcome (ok: the job runs on its destination).
func migrationEventLine(js []byte) (line string, done, ok bool) {
	var m struct {
		Type     string  `json:"type"`
		From     string  `json:"from"`
		To       string  `json:"to"`
		Worker   string  `json:"worker"`
		Reason   string  `json:"reason"`
		Detail   string  `json:"detail"`
		Seq      uint64  `json:"seq"`
		CkptSeq  uint64  `json:"checkpoint_seq"`
		Step     uint64  `json:"step"`
		Killed   bool    `json:"killed"`
		Attempt  uint32  `json:"attempt"`
		Deadline string  `json:"deadline"`
		Bytes    float64 `json:"bytes"`
	}
	if json.Unmarshal(js, &m) != nil {
		return "", false, false
	}
	switch m.Type {
	case "migrate_stopping":
		return fmt.Sprintf("  %s: STOP_REQUESTED raised; waiting for the guest to checkpoint and exit", m.Worker), false, false
	case "checkpoint_committed":
		return fmt.Sprintf("  checkpoint #%d committed (step %d, %s)", m.Seq, m.Step, humanSize(uint64(m.Bytes))), false, false
	case "migrate_force_kill":
		return "  " + m.Detail, false, false
	case "migrate_warning":
		return "  warning: " + m.Detail, false, false
	case "migrate_stopped":
		if m.CkptSeq > 0 {
			return fmt.Sprintf("  attempt %d on %s stopped at checkpoint #%d (step %d); the job is re-queued with its original place", m.Attempt, m.From, m.CkptSeq, m.Step), false, false
		}
		return fmt.Sprintf("  attempt %d on %s ended without a checkpoint; the job is re-queued to restart from scratch", m.Attempt, m.From), false, false
	case "migrated":
		return fmt.Sprintf("  %s -> %s: accepted, staging", m.From, m.To), false, false
	case "migrate_pin_dropped":
		return "  " + m.Detail, false, false
	case "migrate_source_lost":
		return "  " + m.Detail, false, false
	case "resumed_on":
		if m.CkptSeq > 0 {
			return fmt.Sprintf("job resumed on %s from checkpoint #%d (step %d): migrated from %s", m.Worker, m.CkptSeq, m.Step, m.From), true, true
		}
		return fmt.Sprintf("job restarted from scratch on %s: migrated from %s", m.Worker, m.From), true, true
	case "migrate_failed":
		return "migration failed: " + m.Reason, true, false
	case "migrate_canceled":
		return "migration ended: " + m.Reason, true, false
	}
	return "", false, false
}

func migrationSummary(m *pb.MigrationInfo) string {
	var s string
	switch m.GetState() {
	case pb.MigrationState_MIGRATION_STOPPING:
		s = fmt.Sprintf("STOPPING on %s (waiting for the guest to checkpoint and exit 75", m.GetSourceWorkerName())
		if d, ok := tsTime(m.GetStopDeadline()); ok {
			s += ", until " + d.Local().Format("15:04:05")
		}
		s += ")"
	case pb.MigrationState_MIGRATION_KILLING:
		s = fmt.Sprintf("KILLING the attempt on %s (it is re-queued once it ended)", m.GetSourceWorkerName())
	case pb.MigrationState_MIGRATION_HANDOFF:
		s = fmt.Sprintf("HANDOFF from %s: queued", m.GetSourceWorkerName())
		if m.GetCheckpointSeq() > 0 {
			s += fmt.Sprintf(", resumes checkpoint #%d (step %d)", m.GetCheckpointSeq(), m.GetCheckpointStep())
		} else {
			s += ", restarts from scratch"
		}
	default:
		return "-"
	}
	if t := m.GetTargetWorker(); t != "" {
		s += "; target " + t
	}
	if m.GetForce() {
		s += "; --force"
	}
	if m.GetRestart() {
		s += "; --restart"
	}
	return s + " (" + m.GetReason() + ")"
}

// attemptsSummary is the "attempts" row of `jobs get`: how many, and what the retry budget has used.
func attemptsSummary(j *pb.JobInfo) string {
	s := fmt.Sprint(j.GetAttempts())
	if n := j.GetAttempts(); n > 1 || j.GetRetriesUsed() > 0 {
		if max := j.GetSpec().GetLimits().GetMaxAttempts(); max > 0 {
			s += fmt.Sprintf(" (retry budget used %d of %d; migrations do not count)", j.GetRetriesUsed(), max)
		} else {
			s += fmt.Sprintf(" (retry budget used %d; migrations do not count)", j.GetRetriesUsed())
		}
	}
	return s
}

// printAttemptHistory lists the attempts of a job that has moved or been retried: worker, the
// checkpoint each started from, how each ended.
func printAttemptHistory(w io.Writer, j *pb.JobInfo) {
	h := j.GetAttemptHistory()
	if len(h) == 0 || (len(h) == 1 && h[0].GetResumedFromSeq() == 0 && h[0].GetEndReason() == "") {
		return
	}
	fmt.Fprintln(w, "attempt history:")
	for _, a := range h {
		start := "fresh start"
		if a.GetResumedFromSeq() > 0 {
			start = fmt.Sprintf("from checkpoint #%d (step %d)", a.GetResumedFromSeq(), a.GetResumedFromStep())
		}
		end := "running"
		if a.GetEnded() != nil {
			end = "ended: " + a.GetEndReason()
			if t, ok := tsTime(a.GetEnded()); ok {
				end += " at " + t.Local().Format("15:04:05")
			}
		}
		when := "-"
		if t, ok := tsTime(a.GetStarted()); ok {
			when = t.Local().Format("15:04:05")
		}
		fmt.Fprintf(w, "  #%d  %-14s started %s  %-26s %s\n", a.GetAttempt(), dash(a.GetWorkerName()), when, start, end)
	}
}

// ---- gpurun workers [list | drain | undrain] ----

func cmdWorkers(args []string, stdout, stderr io.Writer) int {
	var cf connFlags
	top := newFlagSet("workers", stderr, workersUsage)
	cf.bind(top)
	asJSON := top.Bool("json", false, "")
	if ok, code := parseFlags(top, args); !ok {
		return code
	}
	rest := top.Args()
	sub := "list"
	if len(rest) > 0 {
		switch rest[0] {
		case "list", "drain", "undrain":
			sub, rest = rest[0], rest[1:]
		case "-h", "--help", "help":
			fmt.Fprint(stdout, workersUsage)
			return 0
		}
	}
	fl := newFlagSet("workers "+sub, stderr, workersUsage)
	cf.bind(fl)
	switch sub {
	case "list":
		j := fl.Bool("json", *asJSON, "")
		pos, ok, code := parseInterspersed(fl, rest)
		if !ok {
			return code
		}
		if len(pos) != 0 {
			return usageErr(stderr, "workers takes no arguments (did you mean 'workers drain WORKER'?)")
		}
		return withClient(&cf, stdout, stderr, func(c *clientCtx) int {
			ws, err := c.cli.Workers(c.ctx)
			if err != nil {
				return fail(stderr, rpcErr(err, &cf))
			}
			if *j {
				return printJSON(stdout, stderr, &pb.WorkersResponse{Workers: ws})
			}
			printWorkerTable(stdout, ws, time.Now())
			return 0
		})
	case "undrain":
		pos, ok, code := parseInterspersed(fl, rest)
		if !ok {
			return code
		}
		if len(pos) != 1 {
			return usageErr(stderr, "workers undrain: want exactly one worker name or id")
		}
		return withClient(&cf, stdout, stderr, func(c *clientCtx) int {
			r, err := c.cli.DrainWorker(c.ctx, &pb.DrainWorkerRequest{Worker: pos[0], Undrain: true})
			if err != nil {
				return fail(stderr, rpcErr(err, &cf))
			}
			fmt.Fprintln(stdout, r.GetMessage())
			return 0
		})
	}
	// drain
	migrate := fl.Bool("migrate", false, "")
	restart := fl.Bool("restart", false, "")
	force := fl.Bool("force", false, "")
	noWait := fl.Bool("no-wait", false, "")
	waitFor := fl.Duration("timeout", 10*time.Minute, "")
	var migTO secondsFlag
	fl.Var(&migTO, "migrate-timeout", "")
	pos, ok, code := parseInterspersed(fl, rest)
	if !ok {
		return code
	}
	if len(pos) != 1 {
		return usageErr(stderr, "workers drain: want exactly one worker name or id")
	}
	if (*restart || *force) && !*migrate {
		return usageErr(stderr, "workers drain: --restart and --force only make sense with --migrate")
	}
	return withClient(&cf, stdout, stderr, func(c *clientCtx) int {
		r, err := c.cli.DrainWorker(c.ctx, &pb.DrainWorkerRequest{Worker: pos[0], Migrate: *migrate, Restart: *restart, Force: *force, MigrateTimeoutS: uint32(migTO.secs)})
		if err != nil {
			return fail(stderr, rpcErr(err, &cf))
		}
		fmt.Fprintln(stdout, r.GetMessage())
		for _, id := range r.GetMigratingJobIds() {
			fmt.Fprintf(stdout, "  migrating  %s\n", id)
		}
		for _, sk := range r.GetSkipped() {
			fmt.Fprintf(stdout, "  left       %s: %s\n", sk.GetJobId(), sk.GetReason())
		}
		if *noWait || *waitFor <= 0 || len(r.GetRunningJobIds()) == 0 {
			if len(r.GetRunningJobIds()) == 0 {
				fmt.Fprintf(stdout, "worker %s is empty\n", r.GetWorkerName())
			}
			return 0
		}
		return waitDrained(c, &cf, r.GetWorkerId(), r.GetWorkerName(), *waitFor, stdout, stderr)
	})
}

// waitDrained polls until the worker has no jobs left (exit 0) or the timeout passes (exit 1).
func waitDrained(c *clientCtx, cf *connFlags, id, name string, d time.Duration, stdout, stderr io.Writer) int {
	deadline := time.After(d)
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	last := ""
	for {
		ws, err := c.cli.Workers(c.ctx)
		if err != nil {
			return fail(stderr, rpcErr(err, cf))
		}
		var left []string
		for _, w := range ws {
			if w.GetWorkerId() != id {
				continue
			}
			mig := map[string]bool{}
			for _, m := range w.GetMigratingJobIds() {
				mig[m] = true
			}
			for _, j := range w.GetRunningJobIds() {
				if mig[j] {
					j += " (migrating)"
				}
				left = append(left, j)
			}
		}
		sort.Strings(left)
		if len(left) == 0 {
			fmt.Fprintf(stdout, "worker %s is empty\n", name)
			return 0
		}
		if cur := strings.Join(left, ", "); cur != last {
			fmt.Fprintf(stdout, "%d job(s) left on %s: %s\n", len(left), name, cur)
			last = cur
		}
		select {
		case <-c.ctx.Done():
			return 130
		case <-deadline:
			fmt.Fprintf(stderr, "gpurun: worker %s still has %d job(s) after %s: %s\n", name, len(left), d, strings.Join(left, ", "))
			return 1
		case <-tick.C:
		}
	}
}
