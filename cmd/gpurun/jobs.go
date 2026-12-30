package main

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"gpurun/internal/pb"
)

const jobsUsage = `usage: gpurun jobs [--server HOST:PORT ...] <command>
  list   [--status S,...] [--name PREFIX] [--limit N] [--json]   list jobs, newest first (PRIO; QUEUED #n = queue position)
  get    ID [--json]                                              show one job
  watch  ID [--from SEQ] [--no-follow]                            replay and follow a job's events;
                                                                  exits with the job's exit code once it ended
  cancel ID                                                       cancel a job
  pause  ID [--pause-timeout DUR]                                 block the guest at its next host call (PAUSING, then
                                                                  PAUSED); slots stay held, the timeout and watchdog clocks stop.
                                                                  --pause-timeout (alias --timeout): give up (the job runs on) if the guest
                                                                  makes no host call within DUR (a CPU-bound guest cannot be paused)
  resume ID                                                       undo pause
  checkpoint ID [--wait DUR]                                      ask the guest for a checkpoint at its next safe point;
                                                                  --wait waits for it to be committed and uploaded
  checkpoints ID [--json]                                         list the checkpoints the server holds (seq, step, size, age)
  priority ID <N | +N | -N | top | bottom>                        change a job's queue priority (higher runs first):
                                                                  N sets it, +N/-N add to it, top = one above the highest
                                                                  queued priority, bottom = one below the lowest
  migrate ID [--to WORKER] [--force] [--restart] [--migrate-timeout DUR] [--wait-timeout DUR] [--allow-source] [--no-wait]
                                                                  move a running job to another worker through a checkpoint:
                                                                  the guest is asked to stop (STOP_REQUESTED), checkpoints and
                                                                  exits 75, and the job resumes elsewhere in its original queue
                                                                  place. See 'gpurun jobs migrate -h'
  fetch  ID [--out DIR]                                           download a finished job's outputs
The ETA column (and "get") shows time left for a running job ("~12m left"), "starts ~12m" for a queued one
and "?" when the estimate has an unknown ingredient; estimates are never exact: see "gpurun eta-report".
Connection flags (--server, --token-file, --tls-ca, --tls-server-name, --insecure) go before or after
the command; defaults come from $GPURUN_SERVER and $GPURUN_TOKEN.
Statuses: queued, offered, staging, running, uploading, succeeded, failed, canceled, pausing, paused.
`

const workersUsage = `usage: gpurun workers [--server HOST:PORT ...] [list] [--json]
       gpurun workers drain WORKER [--migrate] [--restart] [--force] [--migrate-timeout DUR] [--timeout DUR] [--no-wait]
       gpurun workers undrain WORKER
list (the default) shows the workers registered with the server: GPU and cores, CPU SLOTS and GPU SLOTS
as used/total (a job holds 1 cpu slot, more if it asked, plus a gpu slot if it needs a GPU), memory,
running jobs; a worker that takes no new work shows "(draining)". --json prints the same data with
cpu_slots_total/free and gpu_slots_total/free per worker and each worker's gpu_slots.

drain stops offering work to WORKER (a name or an id). Jobs already running there finish where they are,
unless --migrate: every running job whose package supports checkpoints is then moved away (as in
'gpurun jobs migrate': the guest checkpoints and exits 75, the job resumes on any other suitable worker,
or waits in the queue if there is none) and the command reports when the worker is empty. Jobs that
cannot be migrated are listed and left to finish; with --restart they are cancelled and re-run from
scratch elsewhere instead (their progress is lost). --force kills a guest that does not stop within
--migrate-timeout (default 5m) and resumes it from its latest existing checkpoint (jobs with no checkpoint
keep running). --timeout DUR (default 10m, 0 = do not wait) is how long this command waits for the worker
to become empty; it exits 1 if jobs are left. The drain itself stays in force until 'workers undrain' (it
does not survive a server restart). A worker that is shutting down (SIGTERM, or Ctrl-C of 'gpurun client'
without --finish-jobs) does the same for its checkpoint-capable jobs by itself.
`

