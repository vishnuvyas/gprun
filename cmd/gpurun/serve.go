package main

import (
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"gpurun/internal/rpcauth"
	"gpurun/internal/server"
	"gpurun/internal/web"
)

const serveUsage = `usage: gpurun serve --data-dir DIR [flags]
  --listen ADDR             listen address (default :7070)
  --data-dir DIR            database (gpurun.db), blobs and state live here (required)
  --store sqlite|files      job storage backend (default sqlite; "files" is the deprecated
                            one-directory-per-job layout, kept one release)
  --db-path FILE            SQLite file (default <data-dir>/gpurun.db)
  --db-sync full|normal     SQLite fsync level: full (default) survives power loss;
                            normal survives a crash of the process only
  --worker-token-file F     token workers must present (or $GPURUN_WORKER_TOKEN)
  --submit-token-file F     token submitters must present (or $GPURUN_SUBMIT_TOKEN)
  --token-file F            one token for both roles
  --tls-cert F --tls-key F  serve TLS
  --allow-plaintext         allow serving without TLS on a non-loopback address
  --insecure-no-auth        no tokens at all (loopback listeners only)
  --keep-weeks N            finished-job retention in weeks, 0 = forever (default 12)
  --reconnect-grace DUR     how long a lost worker's running job waits for it (default 15m)
  --max-attempts N          default attempts per job after worker loss (default 3)
  --max-output SIZE         default output limit per job (default 4GiB)
  --history-keep N          finished runs kept per package for runtime estimates (default 200; sqlite store only,
                            --store files has no run history and estimates fall back to hints and heuristics)
  --sjf-tiebreak            among queued jobs of EQUAL priority offer the one with the shorter estimated runtime
                            first (unknown estimates stay FIFO behind known ones; a job that waited over 1h is not
                            overtaken any more). Default off: strict FIFO within a priority
  --http-addr ADDR          live dashboard + JSON API (default 127.0.0.1:8080; see WEB.md, DIST.md section 17).
                            A non-loopback address needs --tls-cert/--tls-key (or --allow-plaintext) and tokens
  --no-http                 do not serve the dashboard
  --view-token-file F       token that may only VIEW the dashboard (or $GPURUN_VIEW_TOKEN); the submit token may
                            view too, the worker token may not
  --log-level L             debug|info|warn|error (default info)
`

type serveOpts struct {
	listen   string
	cfg      server.Config
	httpAddr string // "" = no dashboard
}

