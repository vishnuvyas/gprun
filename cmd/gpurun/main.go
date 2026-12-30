// Command gpurun packs and runs wasm+WGSL packages on the GPU.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"gpurun/internal/ctl"
	"gpurun/internal/events"
	"gpurun/internal/pkg"
	"gpurun/internal/runner"
)

const usage = `usage:
  gpurun pack <dir> <out.tar>
  gpurun run  [--ckpt-dir DIR [--resume] [--ckpt-every DUR] [--ckpt-keep N]] [--control-file F] [--in DIR] [--out DIR] [--param k=v]... [--log-dir DIR] [--no-log] [--log-keep-weeks N] [--wasm-cache DIR|off] [--no-output-log] [--allow-sleep] [--heartbeat DUR] [--heartbeat-timeout DUR] <pkg.tar> [-- args...]
  gpurun info <pkg.tar>
  gpurun logs [--dir DIR] [--type T,...] [--level L] [<file>|latest]

Distributed mode (one server, any number of GPU workers, submitters; see DIST.md):
  gpurun serve   --data-dir DIR [--listen :7070] [--token-file F | --worker-token-file F --submit-token-file F]
                 [--tls-cert F --tls-key F] [--keep-weeks N] [--reconnect-grace DUR] [--max-attempts N] [--max-output SIZE]
                 [--store sqlite|files] [--db-path FILE] [--db-sync full|normal] [--history-keep N] [--sjf-tiebreak]
  gpurun db-check --data-dir DIR | --db FILE [--quick] [--backup-to FILE]     (inspect / back up the server database)
  gpurun client  --server HOST:PORT [--token-file F] [--name N] [--work-dir DIR] [--label k=v]...
                 [--cpu-slots N|auto] [--reserve-cores K] [--gpu-slots auto|none|0,1] [--list-gpus]
                 [--cache-size SIZE] [--tls-ca F] [--insecure] [--finish-jobs] [--no-gpu] [--allow-sleep]
  gpurun submit  --server HOST:PORT [--token-file F] PKG.tar [-- args...] [--input GUESTPATH=FILE]... [--input-dir DIR]
                 [--param k=v]... [--name N] [--label k=v]... [--require-gpu] [--cpu-slots N] [--worker NAME] [--timeout S]
                 [--heartbeat-timeout S] [--max-output SIZE] [--expected-duration D] [--wait|--follow] [--out DIR]
  gpurun jobs    --server HOST:PORT list [--status S,...] | get ID | watch ID [--from SEQ] | cancel ID | fetch ID --out DIR
  gpurun jobs    --server HOST:PORT migrate ID [--to WORKER] [--force] [--restart] [--migrate-timeout DUR]
  gpurun workers --server HOST:PORT [--json] | drain WORKER [--migrate] [--timeout DUR] | undrain WORKER
  gpurun eta-report --server HOST:PORT [--package NAME] [--json]     (how good were the runtime estimates?)
  (--server and the token default to $GPURUN_SERVER and $GPURUN_TOKEN; plaintext needs --insecure; 'gpurun <cmd> -h' for details)

Every run records structured events (lifecycle, host and guest heartbeats, guest logs,
the guest's stdout/stderr lines, GPU stats) to a gzip'd JSON-lines file, by default under ~/.gpurun/logs/<ISO week>/ (for
example 2026-W53/). Logs rotate weekly: runs are bucketed by week, and each run deletes the log
files of weeks older than --log-keep-weeks (default 12, 0 = keep everything).
'gpurun logs' lists those files, or prints one (zcat works too).

Jobs may run for hours: there is no overall time limit unless the manifest sets limits.timeout_seconds,
and on macOS gpurun holds a caffeinate assertion so an idle Mac does not sleep (--allow-sleep to opt out).

Guests must call the heartbeat import at least every heartbeat timeout (manifest
limits.heartbeat_timeout_seconds, default 300 s) or the host terminates them (exit 125).
--heartbeat is the host's own heartbeat interval in the log (default 1m).
`

func main() {
	os.Exit(realMain(os.Args[1:], os.Stdout, os.Stderr))
}

func realMain(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "pack":
		if len(args) != 3 {
			fmt.Fprint(stderr, usage)
			return 2
		}
		if err := pkg.Pack(args[1], args[2]); err != nil {
			fmt.Fprintf(stderr, "gpurun: pack: %v\n", err)
			return 1
		}
		return 0
	case "info":
		if len(args) != 2 {
			fmt.Fprint(stderr, usage)
			return 2
		}
		return cmdInfo(args[1], stdout, stderr)
	case "run":
		return cmdRunArgs(args[1:], stdout, stderr)
	case "logs":
		return cmdLogs(args[1:], stdout, stderr)
	case "serve":
		return cmdServe(args[1:], stdout, stderr)
	case "db-check":
		return cmdDBCheck(args[1:], stdout, stderr)
	case "client":
		return cmdClient(args[1:], stdout, stderr)
	case "submit":
		return cmdSubmit(args[1:], stdout, stderr)
	case "jobs":
		return cmdJobs(args[1:], stdout, stderr)
	case "workers":
		return cmdWorkers(args[1:], stdout, stderr)
	case "eta-report":
		return cmdEtaReport(args[1:], stdout, stderr)
	case "-h", "--help", "help":
		fmt.Fprint(stdout, usage)
		return 0
	}
	fmt.Fprintf(stderr, "gpurun: unknown command %q\n%s", args[0], usage)
	return 2
}