func cmdJobs(args []string, stdout, stderr io.Writer) int {
	var cf connFlags
	top := newFlagSet("jobs", stderr, jobsUsage)
	cf.bind(top)
	if ok, code := parseFlags(top, args); !ok {
		return code
	}
	rest := top.Args()
	if len(rest) == 0 {
		fmt.Fprint(stderr, jobsUsage)
		return 2
	}
	sub, rest := rest[0], rest[1:]
	fl := newFlagSet("jobs "+sub, stderr, jobsUsage)
	cf.bind(fl)
	var run func(c *clientCtx, id string) int
	var needID bool
	switch sub {
	case "list":
		statuses := fl.String("status", "", "")
		prefix := fl.String("name", "", "")
		limit := fl.Uint("limit", 0, "")
		asJSON := fl.Bool("json", false, "")
		pos, ok, code := parseInterspersed(fl, rest)
		if !ok {
			return code
		}
		if len(pos) != 0 {
			return usageErr(stderr, "jobs list takes no arguments")
		}
		sts, err := parseStatuses(*statuses)
		if err != nil {
			return usageErr(stderr, err.Error())
		}
		return withClient(&cf, stdout, stderr, func(c *clientCtx) int {
			jobs, err := c.cli.List(c.ctx, sts, uint32(*limit), *prefix)
			if err != nil {
				return fail(stderr, rpcErr(err, &cf))
			}
			if *asJSON {
				return printJSON(stdout, stderr, jobsMessage(jobs))
			}
			printJobTable(stdout, jobs, time.Now())
			return 0
		})
	case "get":
		asJSON := fl.Bool("json", false, "")
		run = func(c *clientCtx, id string) int {
			info, err := c.cli.Get(c.ctx, id)
			if err != nil {
				return fail(stderr, rpcErr(err, &cf))
			}
			if *asJSON {
				return printJSON(stdout, stderr, info)
			}
			printJobDetail(stdout, info)
			srcs, prios := jobEventDetails(c, info)
			printPriorityHistory(stdout, prios)
			printInputSources(stdout, srcs)
			return 0
		}
		needID = true
	case "watch":
		from := fl.Uint64("from", 0, "")
		noFollow := fl.Bool("no-follow", false, "")
		run = func(c *clientCtx, id string) int {
			info, err := streamJob(c.ctx, c.cli, id, *from, !*noFollow, stdout, stderr)
			if err != nil {
				if c.ctx.Err() != nil {
					return 130
				}
				return fail(stderr, rpcErr(err, &cf))
			}
			if !isTerminal(info.GetStatus()) {
				fmt.Fprintf(stderr, "job %s is %s\n", id, info.GetStatus())
				return 0
			}
			fmt.Fprintln(stderr, jobSummary(info, ""))
			return jobExitCode(info)
		}
		needID = true
	case "cancel":
		run = func(c *clientCtx, id string) int {
			st, err := c.cli.Cancel(c.ctx, id)
			if err != nil {
				return fail(stderr, rpcErr(err, &cf))
			}
			fmt.Fprintf(stdout, "job %s: %s\n", id, st)
			return 0
		}
		needID = true
	case "pause":
		var timeout time.Duration
		fl.DurationVar(&timeout, "timeout", 0, "")
		fl.DurationVar(&timeout, "pause-timeout", 0, "") // alias
		run = func(c *clientCtx, id string) int {
			st, err := c.cli.Pause(c.ctx, id, uint32(timeout.Round(time.Second)/time.Second))
			if err != nil {
				return fail(stderr, rpcErr(err, &cf))
			}
			fmt.Fprintf(stdout, "job %s: %s\n", id, st)
			if st == pb.JobStatus_PAUSING {
				fmt.Fprintln(stderr, "the guest is blocked at its next host call; a guest that never makes one (a CPU-bound loop) stays PAUSING")
			}
			return 0
		}
		needID = true
	case "resume":
		run = func(c *clientCtx, id string) int {
			st, err := c.cli.Resume(c.ctx, id)
			if err != nil {
				return fail(stderr, rpcErr(err, &cf))
			}
			fmt.Fprintf(stdout, "job %s: %s\n", id, st)
			return 0
		}
		needID = true
	case "checkpoint":
		wait := fl.Duration("wait", 0, "")
		run = func(c *clientCtx, id string) int {
			r, err := c.cli.Checkpoint(c.ctx, id, uint32((*wait+time.Second-1)/time.Second))
			if err != nil {
				return fail(stderr, rpcErr(err, &cf))
			}
			if ck := r.GetCheckpoint(); ck != nil {
				fmt.Fprintf(stdout, "checkpoint %d committed: step %d, %s, %d file(s), id %s\n", ck.GetSeq(), ck.GetStep(), humanSize(ck.GetTotalSize()), len(ck.GetFiles()), ck.GetCheckpointId())
				return 0
			}
			fmt.Fprintln(stdout, r.GetMessage())
			if *wait > 0 {
				return 1 // asked to wait and nothing was committed
			}
			return 0
		}
		needID = true
	case "checkpoints":
		asJSON := fl.Bool("json", false, "")
		run = func(c *clientCtx, id string) int {
			cks, err := c.cli.Checkpoints(c.ctx, id)
			if err != nil {
				return fail(stderr, rpcErr(err, &cf))
			}
			if *asJSON {
				return printJSON(stdout, stderr, &pb.CheckpointsResponse{Checkpoints: cks})
			}
			printCheckpointTable(stdout, cks, time.Now())
			return 0
		}
		needID = true
	case "priority":
		// "-5" and "+5" are values here, not flags: set them aside before flag parsing
		var vals, flagArgs []string
		for _, a := range rest {
			if priorityValue.MatchString(a) {
				vals = append(vals, a)
			} else {
				flagArgs = append(flagArgs, a)
			}
		}
		pos, ok, code := parseInterspersed(fl, flagArgs)
		if !ok {
			return code
		}
		var id, arg string
		switch {
		case len(pos) == 1 && len(vals) == 1:
			id, arg = pos[0], vals[0]
		case len(pos) == 2 && len(vals) == 0:
			id, arg = pos[0], pos[1]
		default:
			return usageErr(stderr, "jobs priority: want a job ID and a priority (N, +N, -N, top or bottom)")
		}
		mode, v, err := parsePriorityArg(arg)
		if err != nil {
			return usageErr(stderr, "jobs priority: "+err.Error())
		}
		return withClient(&cf, stdout, stderr, func(c *clientCtx) int {
			r, err := c.cli.SetPriority(c.ctx, id, mode, v)
			if err != nil {
				return fail(stderr, rpcErr(err, &cf))
			}
			fmt.Fprintln(stdout, priorityResult(id, r))
			return 0
		})
	case "migrate":
		return cmdJobsMigrate(&cf, fl, rest, stdout, stderr)
	case "fetch":
		out := fl.String("out", "", "")
		run = func(c *clientCtx, id string) int {
			info, err := c.cli.Get(c.ctx, id)
			if err != nil {
				return fail(stderr, rpcErr(err, &cf))
			}
			if !isTerminal(info.GetStatus()) {
				return fail(stderr, fmt.Errorf("job %s is still %s; outputs are available once it ends", id, info.GetStatus()))
			}
			if len(info.GetOutputs()) == 0 {
				fmt.Fprintf(stderr, "job %s has no outputs\n", id)
				return 0
			}
			dir := *out
			if dir == "" {
				dir = "./" + id + "-out"
			}
			if err := c.cli.FetchOutputs(c.ctx, info, dir); err != nil {
				return fail(stderr, rpcErr(err, &cf))
			}
			fmt.Fprintf(stdout, "%d file(s) -> %s\n", len(info.GetOutputs()), dir)
			return 0
		}
		needID = true
	case "-h", "--help", "help":
		fmt.Fprint(stdout, jobsUsage)
		return 0
	default:
		fmt.Fprintf(stderr, "gpurun: jobs: unknown command %q\n%s", sub, jobsUsage)
		return 2
	}
	if needID {
		pos, ok, code := parseInterspersed(fl, rest)
		if !ok {
			return code
		}
		if len(pos) != 1 {
			return usageErr(stderr, fmt.Sprintf("jobs %s: want exactly one job ID", sub))
		}
		return withClient(&cf, stdout, stderr, func(c *clientCtx) int { return run(c, pos[0]) })
	}
	return 2
}

