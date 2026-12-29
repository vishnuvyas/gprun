package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gpurun/internal/pb"
	"gpurun/internal/pkg"
	"gpurun/internal/submit"
)

const submitUsage = `usage: gpurun submit [--server HOST:PORT] [flags] PKG.tar [-- guest args...]
  --server HOST:PORT        server (default $GPURUN_SERVER); --token-file F or $GPURUN_TOKEN
  --tls-ca F, --tls-server-name N, --insecure   transport (plaintext needs --insecure)
  --input GUESTPATH=FILE    add a file as /in/GUESTPATH (repeatable)
  --input-dir DIR           add every regular file under DIR, by relative path (repeatable; symlinks skipped)
  --param k=v               a parameter, visible in /job/spec.json (repeatable)
  --name N                  job name (default: the package name)
  --label k=v               job label for listing (repeatable)
  --require-gpu             run only on a worker with a GPU
  --worker NAME             pin to a worker by name or id
  --timeout S               overall time limit, seconds or a duration like 90m
  --heartbeat-timeout S     guest liveness limit, seconds or a duration
  --max-output SIZE         output size limit (e.g. 2GiB)
  --wait, --follow          stream the job's events until it ends, download outputs, exit with its exit code
  --out DIR                 where --wait puts outputs (default ./<job_id>-out)
Prints the job id on stdout. With --wait the exit code is the job's (0 ok, 124 timeout, 125 heartbeat,
70 gpu error, 130 canceled, else the guest's exit code or 1).
`

type inputSpec struct {
	Guest string // path under /in
	Local string // file on this machine
}

type submitOpts struct {
	conn       connFlags
	pkgPath    string
	guestArgs  []string
	inputs     []inputSpec
	inputDirs  []string
	params     kvFlag
	name       string
	labels     kvFlag
	requireGPU bool
	worker     string
	timeout    secondsFlag
	hbTimeout  secondsFlag
	maxOut     sizeFlag
	wait       bool
	out        string
}

type inputFlag struct{ list *[]inputSpec }

func (f inputFlag) String() string { return "" }
func (f inputFlag) Set(v string) error {
	g, l, ok := strings.Cut(v, "=")
	if !ok || g == "" || l == "" {
		return fmt.Errorf("%q: want GUESTPATH=LOCALFILE", v)
	}
	if err := submit.ValidRelPath(g); err != nil {
		return fmt.Errorf("guest path %q: %w", g, err)
	}
	*f.list = append(*f.list, inputSpec{Guest: g, Local: l})
	return nil
}

func parseSubmit(args []string, stderr io.Writer) (*submitOpts, int) {
	o := &submitOpts{}
	pre, guestArgs := splitDashDash(args)
	o.guestArgs = guestArgs
	fl := newFlagSet("submit", stderr, submitUsage)
	o.conn.bind(fl)
	fl.Var(inputFlag{&o.inputs}, "input", "")
	var dirs listFlag
	fl.Var(&dirs, "input-dir", "")
	fl.Var(&o.params, "param", "")
	fl.StringVar(&o.name, "name", "", "")
	fl.Var(&o.labels, "label", "")
	fl.BoolVar(&o.requireGPU, "require-gpu", false, "")
	fl.StringVar(&o.worker, "worker", "", "")
	fl.Var(&o.timeout, "timeout", "")
	fl.Var(&o.hbTimeout, "heartbeat-timeout", "")
	fl.Var(&o.maxOut, "max-output", "")
	fl.BoolVar(&o.wait, "wait", false, "")
	follow := fl.Bool("follow", false, "")
	fl.StringVar(&o.out, "out", "", "")
	pos, ok, code := parseInterspersed(fl, pre)
	if !ok {
		return nil, code
	}
	o.inputDirs = dirs
	o.wait = o.wait || *follow
	var err error
	switch {
	case len(pos) != 1:
		err = usagef("submit: want exactly one package (PKG.tar), got %d", len(pos))
	case o.out != "" && !o.wait:
		err = usagef("submit: --out needs --wait (or --follow)")
	case o.conn.server == "":
		err = usagef("submit: no server: pass --server HOST:PORT or set GPURUN_SERVER")
	}
	if err != nil {
		fmt.Fprintf(stderr, "gpurun: %v\n", err)
		return nil, 2
	}
	o.pkgPath = pos[0]
	return o, 0
}

