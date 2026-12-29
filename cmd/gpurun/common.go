package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"gpurun/internal/rpcauth"
	"gpurun/internal/submit"
)

// version is the gpurun version announced to the server; set with
// -ldflags "-X main.version=1.2.3".
var version = "dev"

// usageError marks a command-line mistake (exit code 2).
type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func usagef(format string, a ...any) error { return usageError{fmt.Sprintf(format, a...)} }

// fail prints a one-line error and returns the exit code: 2 for usage mistakes, else 1.
func fail(stderr io.Writer, err error) int {
	fmt.Fprintf(stderr, "gpurun: %v\n", err)
	var ue usageError
	if errors.As(err, &ue) {
		return 2
	}
	return 1
}

func newFlagSet(name string, stderr io.Writer, usage string) *flag.FlagSet {
	fl := flag.NewFlagSet(name, flag.ContinueOnError)
	fl.SetOutput(stderr)
	fl.Usage = func() { fmt.Fprint(stderr, usage) }
	return fl
}

// parseFlags parses args; the second result is the exit code to use when ok is false.
func parseFlags(fl *flag.FlagSet, args []string) (ok bool, code int) {
	if err := fl.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return false, 0
		}
		return false, 2
	}
	return true, 0
}

// splitDashDash splits args at the first standalone "--".
func splitDashDash(args []string) (before, after []string) {
	for i, a := range args {
		if a == "--" {
			return args[:i], args[i+1:]
		}
	}
	return args, nil
}

// parseInterspersed parses flags that may appear before, between and after positional arguments.
func parseInterspersed(fl *flag.FlagSet, args []string) (pos []string, ok bool, code int) {
	for {
		if ok, code := parseFlags(fl, args); !ok {
			return nil, false, code
		}
		rest := fl.Args()
		if len(rest) == 0 {
			return pos, true, 0
		}
		pos = append(pos, rest[0])
		args = rest[1:]
	}
}

// listFlag is a repeatable string flag.
type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

// kvFlag is a repeatable k=v flag.
type kvFlag map[string]string

func (m *kvFlag) String() string { return fmt.Sprint(map[string]string(*m)) }
func (m *kvFlag) Set(v string) error {
	k, val, ok := strings.Cut(v, "=")
	if !ok || k == "" {
		return fmt.Errorf("%q: want key=value", v)
	}
	if *m == nil {
		*m = kvFlag{}
	}
	(*m)[k] = val
	return nil
}

// secondsFlag accepts plain seconds ("3600") or a Go duration ("90m"); stored in seconds.
type secondsFlag struct{ secs uint32 }

func (s *secondsFlag) String() string { return strconv.FormatUint(uint64(s.secs), 10) }
func (s *secondsFlag) Set(v string) error {
	if n, err := strconv.ParseUint(v, 10, 32); err == nil {
		s.secs = uint32(n)
		return nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 || d/time.Second > math.MaxUint32 {
		return fmt.Errorf("%q: want seconds or a duration like 90m", v)
	}
	s.secs = uint32(d / time.Second)
	return nil
}

// sizeFlag parses sizes like 20GiB, 512MiB, 4GB, 1.5G or plain bytes.
type sizeFlag struct{ n uint64 }

func (s *sizeFlag) String() string { return strconv.FormatUint(s.n, 10) }
func (s *sizeFlag) Set(v string) error {
	n, err := parseSize(v)
	if err != nil {
		return err
	}
	s.n = n
	return nil
}

var sizeUnits = map[string]float64{
	"": 1, "b": 1,
	"k": 1 << 10, "kib": 1 << 10, "m": 1 << 20, "mib": 1 << 20, "g": 1 << 30, "gib": 1 << 30, "t": 1 << 40, "tib": 1 << 40,
	"kb": 1e3, "mb": 1e6, "gb": 1e9, "tb": 1e12,
}

func parseSize(s string) (uint64, error) {
	t := strings.TrimSpace(s)
	i := len(t)
	for i > 0 && (t[i-1] < '0' || t[i-1] > '9') && t[i-1] != '.' {
		i--
	}
	num, unit := strings.TrimSpace(t[:i]), strings.ToLower(strings.TrimSpace(t[i:]))
	mult, ok := sizeUnits[unit]
	f, err := strconv.ParseFloat(num, 64)
	if !ok || err != nil || f < 0 || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("invalid size %q (examples: 4GiB, 512MiB, 1000000)", s)
	}
	v := f * mult
	if v >= math.MaxUint64 {
		return 0, fmt.Errorf("size %q is too large", s)
	}
	return uint64(v), nil
}