var priorityValue = regexp.MustCompile(`^[+-]?\d+$`)

// parsePriorityArg understands N (set), +N / -N (add) and top / bottom.
func parsePriorityArg(a string) (pb.PriorityMode, int32, error) {
	switch strings.ToLower(a) {
	case "top":
		return pb.PriorityMode_PRIORITY_TOP, 0, nil
	case "bottom":
		return pb.PriorityMode_PRIORITY_BOTTOM, 0, nil
	}
	if !priorityValue.MatchString(a) {
		return 0, 0, fmt.Errorf("%q is not a priority: want N, +N, -N, top or bottom", a)
	}
	n, err := strconv.ParseInt(strings.TrimPrefix(a, "+"), 10, 32)
	if err != nil {
		return 0, 0, fmt.Errorf("%q does not fit in 32 bits", a)
	}
	if a[0] == '+' || a[0] == '-' {
		return pb.PriorityMode_PRIORITY_ADD, int32(n), nil
	}
	return pb.PriorityMode_PRIORITY_SET, int32(n), nil
}

func priorityResult(id string, r *pb.SetPriorityResponse) string {
	var b strings.Builder
	if r.GetOldPriority() == r.GetNewPriority() {
		fmt.Fprintf(&b, "job %s: priority stays %d", id, r.GetNewPriority())
	} else {
		fmt.Fprintf(&b, "job %s: priority %d -> %d", id, r.GetOldPriority(), r.GetNewPriority())
	}
	switch {
	case r.GetStatus() == pb.JobStatus_QUEUED:
		fmt.Fprintf(&b, " (queue position %d)", r.GetQueuePosition())
	default:
		fmt.Fprintf(&b, " (%s: applies if it is re-queued)", r.GetStatus())
	}
	return b.String()
}