// expandInputs resolves --input and --input-dir into the final, validated input list.
func expandInputs(o *submitOpts) ([]inputSpec, int, error) {
	var out []inputSpec
	seen := map[string]string{}
	add := func(g, l string) error {
		if prev, dup := seen[g]; dup {
			return fmt.Errorf("input path %q given twice (%s and %s)", g, prev, l)
		}
		seen[g] = l
		out = append(out, inputSpec{g, l})
		return nil
	}
	for _, in := range o.inputs {
		st, err := os.Stat(in.Local)
		if err != nil {
			return nil, 0, fmt.Errorf("--input %s: %w", in.Guest, err)
		}
		if !st.Mode().IsRegular() {
			return nil, 0, fmt.Errorf("--input %s: %s is not a regular file", in.Guest, in.Local)
		}
		if err := add(in.Guest, in.Local); err != nil {
			return nil, 0, err
		}
	}
	skipped := 0
	for _, dir := range o.inputDirs {
		st, err := os.Stat(dir)
		if err != nil {
			return nil, 0, fmt.Errorf("--input-dir: %w", err)
		}
		if !st.IsDir() {
			return nil, 0, fmt.Errorf("--input-dir: %s is not a directory", dir)
		}
		err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			if !d.Type().IsRegular() { // symlinks (never followed), sockets, devices
				skipped++
				return nil
			}
			rel, err := filepath.Rel(dir, p)
			if err != nil {
				return err
			}
			g := filepath.ToSlash(rel)
			if err := submit.ValidRelPath(g); err != nil {
				return fmt.Errorf("%s: %w", p, err)
			}
			return add(g, p)
		})
		if err != nil {
			return nil, 0, fmt.Errorf("--input-dir %s: %w", dir, err)
		}
	}
	// a path may not be both a file and a directory
	for g := range seen {
		parts := strings.Split(g, "/")
		for i := 1; i < len(parts); i++ {
			if _, clash := seen[strings.Join(parts[:i], "/")]; clash {
				return nil, 0, fmt.Errorf("input %q is both a file and a directory", strings.Join(parts[:i], "/"))
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Guest < out[j].Guest })
	return out, skipped, nil
}

func submitterName() string {
	host, _ := os.Hostname()
	name := os.Getenv("USER")
	if u, err := user.Current(); err == nil && u.Username != "" {
		name = u.Username
	}
	if name == "" {
		return host
	}
	return name + "@" + host
}

func cmdSubmit(args []string, stdout, stderr io.Writer) int {
	o, code := parseSubmit(args, stderr)
	if o == nil {
		return code
	}
	ctx, stop := signalContext()
	defer stop()
	p, err := pkg.Read(o.pkgPath)
	if err != nil {
		return fail(stderr, err)
	}
	inputs, skipped, err := expandInputs(o)
	if err != nil {
		return fail(stderr, err)
	}
	if skipped > 0 {
		fmt.Fprintf(stderr, "gpurun: skipped %d symlink/special file(s) under --input-dir\n", skipped)
	}
	cli, err := o.conn.dial(ctx)
	if err != nil {
		return fail(stderr, err)
	}
	defer cli.Close()
	cli.OnUpload = func(name string, ref *pb.BlobRef, uploaded bool) {
		if uploaded {
			fmt.Fprintf(stderr, "uploaded %s (%s)\n", name, humanSize(ref.Size))
		} else {
			fmt.Fprintf(stderr, "on server %s (%s)\n", name, humanSize(ref.Size))
		}
	}
	cli.OnProgress = newProgressPrinter(stderr)

	spec := &pb.JobSpec{
		Name:      o.name,
		Args:      o.guestArgs,
		Params:    o.params,
		Labels:    o.labels,
		Submitter: submitterName(),
		Requirements: &pb.Requirements{
			Gpu:    o.requireGPU,
			Worker: o.worker,
		},
		Limits: &pb.JobLimits{TimeoutSeconds: o.timeout.secs, HeartbeatTimeoutSeconds: o.hbTimeout.secs, MaxOutputBytes: o.maxOut.n},
	}
	if spec.Name == "" {
		spec.Name = p.Manifest.Name
	}
	if spec.Package, err = cli.UploadFile(ctx, o.pkgPath); err != nil {
		return fail(stderr, rpcErr(err, &o.conn))
	}
	for _, in := range inputs {
		ref, err := cli.UploadFile(ctx, in.Local)
		if err != nil {
			return fail(stderr, rpcErr(err, &o.conn))
		}
		spec.Inputs = append(spec.Inputs, &pb.InputFile{Path: in.Guest, Blob: ref})
	}
	id, err := cli.Submit(ctx, spec)
	if err != nil {
		return fail(stderr, rpcErr(err, &o.conn))
	}
	fmt.Fprintln(stdout, id)
	if !o.wait {
		return 0
	}
	return waitJob(ctx, cli, &o.conn, id, o.out, stdout, stderr)
}