// isLoopbackListen reports whether a listen address binds loopback only.
func isLoopbackListen(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

func parseServe(args []string, stderr io.Writer) (*serveOpts, int) {
	fl := newFlagSet("serve", stderr, serveUsage)
	listen := fl.String("listen", ":7070", "")
	dataDir := fl.String("data-dir", "", "")
	workerTok := fl.String("worker-token-file", "", "")
	submitTok := fl.String("submit-token-file", "", "")
	bothTok := fl.String("token-file", "", "")
	cert := fl.String("tls-cert", "", "")
	key := fl.String("tls-key", "", "")
	keepWeeks := fl.Int("keep-weeks", 12, "")
	grace := fl.Duration("reconnect-grace", 15*time.Minute, "")
	maxAttempts := fl.Int("max-attempts", 3, "")
	var maxOut sizeFlag
	fl.Var(&maxOut, "max-output", "")
	noAuth := fl.Bool("insecure-no-auth", false, "")
	allowPlain := fl.Bool("allow-plaintext", false, "")
	level := fl.String("log-level", "info", "")
	storeKind := fl.String("store", server.StoreSQLite, "")
	dbPath := fl.String("db-path", "", "")
	dbSync := fl.String("db-sync", "full", "")
	histKeep := fl.Int("history-keep", 200, "")
	sjf := fl.Bool("sjf-tiebreak", false, "")
	httpAddr := fl.String("http-addr", "127.0.0.1:8080", "")
	noHTTP := fl.Bool("no-http", false, "")
	viewTok := fl.String("view-token-file", "", "")
	if ok, code := parseFlags(fl, args); !ok {
		return nil, code
	}
	opts, err := buildServe(fl.NArg(), *listen, *dataDir, *workerTok, *submitTok, *bothTok, *cert, *key, *keepWeeks, *grace, *maxAttempts, maxOut.n, *noAuth, *allowPlain, *level, stderr)
	if err != nil {
		return nil, fail(stderr, wrapCmd("serve", err))
	}
	switch *storeKind {
	case server.StoreSQLite, server.StoreFiles:
	default:
		return nil, fail(stderr, wrapCmd("serve", usagef("--store must be %q or %q, got %q", server.StoreSQLite, server.StoreFiles, *storeKind)))
	}
	if *storeKind == server.StoreFiles && *dbPath != "" {
		return nil, fail(stderr, wrapCmd("serve", usagef("--db-path only applies to --store sqlite")))
	}
	switch strings.ToLower(*dbSync) {
	case "full", "normal":
	default:
		return nil, fail(stderr, wrapCmd("serve", usagef("--db-sync must be full or normal, got %q", *dbSync)))
	}
	if *histKeep < 1 {
		return nil, fail(stderr, wrapCmd("serve", usagef("--history-keep must be at least 1")))
	}
	if !*noHTTP {
		if err := setupHTTP(opts, *httpAddr, *viewTok, *allowPlain, *noAuth); err != nil {
			return nil, fail(stderr, wrapCmd("serve", err))
		}
	}
	opts.cfg.HistoryKeep = *histKeep
	opts.cfg.SJFTiebreak = *sjf
	opts.cfg.Store = *storeKind
	opts.cfg.DBPath = *dbPath
	opts.cfg.DBSynchronous = strings.ToUpper(*dbSync)
	return opts, 0
}

// setupHTTP validates the dashboard's flags and reads the optional view token. The rules mirror the gRPC
// listener's (DIST.md section 3): a non-loopback address needs TLS (or --allow-plaintext) and tokens.
func setupHTTP(opts *serveOpts, addr, viewTokFile string, allowPlain, noAuth bool) error {
	if strings.TrimSpace(addr) == "" {
		return usagef("--http-addr must not be empty (use --no-http to disable the dashboard)")
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return usagef("--http-addr %q: %v", addr, err)
	}
	loop := isLoopbackListen(addr)
	if noAuth && !loop {
		return usagef("--insecure-no-auth only allows a loopback --http-addr such as 127.0.0.1:8080 (got %q); pass --no-http or a loopback address", addr)
	}
	if !loop && opts.cfg.TLS == nil && !allowPlain {
		return usagef("refusing to serve the dashboard in plaintext on non-loopback address %q: pass --tls-cert/--tls-key (or --allow-plaintext on a trusted network, or --no-http)", addr)
	}
	if viewTokFile != "" || os.Getenv("GPURUN_VIEW_TOKEN") != "" {
		if noAuth {
			return usagef("--insecure-no-auth conflicts with a view token")
		}
		tok, err := resolveToken(viewTokFile, "GPURUN_VIEW_TOKEN", "view", "--view-token-file")
		if err != nil {
			return err
		}
		if tok == opts.cfg.WorkerToken {
			return usagef("the view token must differ from the worker token (a worker token may not view the dashboard)")
		}
		opts.cfg.ViewToken = tok
	}
	opts.httpAddr = addr
	return nil
}

func buildServe(nargs int, listen, dataDir, workerTokFile, submitTokFile, bothTokFile, cert, key string, keepWeeks int, grace time.Duration, maxAttempts int, maxOut uint64, noAuth, allowPlain bool, level string, stderr io.Writer) (*serveOpts, error) {
	if nargs > 0 {
		return nil, usagef("unexpected argument; serve takes only flags")
	}
	if dataDir == "" {
		return nil, usagef("--data-dir is required")
	}
	if keepWeeks < 0 || maxAttempts < 0 || grace < 0 {
		return nil, usagef("--keep-weeks, --max-attempts and --reconnect-grace must not be negative")
	}
	if (cert == "") != (key == "") {
		return nil, usagef("--tls-cert and --tls-key must be given together")
	}
	logger, err := newLogger(level, stderr)
	if err != nil {
		return nil, err
	}
	if workerTokFile == "" {
		workerTokFile = bothTokFile
	}
	if submitTokFile == "" {
		submitTokFile = bothTokFile
	}
	cfg := server.Config{
		DataDir:               dataDir,
		ReconnectGrace:        grace,
		MaxAttempts:           maxAttempts,
		DefaultMaxOutputBytes: maxOut,
		KeepWeeks:             keepWeeks,
		Logger:                logger,
	}
	loopback := isLoopbackListen(listen)
	if noAuth {
		if workerTokFile != "" || submitTokFile != "" || os.Getenv("GPURUN_WORKER_TOKEN") != "" || os.Getenv("GPURUN_SUBMIT_TOKEN") != "" {
			return nil, usagef("--insecure-no-auth conflicts with token settings")
		}
		if !loopback {
			return nil, usagef("--insecure-no-auth is only allowed on a loopback --listen address such as 127.0.0.1:7070 (got %q)", listen)
		}
		cfg.AllowNoAuth = true
		logger.Warn("authentication disabled (--insecure-no-auth)")
	} else {
		if cfg.WorkerToken, err = resolveToken(workerTokFile, "GPURUN_WORKER_TOKEN", "worker", "--worker-token-file"); err != nil {
			return nil, err
		}
		if cfg.SubmitToken, err = resolveToken(submitTokFile, "GPURUN_SUBMIT_TOKEN", "submit", "--submit-token-file"); err != nil {
			return nil, err
		}
	}
	if cert != "" {
		if cfg.TLS, err = rpcauth.ServerTLS(cert, key); err != nil {
			return nil, fmt.Errorf("loading TLS certificate: %w", err)
		}
	} else if !loopback && !allowPlain {
		return nil, usagef("refusing to serve plaintext on non-loopback address %q: pass --tls-cert/--tls-key (or --allow-plaintext on a trusted network)", listen)
	}
	return &serveOpts{listen: listen, cfg: cfg}, nil
}

func resolveToken(file, env, role, flagName string) (string, error) {
	if file != "" {
		return readToken(file)
	}
	if v := strings.TrimSpace(os.Getenv(env)); v != "" {
		return v, nil
	}
	return "", usagef("no %s token: pass %s (or --token-file) or set $%s; or --insecure-no-auth for loopback testing", role, flagName, env)
}

func cmdServe(args []string, stdout, stderr io.Writer) int {
	opts, code := parseServe(args, stderr)
	if opts == nil {
		return code
	}
	lis, err := net.Listen("tcp", opts.listen)
	if err != nil {
		return fail(stderr, fmt.Errorf("serve: %w", err))
	}
	var hlis net.Listener
	if opts.httpAddr != "" {
		if hlis, err = net.Listen("tcp", opts.httpAddr); err != nil {
			lis.Close()
			return fail(stderr, fmt.Errorf("serve: dashboard: %w (use --http-addr, or --no-http)", err))
		}
	}
	srv, err := server.New(opts.cfg)
	if err != nil {
		lis.Close()
		if hlis != nil {
			hlis.Close()
		}
		return fail(stderr, fmt.Errorf("serve: %w", err))
	}
	defer srv.Close()
	ctx, stop := signalContext()
	defer stop()
	opts.cfg.Logger.Info("gpurun server listening", "addr", lis.Addr().String(), "data_dir", opts.cfg.DataDir, "store", opts.cfg.Store, "tls", opts.cfg.TLS != nil, "version", version)

	var webDone chan error
	if hlis != nil {
		ws, err := web.New(web.Config{Server: srv, Tokens: srv.Tokens(), NoAuth: srv.NoAuth(), TLSConfig: opts.cfg.TLS,
			Addr: hlis.Addr().String(), Logger: opts.cfg.Logger})
		if err != nil {
			lis.Close()
			hlis.Close()
			return fail(stderr, fmt.Errorf("serve: dashboard: %w", err))
		}
		scheme := "http"
		if opts.cfg.TLS != nil {
			scheme = "https"
		}
		opts.cfg.Logger.Info("dashboard listening", "url", scheme+"://"+hlis.Addr().String()+"/", "auth", !srv.NoAuth())
		webDone = make(chan error, 1)
		go func() { webDone <- ws.Serve(ctx, hlis) }()
	}
	err = srv.Serve(ctx, lis)
	stop() // the dashboard ends with the gRPC server, whichever stopped first
	if webDone != nil {
		if werr := <-webDone; werr != nil && err == nil {
			err = fmt.Errorf("dashboard: %w", werr)
		}
	}
	if err != nil {
		return fail(stderr, fmt.Errorf("serve: %w", err))
	}
	opts.cfg.Logger.Info("server stopped")
	return 0
}