func usageErr(stderr io.Writer, msg string) int {
	fmt.Fprintf(stderr, "gpurun: %s\n", msg)
	return 2
}

func parseStatuses(s string) ([]pb.JobStatus, error) {
	if s == "" {
		return nil, nil
	}
	var out []pb.JobStatus
	for _, p := range strings.Split(s, ",") {
		v, ok := pb.JobStatus_value[strings.ToUpper(strings.TrimSpace(p))]
		if !ok || v == 0 {
			return nil, fmt.Errorf("unknown status %q (queued, offered, staging, running, uploading, succeeded, failed, canceled, pausing, paused)", p)
		}
		out = append(out, pb.JobStatus(v))
	}
	return out, nil
}

func printJSON(stdout, stderr io.Writer, m proto.Message) int {
	b, err := protojson.MarshalOptions{Multiline: true, Indent: "  "}.Marshal(m)
	if err != nil {
		return fail(stderr, err)
	}
	fmt.Fprintln(stdout, string(b))
	return 0
}

func jobsMessage(jobs []*pb.JobInfo) proto.Message { return &pb.ListResponse{Jobs: jobs} }

// ckptSummary is "#3 step 300 5m ago" for the newest checkpoint of a job, "-" when it has none.
func ckptSummary(j *pb.JobInfo, now time.Time) string {
	cs := j.GetCheckpoints()
	if len(cs) == 0 {
		return "-"
	}
	c := cs[len(cs)-1]
	s := fmt.Sprintf("#%d step %d", c.GetSeq(), c.GetStep())
	if t, ok := tsTime(c.GetCreated()); ok {
		s += " " + humanDuration(now.Sub(t)) + " ago"
	}
	return s
}

func printCheckpointTable(w io.Writer, cks []*pb.CheckpointRef, now time.Time) {
	if len(cks) == 0 {
		fmt.Fprintln(w, "no checkpoints")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "SEQ\tSTEP\tSIZE\tFILES\tATTEMPT\tAGE\tID\tMETA")
	for _, c := range cks {
		age := "-"
		if t, ok := tsTime(c.GetCreated()); ok {
			age = humanDuration(now.Sub(t))
		}
		meta := string(c.GetMeta())
		if len(meta) > 40 {
			meta = meta[:37] + "..."
		}
		fmt.Fprintf(tw, "%d\t%d\t%s\t%d\t%d\t%s\t%s\t%s\n", c.GetSeq(), c.GetStep(), humanSize(c.GetTotalSize()), len(c.GetFiles()), c.GetAttempt(), age, c.GetCheckpointId(), dash(meta))
	}
	tw.Flush()
}

