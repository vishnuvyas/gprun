// Package web serves the live dashboard of `gpurun serve` (WEB.md): a read-only JSON API under
// /api/v1, Server-Sent Events for live updates, job logs, the blobs a browser preview needs, and the
// embedded single-page UI. It reads the server's state through the view API in internal/server
// (webview.go) and never mutates anything.
package web

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"gpurun/internal/rpcauth"
	"gpurun/internal/server"
)

// Config configures a Server.
type Config struct {
	Server *server.Server
	// Tokens maps tokens to roles: a token with RoleView or RoleSubmit may view; RoleWorker alone may not.
	Tokens rpcauth.Tokens
	// NoAuth disables authentication (`gpurun serve --insecure-no-auth`). Allowed only when the HTTP
	// listener is on a loopback address; requests are then also checked for a loopback Host header
	// (DNS-rebinding protection) and refused when the browser says they are cross-site.
	NoAuth bool
	// TLSConfig serves HTTPS (the same certificate as gRPC). With it set, session cookies get the
	// Secure attribute and the __Host- prefix. TLS=true without TLSConfig is for a TLS-terminating
	// proxy or a test server that brings its own listener.
	TLSConfig *tls.Config
	TLS       bool
	// Addr is the address the listener is bound to (informational; used for the Host check).
	Addr string

	SessionTTL time.Duration // default 12h
	Logger     *slog.Logger
	Now        func() time.Time

	// Limits (zero = default).
	MaxStreams      int // concurrent SSE connections, all clients (default 200)
	MaxStreamsPerIP int // concurrent SSE connections from one address (default 20)
	MaxBlobStreams  int // concurrent blob downloads (default 32)
	LoginFailures   int // failed logins from one address before it is locked out (default 5)
	LoginWindow     time.Duration
	LoginLockout    time.Duration // first lockout; doubles per further failure up to 15 min (default 1 min)
	// Heartbeat is the interval of SSE heartbeat comments (default 15 s).
	Heartbeat time.Duration
	// UIDir, when set, serves the UI from this directory instead of the embedded copy (development).
	UIDir string
}

// Server is the HTTP side of `gpurun serve`.
type Server struct {
	cfg  Config
	srv  *server.Server
	log  *slog.Logger
	now  func() time.Time
	auth *authenticator
	lim  *loginLimiter
	hub  *streamHub
	logs *logReader
	pre  *previewer
	mux  *http.ServeMux
	ui   http.Handler

	blobSem chan struct{}
}

// New builds the dashboard. It does not listen: use Serve.
func New(cfg Config) (*Server, error) {
	if cfg.Server == nil {
		return nil, errors.New("web: Server is required")
	}
	if cfg.NoAuth && len(cfg.Tokens) > 0 {
		return nil, errors.New("web: NoAuth conflicts with tokens")
	}
	if !cfg.NoAuth {
		viewers := 0
		for _, r := range cfg.Tokens {
			if r.CanView() {
				viewers++
			}
		}
		if viewers == 0 {
			return nil, errors.New("web: no token with the submit or view role is configured, so nobody could log in (use a submit token or --view-token-file, or --insecure-no-auth on loopback)")
		}
	}
	if cfg.NoAuth && cfg.Addr != "" && !isLoopbackAddr(cfg.Addr) {
		return nil, errors.New("web: authentication can only be disabled on a loopback address")
	}
	if cfg.TLSConfig != nil {
		cfg.TLS = true
	}
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = 12 * time.Hour
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.MaxStreams <= 0 {
		cfg.MaxStreams = 200
	}
	if cfg.MaxStreamsPerIP <= 0 {
		cfg.MaxStreamsPerIP = 20
	}
	if cfg.MaxBlobStreams <= 0 {
		cfg.MaxBlobStreams = 32
	}
	s := &Server{cfg: cfg, srv: cfg.Server, log: cfg.Logger, now: cfg.Now, blobSem: make(chan struct{}, cfg.MaxBlobStreams)}
	var err error
	if s.auth, err = newAuthenticator(cfg); err != nil {
		return nil, err
	}
	s.lim = newLoginLimiter(cfg)
	s.hub = newStreamHub(s)
	s.logs = &logReader{s: s, cache: newSummaryCache(64)}
	s.pre = newPreviewer(s)
	s.ui = uiHandler(cfg.UIDir)
	s.routes()
	return s, nil
}

// Handler is the whole site: security headers around the router.
func (s *Server) Handler() http.Handler { return s.secure(s.mux) }

// Serve serves on lis until ctx is done, then shuts down gracefully (long-lived streams are closed
// first: they would otherwise hold the shutdown open).
func (s *Server) Serve(ctx context.Context, lis net.Listener) error {
	hs := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    32 << 10,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
	}
	errc := make(chan error, 1)
	if s.cfg.TLSConfig != nil {
		hs.TLSConfig = s.cfg.TLSConfig.Clone()
		hs.TLSConfig.NextProtos = []string{"h2", "http/1.1"}
		go func() { errc <- hs.ServeTLS(lis, "", "") }()
	} else {
		go func() { errc <- hs.Serve(lis) }()
	}
	select {
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}
	s.hub.closeAll()
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := hs.Shutdown(sctx); err != nil {
		hs.Close()
	}
	<-errc
	return nil
}

func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(trimBrackets(host))
	return ip != nil && ip.IsLoopback()
}

func trimBrackets(h string) string {
	if len(h) > 1 && h[0] == '[' && h[len(h)-1] == ']' {
		return h[1 : len(h)-1]
	}
	return h
}

func (c *Config) heartbeat() time.Duration {
	if c.Heartbeat > 0 {
		return c.Heartbeat
	}
	return 15 * time.Second
}