func cmdInfo(path string, stdout, stderr io.Writer) int {
	p, err := pkg.Read(path)
	if err != nil {
		fmt.Fprintf(stderr, "gpurun: %v\n", err)
		return 1
	}
	m := p.Manifest
	fmt.Fprintf(stdout, "name:    %s\nversion: %s\nentry:   %s\nargs:    %q\n", m.Name, m.Version, m.Entry, m.Args)
	to := fmt.Sprintf("%d", m.Limits.TimeoutSeconds)
	if m.Limits.TimeoutSeconds == 0 {
		to = "0 (unlimited)"
	}
	fmt.Fprintf(stdout, "limits:  max_memory_pages=%d (%d MiB) timeout_seconds=%s heartbeat_timeout_seconds=%d\n", m.Limits.MaxMemoryPages, m.Limits.MaxMemoryPages/16, to, m.Limits.HeartbeatTimeoutSeconds)
	fmt.Fprintf(stdout, "files:\n")
	for _, f := range p.Files {
		data, _ := fsReadSize(p, f)
		fmt.Fprintf(stdout, "  %s (%d bytes)\n", f, data)
	}
	return 0
}

func fsReadSize(p *pkg.Package, name string) (int, error) {
	st, err := fsStat(p, name)
	return int(st), err
}

// cmdRunArgs parses `run` flags, then the package path and guest args.
func cmdRunArgs(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("run", flag.ContinueOnError)
	fl.SetOutput(stderr)
	logDir := fl.String("log-dir", "", "directory for the event log (default ~/.gpurun/logs)")
	wasmCache := fl.String("wasm-cache", "", "directory for the compiled-wasm cache (default ~/.gpurun/wasm-cache; \"off\" disables)")
	noLog := fl.Bool("no-log", false, "do not record an event log")
	keepWeeks := fl.Int("log-keep-weeks", events.DefaultKeepWeeks, "weekly log directories to keep, counting the current week (0 = keep all)")
	allowSleep := fl.Bool("allow-sleep", false, "do not keep the Mac awake while the job runs (default: hold a caffeinate assertion)")
	noOut := fl.Bool("no-output-log", false, "do not record the guest's stdout/stderr in the event log")
	hb := fl.Duration("heartbeat", runner.DefaultHeartbeat, "host heartbeat interval in the event log")
	hbTimeout := fl.Duration("heartbeat-timeout", 0, "override the manifest's guest heartbeat timeout (0 = use manifest)")
	inDir := fl.String("in", "", "directory mounted read-only at /in in the guest (default: an empty one)")
	outDir := fl.String("out", "", "directory mounted at /out for the guest's results, created if missing (default: a temporary one, removed afterwards)")
	ckptDir := fl.String("ckpt-dir", "", "write checkpoints here (blobs + manifests; needs a package with checkpoint.supported)")
	resume := fl.Bool("resume", false, "start from the newest checkpoint in --ckpt-dir (default: from scratch; new checkpoints still continue its numbering)")
	ckptEvery := fl.Duration("ckpt-every", 0, "ask the guest for a checkpoint every DUR (needs --ckpt-dir)")
	ckptKeep := fl.Int("ckpt-keep", 2, "checkpoints to keep in --ckpt-dir (0 = all)")
	ctlFile := fl.String("control-file", "", "poll this file for commands, one per line: pause, resume, checkpoint, stop (SIGUSR1 = checkpoint, SIGUSR2 = pause/resume)")
	var params kvFlag
	fl.Var(&params, "param", "job parameter k=v, visible in /job/spec.json (repeatable)")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	rest := fl.Args()
	if len(rest) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	path, extra := rest[0], rest[1:]
	if len(extra) > 0 && extra[0] == "--" {
		extra = extra[1:]
	}
	return cmdRun(path, extra, runOptions{WasmCache: *wasmCache, LogDir: *logDir, NoLog: *noLog, Heartbeat: *hb, HeartbeatTimeout: *hbTimeout, NoOutputCapture: *noOut, AllowSleep: *allowSleep, KeepWeeks: *keepWeeks, In: *inDir, Out: *outDir, Params: params, CkptDir: *ckptDir, Resume: *resume, CkptEvery: *ckptEvery, CkptKeep: *ckptKeep, ControlFile: *ctlFile}, stdout, stderr)
}