func printJobTable(w io.Writer, jobs []*pb.JobInfo, now time.Time) {
	if len(jobs) == 0 {
		fmt.Fprintln(w, "no jobs")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tPRIO\tSTATUS\tWORKER\tSUBMITTED\tRUNTIME\tETA\tEXIT\tCHECKPOINT")
	for _, j := range jobs {
		st := j.GetStatus().String()
		if j.GetStatus() == pb.JobStatus_QUEUED && j.GetQueuePosition() > 0 {
			st = fmt.Sprintf("QUEUED #%d", j.GetQueuePosition())
		}
		if j.GetMigration().GetState() != pb.MigrationState_MIGRATION_NONE && j.GetMigration() != nil {
			st += " (MIGRATING)"
		}
		sub, runtime, exit := "-", "-", "-"
		if t, ok := tsTime(j.GetCreated()); ok {
			sub = humanDuration(now.Sub(t)) + " ago"
		}
		if s, ok := tsTime(j.GetStarted()); ok {
			end := now
			if f, ok := tsTime(j.GetFinished()); ok {
				end = f
			}
			runtime = humanDuration(end.Sub(s))
		}
		if isTerminal(j.GetStatus()) {
			exit = fmt.Sprint(j.GetExitCode())
			if r := j.GetReason(); r != "" && r != "ok" {
				exit += " (" + r + ")"
			}
		}
		worker := j.GetWorkerName()
		if worker == "" {
			worker = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", j.GetJobId(), dash(j.GetSpec().GetName()), j.GetPriority(), st, worker, sub, runtime, etaCell(j, now), exit, ckptSummary(j, now))
	}
	tw.Flush()
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func printJobDetail(w io.Writer, j *pb.JobInfo) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	row := func(k string, v any) { fmt.Fprintf(tw, "%s:\t%v\n", k, v) }
	row("id", j.GetJobId())
	row("name", dash(j.GetSpec().GetName()))
	st := j.GetStatus().String()
	if j.GetQueuePosition() > 0 {
		st += fmt.Sprintf(" (position %d)", j.GetQueuePosition())
	}
	row("status", st)
	if r := j.GetQueueReason(); r != "" && j.GetStatus() == pb.JobStatus_QUEUED {
		row("waiting", r)
	}
	if isTerminal(j.GetStatus()) {
		row("exit code", j.GetExitCode())
		row("reason", dash(j.GetReason()))
	}
	if e := j.GetError(); e != "" {
		row("error", e)
	}
	prio := fmt.Sprint(j.GetPriority())
	if sp := j.GetSpec(); sp != nil && sp.GetPriority() != j.GetPriority() {
		prio += fmt.Sprintf(" (submitted with %d)", sp.GetPriority())
	}
	row("priority", prio)
	row("worker", dash(j.GetWorkerName()))
	if m := j.GetMigration(); m != nil && m.GetState() != pb.MigrationState_MIGRATION_NONE {
		row("migration", migrationSummary(m))
	}
	printEtaDetail(tw, j, time.Now())
	if n := len(j.GetCheckpoints()); n > 0 {
		row("checkpoints", fmt.Sprintf("%d kept, newest %s", n, ckptSummary(j, time.Now())))
	}
	if c := j.GetSpec().GetCheckpoint(); c != nil {
		if !c.GetSupported() {
			row("checkpoint", "not supported by the package (pause works, checkpoint does not)")
		} else if c.GetEverySeconds() > 0 {
			row("checkpoint", fmt.Sprintf("supported; automatic every %s", humanDuration(time.Duration(c.GetEverySeconds())*time.Second)))
		}
	}
	if sl := j.GetSlots(); sl != nil && (len(sl.GetCpuSlots()) > 0 || sl.GpuIndex != nil) {
		row("slots", slotsString(sl))
	}
	row("attempts", attemptsSummary(j))
	for _, t := range []struct {
		k string
		v *timestamppb.Timestamp
	}{{"created", j.GetCreated()}, {"started", j.GetStarted()}, {"finished", j.GetFinished()}} {
		if tm, ok := tsTime(t.v); ok {
			row(t.k, tm.Local().Format(time.RFC3339))
		}
	}
	if s, ok := tsTime(j.GetStarted()); ok {
		end := time.Now()
		if f, ok := tsTime(j.GetFinished()); ok {
			end = f
		}
		row("runtime", humanDuration(end.Sub(s)))
	}
	if sp := j.GetSpec(); sp != nil {
		row("package", fmt.Sprintf("%s (%s)", shortDigest(sp.GetPackage().GetDigest()), humanSize(sp.GetPackage().GetSize())))
		if len(sp.GetArgs()) > 0 {
			row("args", fmt.Sprintf("%q", sp.GetArgs()))
		}
		nShared, nLazy := 0, 0
		for _, in := range sp.GetInputs() {
			if in.GetShared() != nil {
				nShared++
			}
			if in.GetLazy() == pb.LazyMode_LAZY_ON {
				nLazy++
			}
		}
		switch {
		case nShared > 0 && nLazy > 0:
			row("inputs", fmt.Sprintf("%d (%d on a shared file share, %d lazy)", len(sp.GetInputs()), nShared, nLazy))
		case nShared > 0:
			row("inputs", fmt.Sprintf("%d (%d on a shared file share)", len(sp.GetInputs()), nShared))
		case nLazy > 0:
			row("inputs", fmt.Sprintf("%d (%d lazy)", len(sp.GetInputs()), nLazy))
		default:
			row("inputs", len(sp.GetInputs()))
		}
		if len(sp.GetParams()) > 0 {
			row("params", kvString(sp.GetParams()))
		}
		if len(sp.GetLabels()) > 0 {
			row("labels", kvString(sp.GetLabels()))
		}
		if sp.GetSubmitter() != "" {
			row("submitter", sp.GetSubmitter())
		}
		if r := sp.GetRequirements(); r != nil && (r.GetGpu() || r.GetWorker() != "" || r.GetCpuSlots() > 1) {
			row("requires", fmt.Sprintf("gpu=%v cpu-slots=%d worker=%s", r.GetGpu(), max(1, int(r.GetCpuSlots())), dash(r.GetWorker())))
		}
	}
	row("last event seq", j.GetLastEventSeq())
	tw.Flush()
	printAttemptHistory(w, j)
	if len(j.GetOutputs()) > 0 {
		fmt.Fprintln(w, "outputs:")
		for _, o := range j.GetOutputs() {
			fmt.Fprintf(w, "  %s (%s)\n", o.GetPath(), humanSize(o.GetBlob().GetSize()))
		}
	}
}

// inputSource is one input_source run-log event: where a worker got an input from.
type inputSource struct {
	Path, Source, Share, Verify, Staged, FallbackReason, Warning string
	Bytes, Size, Seconds                                         float64
	Lazy                                                         *lazyStats // lazy inputs: latest input_stats
}

// lazyStats is the latest input_stats event of a lazily loaded input.
type lazyStats struct {
	BytesFetched    float64 `json:"bytes_fetched"`
	BlocksFetched   float64 `json:"blocks_fetched"`
	BlocksTotal     float64 `json:"blocks_total"`
	BlocksCacheHit  float64 `json:"blocks_cache_hit"`
	BlocksShared    float64 `json:"blocks_shared"`
	ReadaheadBlocks float64 `json:"readahead_blocks"`
	ReadaheadHits   float64 `json:"readahead_hits"`
	PresentBlocks   float64 `json:"present_blocks"`
	Reads           float64 `json:"reads"`
	StallSeconds    float64 `json:"stall_seconds"`
	Complete        bool    `json:"complete"`
	Final           bool    `json:"final"`
}

// priorityChange is one priority_changed event.
type priorityChange struct {
	Time     time.Time
	Old, New int32
	Status   string
}

// jobEventDetails replays the job's events once for what `jobs get` summarizes: the input_source
// records (where a worker got each input from; best effort, a job that has not started staging
// has none) and the priority history.
func jobEventDetails(c *clientCtx, info *pb.JobInfo) ([]inputSource, []priorityChange) {
	wantInputs := info.GetStatus() != pb.JobStatus_QUEUED && len(info.GetSpec().GetInputs()) > 0
	var out []inputSource
	var prios []priorityChange
	last := map[string]int{} // a retried attempt reports again: keep the latest per path
	_ = c.cli.Watch(c.ctx, info.GetJobId(), 0, false, func(ev *pb.JobEvent) error {
		var m struct {
			Type string `json:"type"`
			inputSourceJSON
			lazyStats
			Old    int32  `json:"old"`
			New    int32  `json:"new"`
			Status string `json:"status"`
			Time   string `json:"time"`
		}
		if json.Unmarshal(ev.GetJson(), &m) != nil {
			return nil
		}
		switch m.Type {
		case "priority_changed":
			t, _ := time.Parse(time.RFC3339Nano, m.Time)
			prios = append(prios, priorityChange{Time: t, Old: m.Old, New: m.New, Status: m.Status})
		case "input_source":
			if !wantInputs {
				return nil
			}
			is := m.inputSourceJSON.toSource()
			if i, ok := last[is.Path]; ok {
				out[i] = is
			} else {
				last[is.Path] = len(out)
				out = append(out, is)
			}
		case "input_stats":
			if i, ok := last[m.Path]; ok {
				st := m.lazyStats
				out[i].Lazy = &st
			}
		}
		return nil
	})
	return out, prios
}

func printPriorityHistory(w io.Writer, ch []priorityChange) {
	if len(ch) == 0 {
		return
	}
	fmt.Fprintln(w, "priority history:")
	for _, c := range ch {
		when := "-"
		if !c.Time.IsZero() {
			when = c.Time.Local().Format(time.RFC3339)
		}
		fmt.Fprintf(w, "  %s  %d -> %d  (while %s)\n", when, c.Old, c.New, strings.ToLower(c.Status))
	}
}

type inputSourceJSON struct {
	Path           string  `json:"path"`
	Source         string  `json:"source"`
	Share          string  `json:"share"`
	Verify         string  `json:"verify"`
	Staged         string  `json:"staged"`
	FallbackReason string  `json:"fallback_reason"`
	Warning        string  `json:"warning"`
	Bytes          float64 `json:"bytes"`
	Size           float64 `json:"size"`
	Seconds        float64 `json:"seconds"`
}

func (j inputSourceJSON) toSource() inputSource {
	return inputSource{Path: j.Path, Source: j.Source, Share: j.Share, Verify: j.Verify, Staged: j.Staged,
		FallbackReason: j.FallbackReason, Warning: j.Warning, Bytes: j.Bytes, Size: j.Size, Seconds: j.Seconds}
}

func printInputSources(w io.Writer, srcs []inputSource) {
	if len(srcs) == 0 {
		return
	}
	fmt.Fprintln(w, "input sources:")
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, s := range srcs {
		note := ""
		switch {
		case s.Source == "shared":
			note = "verify=" + s.Verify
			if s.Staged == "copy" {
				note += " (copied: symlink failed)"
			}
		case s.Source == "lazy":
			note = lazyNote(s.Lazy)
		case s.FallbackReason != "":
			note = "fell back from " + s.Share + ": " + s.FallbackReason
		}
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%.1fs\t%s\n", s.Path, s.Source, humanSize(uint64(s.Size)), s.Seconds, note)
	}
	tw.Flush()
}

// lazyNote summarizes a lazy input's stats: how much of the file was actually fetched.
func lazyNote(l *lazyStats) string {
	if l == nil {
		return "loaded on demand (no stats yet)"
	}
	state := "running"
	if l.Final {
		state = "final"
	}
	note := fmt.Sprintf("fetched %s in %.0f/%.0f blocks, %.0f cache-hit, %.0f read-ahead-hit, stalled %.1fs, %.0f reads (%s)",
		humanSize(uint64(l.BytesFetched)), l.BlocksFetched, l.BlocksTotal, l.BlocksCacheHit, l.ReadaheadHits, l.StallSeconds, l.Reads, state)
	if l.Complete {
		note += ", file complete"
	}
	return note
}

func shortDigest(d string) string {
	if len(d) > len("sha256:")+12 {
		return d[:len("sha256:")+12]
	}
	return d
}

func sortedBoolKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func kvString(m map[string]string) string {
	var parts []string
	for _, k := range sortedKeys(m) {
		parts = append(parts, k+"="+m[k])
	}
	return strings.Join(parts, " ")
}

// slotsString renders what a job holds: "cpu 2,3; gpu 0".
func slotsString(sl *pb.SlotAssignment) string {
	var cpus []string
	for _, c := range sl.GetCpuSlots() {
		cpus = append(cpus, fmt.Sprint(c))
	}
	out := "cpu " + dash(strings.Join(cpus, ","))
	if sl.GpuIndex != nil {
		out += fmt.Sprintf("; gpu %d", sl.GetGpuIndex())
	}
	return out
}

// workerSlotCols renders "used/total" for a worker's CPU and GPU slots ("-" when it has none).
// Servers that predate slots report no totals: fall back to the old max_concurrent_jobs figure.
func workerSlotCols(x *pb.WorkerInfo) (cpu, gpu string) {
	total, free := x.GetCpuSlotsTotal(), x.GetCpuSlotsFree()
	if total == 0 {
		total = x.GetCaps().GetMaxConcurrentJobs()
		free = total - min(total, uint32(len(x.GetRunningJobIds())))
	}
	cpu = fmt.Sprintf("%d/%d", total-free, total)
	gpu = "-"
	if gt := x.GetGpuSlotsTotal(); gt > 0 {
		gpu = fmt.Sprintf("%d/%d", gt-x.GetGpuSlotsFree(), gt)
	}
	return
}

func printWorkerTable(w io.Writer, ws []*pb.WorkerInfo, now time.Time) {
	if len(ws) == 0 {
		fmt.Fprintln(w, "no workers have registered")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tID\tSTATE\tGPU\tCORES\tCPU SLOTS\tGPU SLOTS\tJOBS\tMEMORY\tFREE MEM\tVERSION\tLABELS\tSHARES\tSEEN")
	for _, x := range ws {
		c := x.GetCaps()
		state := "offline"
		if x.GetConnected() {
			state = "connected"
		}
		gpuName := "-"
		if g := c.GetGpu(); g != nil && g.GetName() != "" {
			gpuName = g.GetName()
			if n := len(c.GetGpuSlots()); n > 1 {
				gpuName += fmt.Sprintf(" (+%d)", n-1)
			}
		}
		cpuSlots, gpuSlots := workerSlotCols(x)
		seen := "-"
		if x.GetConnected() {
			if t, ok := tsTime(x.GetConnectedSince()); ok {
				seen = "up " + humanDuration(now.Sub(t))
			}
		} else if t, ok := tsTime(x.GetLastSeen()); ok {
			seen = humanDuration(now.Sub(t)) + " ago"
		}
		id := x.GetWorkerId()
		if len(id) > 8 {
			id = id[:8]
		}
		jobsCol := fmt.Sprint(len(x.GetRunningJobIds()))
		if n := len(x.GetPausedJobIds()); n > 0 {
			jobsCol += fmt.Sprintf(" (%d paused)", n)
		}
		if n := len(x.GetMigratingJobIds()); n > 0 {
			jobsCol += fmt.Sprintf(" (%d migrating)", n)
		}
		if x.GetDraining() {
			state += " (draining)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			dash(x.GetName()), dash(id), state, gpuName, c.GetTotal().GetCpuCores(), cpuSlots, gpuSlots, jobsCol,
			humanSize(c.GetTotal().GetMemoryBytes()), humanSize(c.GetAvailable().GetMemoryBytes()),
			dash(c.GetVersion()), dash(kvString(c.GetLabels())), dash(strings.Join(sortedBoolKeys(c.GetShares()), ",")), seen)
	}
	tw.Flush()
}