func humanSize(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func humanDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	case d < time.Minute:
		return fmt.Sprintf("%.1fs", d.Seconds())
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dd%02dh", int(d.Hours())/24, int(d.Hours())%24)
}

func newLogger(level string, w io.Writer) (*slog.Logger, error) {
	var l slog.Level
	if err := l.UnmarshalText([]byte(level)); err != nil {
		return nil, usagef("invalid --log-level %q (debug, info, warn, error)", level)
	}
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: l})), nil
}

// readToken reads a token file (whitespace trimmed, must be non-empty).
func readToken(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading token file: %w", err)
	}
	t := strings.TrimSpace(string(b))
	if t == "" {
		return "", fmt.Errorf("token file %s is empty", path)
	}
	return t, nil
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// connFlags are the options shared by every command that talks to a server as a submitter.
type connFlags struct {
	server, tokenFile, tlsCA, tlsName string
	insecure                          bool
}

// bind registers the flags on fl, defaulting to the current values (env on first use).
func (c *connFlags) bind(fl *flag.FlagSet) {
	if c.server == "" {
		c.server = os.Getenv("GPURUN_SERVER")
	}
	fl.StringVar(&c.server, "server", c.server, "server `HOST:PORT` (default $GPURUN_SERVER)")
	fl.StringVar(&c.tokenFile, "token-file", c.tokenFile, "file holding the submit token (default: $GPURUN_TOKEN)")
	fl.StringVar(&c.tlsCA, "tls-ca", c.tlsCA, "PEM `file` of the CA to trust instead of the system roots")
	fl.StringVar(&c.tlsName, "tls-server-name", c.tlsName, "TLS server name to verify (default: the host in --server)")
	fl.BoolVar(&c.insecure, "insecure", c.insecure, "use plaintext (no TLS) to reach the server")
}

func (c *connFlags) token() (string, error) {
	if c.tokenFile != "" {
		return readToken(c.tokenFile)
	}
	return strings.TrimSpace(os.Getenv("GPURUN_TOKEN")), nil
}

func (c *connFlags) tlsConfig() (*tls.Config, error) {
	if c.insecure {
		return nil, nil
	}
	return rpcauth.ClientTLS(c.tlsCA, c.tlsName)
}

func (c *connFlags) dial(ctx context.Context) (*submit.Client, error) {
	if c.server == "" {
		return nil, usagef("no server: pass --server HOST:PORT or set GPURUN_SERVER")
	}
	tok, err := c.token()
	if err != nil {
		return nil, err
	}
	tc, err := c.tlsConfig()
	if err != nil {
		return nil, err
	}
	return submit.Dial(ctx, submit.Options{Addr: c.server, Token: tok, TLS: tc, Insecure: c.insecure})
}

// rpcErr rewrites a gRPC error as a short human message.
func rpcErr(err error, c *connFlags) error {
	if err == nil {
		return nil
	}
	s := err.Error()
	switch {
	case strings.Contains(s, "code = Unauthenticated"), strings.Contains(s, "code = PermissionDenied"):
		return fmt.Errorf("server refused the token (%s)", trimRPC(s))
	case strings.Contains(s, "code = Unavailable"):
		hint := ""
		if c != nil && !c.insecure && (strings.Contains(s, "tls") || strings.Contains(s, "certificate") || strings.Contains(s, "handshake")) {
			hint = "; if the server is plaintext, pass --insecure; for a private CA pass --tls-ca"
		}
		return fmt.Errorf("cannot reach server: %s%s", trimRPC(s), hint)
	}
	return fmt.Errorf("%s", trimRPC(s))
}

func trimRPC(s string) string {
	if i := strings.Index(s, "desc = "); i >= 0 {
		return s[i+len("desc = "):]
	}
	return s
}

// clientCtx is a dialed submit client together with a signal-cancelled context.
type clientCtx struct {
	ctx context.Context
	cli *submit.Client
}

// withClient dials, runs fn with a signal-cancelled context, and closes the client.
func withClient(cf *connFlags, stdout, stderr io.Writer, fn func(*clientCtx) int) int {
	ctx, stop := signalContext()
	defer stop()
	cli, err := cf.dial(ctx)
	if err != nil {
		return fail(stderr, err)
	}
	defer cli.Close()
	return fn(&clientCtx{ctx: ctx, cli: cli})
}
