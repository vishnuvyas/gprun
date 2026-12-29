package main

import (
	"fmt"
	"io"
	"log/slog"
	"strings"

	"gpurun/internal/client"
	"gpurun/internal/shares"
)

const clientUsage = `usage: gpurun client --server HOST:PORT [flags]
  --server HOST:PORT        server to work for (default $GPURUN_SERVER)
  --token-file F            worker token file (default: $GPURUN_TOKEN)
  --name N                  worker name (default: hostname)
  --work-dir DIR            staging area: worker id, blob cache, jobs, logs (default ~/.gpurun/worker)
  --max-jobs N              concurrent jobs (default 1; the GPU is shared)
  --label k=v               label announced to the server (repeatable)
  --cache-size SIZE         blob cache cap (default 20GiB)
  --share NAME=/local/path  shared file share (NFS/SMB/...) mounted here, under a logical NAME that
                            submitters use (repeatable). Jobs may read inputs from it in place, read-only
                            (never written); only NAME is announced to the server, never the path.
                            Files are verified before use (sha256 on first use, then size+mtime; the
                            result is remembered in <work-dir>/shares-index.json)
  --tls-ca F                trust this CA instead of the system roots
  --tls-server-name N       TLS server name to verify
  --insecure                plaintext connection (no TLS)
  --finish-jobs             on shutdown wait for running jobs instead of cancelling them
  --no-gpu                  CPU-only worker (never opens the GPU)
  --allow-sleep             do not hold a caffeinate assertion while running (macOS)
  --log-level L             debug|info|warn|error (default info)
`

type clientOpts struct {
	cfg        client.Config
	allowSleep bool
	logger     *slog.Logger
}

func parseClient(args []string, stderr io.Writer) (*clientOpts, int) {
	fl := newFlagSet("client", stderr, clientUsage)
	var cf connFlags
	cf.bind(fl)
	name := fl.String("name", "", "")
	workDir := fl.String("work-dir", "", "")
	maxJobs := fl.Int("max-jobs", 1, "")
	var labels kvFlag
	fl.Var(&labels, "label", "")
	var shareFlags listFlag
	fl.Var(&shareFlags, "share", "")
	cache := sizeFlag{n: 20 << 30}
	fl.Var(&cache, "cache-size", "")
	finish := fl.Bool("finish-jobs", false, "")
	noGPU := fl.Bool("no-gpu", false, "")
	allowSleep := fl.Bool("allow-sleep", false, "")
	level := fl.String("log-level", "info", "")
	if ok, code := parseFlags(fl, args); !ok {
		return nil, code
	}
	var shareMap map[string]string
	err := func() error {
		if fl.NArg() > 0 {
			return usagef("unexpected argument %q; client takes only flags", fl.Arg(0))
		}
		if cf.server == "" {
			return usagef("no server: pass --server HOST:PORT or set GPURUN_SERVER")
		}
		if *maxJobs < 1 {
			return usagef("--max-jobs must be at least 1")
		}
		if cache.n > 1<<62 {
			return usagef("--cache-size is too large")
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
				Name: *name, WorkDir: *workDir, MaxJobs: *maxJobs, Labels: labels, Shares: shareMap,
				CacheBytes: int64(cache.n), FinishJobs: *finish, NoGPU: *noGPU,
				NewDevice: newDevice, Version: version, Logger: logger,
			}
			if cfg.TLS, err = cf.tlsConfig(); err == nil && tok == "" {
				logger.Warn("no worker token configured (--token-file or $GPURUN_TOKEN); only a --insecure-no-auth server will accept this worker")
			}
		}
	}
	if err != nil {
		return nil, fail(stderr, wrapCmd("client", err))
	}
	return &clientOpts{cfg: cfg, allowSleep: *allowSleep, logger: logger}, 0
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