type runOptions struct {
	WasmCache string // compiled-wasm cache dir ("" = default, "off" = none)
	LogDir    string
	NoLog     bool
	Heartbeat time.Duration
	// HeartbeatTimeout overrides the manifest's guest heartbeat timeout when > 0.
	HeartbeatTimeout time.Duration
	NoOutputCapture  bool
	AllowSleep       bool
	KeepWeeks        int
	// In and Out are host directories for the guest's /in (read-only) and /out; Params appear
	// in /job/spec.json. Empty In = an empty /in; empty Out = a temporary /out removed afterwards.
	In, Out string
	Params  map[string]string
	// Local checkpoints (DIST.md section 14).
	CkptDir     string
	Resume      bool
	CkptEvery   time.Duration
	CkptKeep    int
	ControlFile string
}

func cmdRun(path string, extra []string, opts runOptions, stdout, stderr io.Writer) int {
	p, err := pkg.Read(path)
	if err != nil {
		fmt.Fprintf(stderr, "gpurun: %v\n", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var rec *events.Recorder
	pruned := 0
	if !opts.NoLog {
		dir := opts.LogDir
		if dir == "" {
			dir, err = events.DefaultDir()
		}
		if err == nil {
			// Rotation: drop weekly directories outside the retention window (best effort).
			pruned, _ = events.Prune(dir, opts.KeepWeeks, time.Now())
			rec, err = events.Open(dir, p.Manifest.Name)
		}
		if err != nil { // logging is best-effort: never block a run on it
			fmt.Fprintf(stderr, "gpurun: warning: event log disabled: %v\n", err)
			rec = nil
		}
	}
	// Closed explicitly below (not deferred) so the path can be reported after it is complete.

	// Jobs may run for hours: keep an idle Mac from sleeping underneath them.
	sleepPrevented := false
	if !opts.AllowSleep {
		var stopAwake func()
		if stopAwake, sleepPrevented = preventSleep(); sleepPrevented {
			defer stopAwake()
		}
	}

	dev, err := newDevice()
	if err != nil {
		rec.Emit("run_end", map[string]any{"exit_code": 1, "reason": "host_error", "error": "initializing GPU: " + err.Error()})
		closeLog(rec, stderr)
		fmt.Fprintf(stderr, "gpurun: initializing GPU: %v\n", err)
		return 1
	}
	defer dev.Close()

	lck, err := openLocalCkpt(p, opts)
	if err != nil {
		rec.Emit("run_end", map[string]any{"exit_code": 2, "reason": "host_error", "error": err.Error()})
		closeLog(rec, stderr)
		fmt.Fprintf(stderr, "gpurun: %v\n", err)
		return 2
	}
	lfs, err := prepareLocalFS(p, dev, extra, opts, lck)
	if err != nil {
		rec.Emit("run_end", map[string]any{"exit_code": 1, "reason": "host_error", "error": err.Error()})
		closeLog(rec, stderr)
		fmt.Fprintf(stderr, "gpurun: %v\n", err)
		return 1
	}
	defer lfs.Close()

	cacheDir := opts.WasmCache
	if cacheDir == "" {
		if home, herr := os.UserHomeDir(); herr == nil {
			cacheDir = filepath.Join(home, ".gpurun", "wasm-cache")
		}
	}
	wcache, cerr := runner.OpenCompilationCache(cacheDir)
	if cerr != nil {
		fmt.Fprintf(stderr, "gpurun: warning: %v (continuing without)\n", cerr)
	}
	if wcache != nil {
		defer wcache.Close(context.Background())
	}

	ctrl := ctl.New()
	stopCtl := lck.attach(ctx, ctrl, lfs.CkptDir(), opts, rec, stderr)
	defer stopCtl()
	code, err := runner.Run(ctx, p, dev, runner.Config{Control: ctrl, CompilationCache: wcache, Rec: rec, Heartbeat: opts.Heartbeat, HeartbeatTimeout: opts.HeartbeatTimeout, NoOutputCapture: opts.NoOutputCapture, SleepPrevented: sleepPrevented, LogsPruned: pruned, FS: lfs.FS}, stdout, stderr, extra)
	if err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintf(stderr, "gpurun: %v\n", err)
	}
	closeLog(rec, stderr)
	if opts.Out != "" {
		fmt.Fprintf(stderr, "gpurun: outputs: %s\n", opts.Out)
	}
	return code
}

func closeLog(rec *events.Recorder, stderr io.Writer) {
	if rec == nil {
		return
	}
	path := rec.Path()
	if err := rec.Close(); err != nil {
		fmt.Fprintf(stderr, "gpurun: warning: closing event log: %v\n", err)
		return
	}
	fmt.Fprintf(stderr, "gpurun: event log: %s\n", path)
}

func fsStat(p *pkg.Package, name string) (int64, error) {
	st, err := fs.Stat(p.FS, name)
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}
