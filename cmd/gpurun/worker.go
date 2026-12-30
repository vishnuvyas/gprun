package main

import (
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"gpurun/internal/client"
	"gpurun/internal/gpu"
	"gpurun/internal/shares"
)

const clientUsage = `usage: gpurun client --server HOST:PORT [flags]
  --server HOST:PORT        server to work for (default $GPURUN_SERVER)
  --token-file F            worker token file (default: $GPURUN_TOKEN)
  --name N                  worker name (default: hostname)
  --work-dir DIR            staging area: worker id, blob cache, jobs, logs (default ~/.gpurun/worker)
  --cpu-slots N|auto        CPU slots to advertise: how many single-core jobs run at once (default auto: one per
                            logical core the runtime may use; in a container that is the cgroup CPU limit, e.g.
                            docker --cpus=2.5 gives 3). N may exceed the core count. A job holds 1 slot (more if
                            it asks), so a 16-core worker runs 16 jobs side by side. Slots are accounting, not
                            CPU pinning
  --reserve-cores K         keep K cores out of the automatic --cpu-slots count, for the OS and the worker
                            itself (default 0; ignored with an explicit N)
  --gpu-slots SEL           which GPU adapters get a slot: auto (default: every adapter that is a GPU, software
                            rasterisers excluded), none, or adapter indices like 0,2 (see --list-gpus). Each GPU
                            slot is one adapter used by one job at a time; a job needing a GPU holds one GPU slot
                            in addition to its CPU slots. A CGO_ENABLED=0 build has no GPU slots
  --list-gpus               print the adapters and their indices, then exit
  --max-jobs N              deprecated alias for --cpu-slots N (to be removed after one release)
  --label k=v               label announced to the server (repeatable)
  --cache-size SIZE         blob cache cap (default 20GiB)
  --share NAME=/local/path  shared file share (NFS/SMB/...) mounted here, under a logical NAME that
                            submitters use (repeatable). Jobs may read inputs from it in place, read-only
                            (never written); only NAME is announced to the server, never the path.
                            Files are verified before use (sha256 on first use, then size+mtime; the
                            result is remembered in <work-dir>/shares-index.json)
  --lazy-min-size SIZE      load inputs of at least SIZE lazily (blocks fetched from the server on first read, the
                            job starts at once) unless the submitter said --no-lazy. Default 0: only inputs the
                            submitter marked lazy (--input-lazy/--lazy) are lazy; a good value for big-data
                            workers is 1GiB. Cached and shared-file inputs are never lazy
  --no-lazy                 never load inputs lazily (jobs asking for it get a normal download)
  --lazy-block-size SIZE    lazy cache block size, a multiple of 1MiB (default 4MiB). Partial blobs cached with
                            another block size are discarded
  --lazy-parallel N         concurrent range streams for lazy inputs, worker-wide (default 4)
  --lazy-readahead SIZE     after sequential reads, prefetch this much beyond the read (default 16MiB, 0 = off)
  --lazy-fill               while a job holds a lazy input, also fetch its remaining blocks in the background
                            (low priority); once complete it is verified and joins the normal blob cache
  --lazy-stall-timeout D    abort (and retry) a range stream that delivers no data for this long (default 2m)
  --progress-interval D     how often a running job's live ETA (from the guest's heartbeat progress) is reported to
                            the server (default 15s; it is also sent when the run starts and on pause/resume)
  --tls-ca F                trust this CA instead of the system roots
  --tls-server-name N       TLS server name to verify
  --insecure                plaintext connection (no TLS)
  --finish-jobs             on shutdown wait for running jobs instead of cancelling them
  --no-gpu                  CPU-only worker: alias for --gpu-slots none
  --allow-sleep             do not hold a caffeinate assertion while running (macOS)
  --log-level L             debug|info|warn|error (default info)
`

type clientOpts struct {
	cfg        client.Config
	allowSleep bool
	logger     *slog.Logger
	listGPUs   bool
}