// newProgressPrinter prints a throttled progress line for large transfers.
func newProgressPrinter(w io.Writer) func(string, uint64, uint64) {
	var mu sync.Mutex
	last := map[string]time.Time{}
	return func(name string, done, total uint64) {
		if total < 16<<20 || done == total {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if time.Since(last[name]) < 2*time.Second {
			return
		}
		last[name] = time.Now()
		short := name
		if len(short) > 24 {
			short = short[:24] + "..."
		}
		fmt.Fprintf(w, "  %s: %s / %s (%d%%)\n", short, humanSize(done), humanSize(total), done*100/total)
	}
}

// streamJob prints the job's events (from fromSeq) until it ends and returns its final info.
// A watch that ends while the job is still non-terminal (server restart, ...) is resumed.
func streamJob(ctx context.Context, cli *submit.Client, id string, fromSeq uint64, follow bool, stdout, stderr io.Writer) (*pb.JobInfo, error) {
	pr := &eventPrinter{stdout: stdout, stderr: stderr}
	last := fromSeq
	for attempt := 0; ; attempt++ {
		err := cli.Watch(ctx, id, last, follow, func(ev *pb.JobEvent) error {
			if ev.GetSeq() > last {
				last = ev.GetSeq()
			}
			return pr.print(ev)
		})
		if err != nil {
			return nil, err
		}
		info, err := cli.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		if !follow || isTerminal(info.GetStatus()) {
			return info, nil
		}
		if attempt >= 20 {
			return info, fmt.Errorf("event stream ended while the job is still %s", info.GetStatus())
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// waitJob streams events, downloads outputs, prints a summary and returns the exit code.
func waitJob(ctx context.Context, cli *submit.Client, conn *connFlags, id, outDir string, stdout, stderr io.Writer) int {
	info, err := streamJob(ctx, cli, id, 0, true, stdout, stderr)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			fmt.Fprintf(stderr, "\ngpurun: interrupted; job %s keeps running (gpurun jobs cancel %s to stop it, gpurun jobs watch %s to rejoin)\n", id, id, id)
			return 130
		}
		fmt.Fprintf(stderr, "gpurun: job %s was submitted but waiting failed: %v\n", id, rpcErr(err, conn))
		return 1
	}
	code := jobExitCode(info)
	dir := ""
	if len(info.GetOutputs()) > 0 {
		dir = outDir
		if dir == "" {
			dir = "./" + id + "-out"
		}
		if err := cli.FetchOutputs(ctx, info, dir); err != nil {
			fmt.Fprintf(stderr, "%s\n", jobSummary(info, ""))
			fmt.Fprintf(stderr, "gpurun: downloading outputs: %v (retry: gpurun jobs fetch %s --out DIR)\n", rpcErr(err, conn), id)
			if code == 0 {
				code = 1
			}
			return code
		}
	}
	fmt.Fprintln(stderr, jobSummary(info, dir))
	return code
}