func parseClient(args []string, stderr io.Writer) (*clientOpts, int) {
	fl := newFlagSet("client", stderr, clientUsage)
	var cf connFlags
	cf.bind(fl)
	name := fl.String("name", "", "")
	workDir := fl.String("work-dir", "", "")
	cpuSlots := fl.String("cpu-slots", "auto", "")
	reserve := fl.Int("reserve-cores", 0, "")
	gpuSlots := fl.String("gpu-slots", "auto", "")
	listGPUs := fl.Bool("list-gpus", false, "")
	maxJobs := fl.Int("max-jobs", 0, "")
	var labels kvFlag
	fl.Var(&labels, "label", "")
	var shareFlags listFlag
	fl.Var(&shareFlags, "share", "")
	cache := sizeFlag{n: 20 << 30}
	fl.Var(&cache, "cache-size", "")
	noLazy := fl.Bool("no-lazy", false, "")
	lazyMin := sizeFlag{}
	fl.Var(&lazyMin, "lazy-min-size", "")
	lazyBlock := sizeFlag{n: 4 << 20}
	fl.Var(&lazyBlock, "lazy-block-size", "")
	lazyPar := fl.Int("lazy-parallel", 4, "")
	lazyRA := sizeFlag{n: 16 << 20}
	fl.Var(&lazyRA, "lazy-readahead", "")
	lazyFill := fl.Bool("lazy-fill", false, "")
	lazyStall := secondsFlag{secs: 120}
	fl.Var(&lazyStall, "lazy-stall-timeout", "")
	progressEvery := fl.Duration("progress-interval", 15*time.Second, "")
	finish := fl.Bool("finish-jobs", false, "")
	noGPU := fl.Bool("no-gpu", false, "")
	allowSleep := fl.Bool("allow-sleep", false, "")
	level := fl.String("log-level", "info", "")
	if ok, code := parseFlags(fl, args); !ok {
		return nil, code
	}
	var shareMap map[string]string
	var cpuSlotsN int
	var maxJobsSet bool
	err := func() error {
		if fl.NArg() > 0 {
			return usagef("unexpected argument %q; client takes only flags", fl.Arg(0))
		}
		if cf.server == "" {
			return usagef("no server: pass --server HOST:PORT or set GPURUN_SERVER")
		}
		if *maxJobs != 0 {
			if *maxJobs < 1 {
				return usagef("--max-jobs must be at least 1")
			}
			maxJobsSet = true
			fmt.Fprintln(stderr, "gpurun: --max-jobs is deprecated: use --cpu-slots (it is now an alias)")
		}
		var cerr error
		if cpuSlotsN, cerr = parseCPUSlots(*cpuSlots); cerr != nil {
			return usagef("%v", cerr)
		}
		if cpuSlotsN > 0 && maxJobsSet {
			return usagef("--max-jobs and --cpu-slots both given: use --cpu-slots only")
		}
		if *reserve < 0 {
			return usagef("--reserve-cores must not be negative")
		}
		if _, gerr := gpu.ParseSelection(*gpuSlots); gerr != nil {
			return usagef("--gpu-slots: %v", gerr)
		}
		if *noGPU && strings.TrimSpace(strings.ToLower(*gpuSlots)) != "auto" && strings.TrimSpace(strings.ToLower(*gpuSlots)) != "none" {
			return usagef("--no-gpu and --gpu-slots %s contradict each other", *gpuSlots)
		}
		if cache.n > 1<<62 {
			return usagef("--cache-size is too large")
		}
		if lazyBlock.n < 1<<20 || lazyBlock.n%(1<<20) != 0 || lazyBlock.n > 1<<30 {
			return usagef("--lazy-block-size must be a multiple of 1MiB, at most 1GiB")
		}
		if *lazyPar < 1 {
			return usagef("--lazy-parallel must be at least 1")
		}
		if lazyMin.n > 1<<62 || lazyRA.n > 1<<40 {
			return usagef("--lazy-min-size / --lazy-readahead is too large")
		}
		if lazyStall.secs == 0 {
			return usagef("--lazy-stall-timeout must be positive")
		}
		if *progressEvery < time.Second {
			return usagef("--progress-interval must be at least 1s")
		}
		var serr error
		if shareMap, serr = parseShares(shareFlags); serr != nil {
			return usagef("%v", serr)
		}
		return nil
	}()
	var logger *slog.Logger
	var cfg client.Config
	if err == nil {
		logger, err = newLogger(*level, stderr)
	}
	if err == nil {
		var tok string
		if tok, err = cf.token(); err == nil {
			cfg = client.Config{
				ServerAddr: cf.server, Token: tok, Insecure: cf.insecure,
				Name: *name, WorkDir: *workDir, MaxJobs: *maxJobs, CPUSlots: cpuSlotsN, ReserveCores: *reserve,
				GPUSlots: *gpuSlots, Labels: labels, Shares: shareMap,
				CacheBytes: int64(cache.n), FinishJobs: *finish, NoGPU: *noGPU,
				NoLazy: *noLazy, LazyMinSize: int64(lazyMin.n), LazyBlockSize: int64(lazyBlock.n), LazyParallel: *lazyPar,
				LazyReadAhead: lazyRAValue(lazyRA.n), LazyFill: *lazyFill, LazyStallTimeout: time.Duration(lazyStall.secs) * time.Second,
				GPUs: gpuProvider, Version: version, Logger: logger, ProgressInterval: *progressEvery,
			}
			if cfg.TLS, err = cf.tlsConfig(); err == nil && tok == "" {
				logger.Warn("no worker token configured (--token-file or $GPURUN_TOKEN); only a --insecure-no-auth server will accept this worker")
			}
		}
	}
	if err != nil {
		return nil, fail(stderr, wrapCmd("client", err))
	}
	return &clientOpts{cfg: cfg, allowSleep: *allowSleep, logger: logger, listGPUs: *listGPUs}, 0
}

// parseCPUSlots reads --cpu-slots: "auto" (0 = let the worker count cores) or a number of at
// least 1. Zero is refused: every job needs a CPU slot, so a worker without any could not run
// anything (stop it, or drain it, instead).
func parseCPUSlots(s string) (int, error) {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" || s == "auto" {
		return 0, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 1024 {
		return 0, fmt.Errorf("--cpu-slots: want auto or a number from 1 to 1024 (every job needs a cpu slot, so 0 would run nothing), got %q", s)
	}
	return n, nil
}

// lazyRAValue maps --lazy-readahead to client.Config.LazyReadAhead (0 there means "default").
func lazyRAValue(n uint64) int64 {
	if n == 0 {
		return -1
	}
	return int64(n)
}

// parseShares turns repeated NAME=/path flags into a map; names must be unique and valid.
func parseShares(flags []string) (map[string]string, error) {
	if len(flags) == 0 {
		return nil, nil
	}
	m := map[string]string{}
	for _, f := range flags {
		name, path, err := shares.ParseFlag(f)
		if err != nil {
			return nil, fmt.Errorf("--share %w", err)
		}
		if _, dup := m[name]; dup {
			return nil, fmt.Errorf("--share %s given twice", name)
		}
		m[name] = path
	}
	if _, err := shares.New(m); err != nil {
		return nil, fmt.Errorf("--share: %w", err)
	}
	return m, nil
}

func wrapCmd(cmd string, err error) error {
	if ue, ok := err.(usageError); ok {
		return usageError{cmd + ": " + strings.TrimSpace(ue.msg)}
	}
	return fmt.Errorf("%s: %w", cmd, err)
}

func cmdClient(args []string, stdout, stderr io.Writer) int {
	opts, code := parseClient(args, stderr)
	if opts == nil {
		return code
	}
	if opts.listGPUs {
		return printGPUs(stdout, stderr)
	}
	ctx, stop := signalContext()
	defer stop()
	if !opts.allowSleep {
		if stopAwake, ok := preventSleep(); ok {
			defer stopAwake()
			opts.logger.Info("holding a caffeinate assertion so the machine stays awake (--allow-sleep to opt out)")
		}
	}
	if err := client.Run(ctx, opts.cfg); err != nil {
		return fail(stderr, fmt.Errorf("client: %w", err))
	}
	return 0
}

// printGPUs implements --list-gpus.
func printGPUs(stdout, stderr io.Writer) int {
	all, err := gpuProvider.Adapters()
	if err != nil {
		fmt.Fprintf(stderr, "gpurun: client: %v\n", err)
		return 1
	}
	if len(all) == 0 {
		fmt.Fprintln(stdout, "no GPU adapters found")
		return 0
	}
	fmt.Fprintln(stdout, "INDEX  TYPE            BACKEND  NAME  (auto skips type cpu)")
	for _, a := range all {
		fmt.Fprintf(stdout, "%-6d %-15s %-8s %s\n", a.Index, a.Info.DeviceType, a.Info.Backend, a.Info.Name)
	}
	return 0
}
