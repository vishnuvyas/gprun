package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gpurun/internal/pb"
	"gpurun/internal/pkg"
	"gpurun/internal/shares"
	"gpurun/internal/submit"
)

const submitUsage = `usage: gpurun submit [--server HOST:PORT] [flags] PKG.tar [-- guest args...]
  --server HOST:PORT        server (default $GPURUN_SERVER); --token-file F or $GPURUN_TOKEN
  --tls-ca F, --tls-server-name N, --insecure   transport (plaintext needs --insecure)
  --input GUESTPATH=FILE    add a file as /in/GUESTPATH (repeatable)
  --input-dir DIR           add every regular file under DIR, by relative path (repeatable; symlinks skipped)
  --input-lazy GUESTPATH=FILE
                            like --input, but the worker loads the file lazily: the job starts at once, the guest
                            sees a normal file of the right size, and 4 MiB blocks are fetched from the server
                            when first read (cached on the worker for later reads and jobs). Best for big files
                            a guest reads only in part; reads that never come cost nothing. A transfer error
                            during the run fails the job (host_error) instead of delaying its start
  --lazy                    make every uploaded input (--input, --input-dir, --input-lazy) lazy
  --no-lazy                 never lazy, even on workers configured to load big inputs lazily (--lazy-min-size)
  --input-shared ROOT:REL[=GUESTPATH]
                            input read in place from the shared file share ROOT (a logical name; REL is the path
                            on the share; GUESTPATH defaults to REL). Nothing is uploaded: the worker uses its
                            own mount of ROOT, and only workers that advertise ROOT can take the job (repeatable)
  --share ROOT=/local/path  where THIS machine mounts share ROOT: lets submit read --input-shared files to
                            compute their sha256 (then workers verify against it; default --verify auto)
  --input-shared-fallback   also upload the --input-shared files (needs --share), so a worker without the
                            share, or whose copy fails verification, streams them from the server instead
  --verify POLICY           how workers check --input-shared files: auto (sha256 once per file version, then
                            size+mtime), full (always sha256), stat (exists, size), none (trust the path).
                            Default: auto with --share, else stat. full/auto need the digest (--share)
  --param k=v               a parameter, visible in /job/spec.json (repeatable)
  --name N                  job name (default: the package name)
  --label k=v               job label for listing (repeatable)
  --require-gpu             run on a worker with a free GPU slot (it takes one GPU slot, in addition to its cpu slots).
                            Implied when the package's wasm imports the gpu module
  --cpu-slots N             cpu slots the job reserves on its worker (default 1, at least 1: the guest runs on a
                            core; a job that spawns host-side work or wants a whole machine asks for more)
  --priority N              queue priority, higher runs first (default 0; negative allowed). Equal priorities run
                            in submit order. Change it later with: gpurun jobs priority ID <N|+N|-N|top|bottom>
  --worker NAME             pin to a worker by name or id
  --timeout S               overall time limit, seconds or a duration like 90m
  --heartbeat-timeout S     guest liveness limit, seconds or a duration
  --max-output SIZE         output size limit (e.g. 2GiB)
  --expected-duration D     your own estimate of the job's ACTIVE run time (seconds or a duration like 90m), used
                            for the runtime estimate when there is no run history for the package (the package
                            manifest may carry "eta_hint": {"fixed_seconds", "seconds_per_input_mib"} instead).
                            Submit sends only sizes, counts and hashes of the package and inputs (never file
                            contents) so the server can estimate the runtime from earlier runs; the estimate and,
                            while queued, the expected start are printed to stderr
  --checkpoint-every DUR    ask the guest for a checkpoint every DUR (e.g. 10m; at least the package's
                            checkpoint.min_interval_seconds); the guest takes it at its next safe point. The package
                            must declare checkpoint.supported. After a lost worker the next attempt resumes from the latest one
  --max-checkpoint SIZE     limit on the size of the files in /ckpt (default: the manifest's, 1 GiB)
  --wait, --follow          stream the job's events until it ends, download outputs, exit with its exit code
  --out DIR                 where --wait puts outputs (default ./<job_id>-out)
Prints the job id on stdout. With --wait the exit code is the job's (0 ok, 124 timeout, 125 heartbeat,
70 gpu error, 130 canceled, else the guest's exit code or 1).
`

type inputSpec struct {
	Guest string // path under /in
	Local string // file on this machine
	// Shared inputs (--input-shared): Local is empty.
	Root, Rel string // logical share name and path on the share
	Lazy      pb.LazyMode
}

func (i inputSpec) shared() bool { return i.Root != "" }

type submitOpts struct {
	conn       connFlags
	pkgPath    string
	guestArgs  []string
	inputs     []inputSpec
	inputDirs  []string
	lazyAll    bool     // --lazy
	noLazy     bool     // --no-lazy
	shareFlags listFlag // --share ROOT=/local
	verify     string   // --verify ("" = default)
	fallback   bool     // --input-shared-fallback
	params     kvFlag
	name       string
	labels     kvFlag
	requireGPU bool
	cpuSlots   uint
	priority   int
	worker     string
	timeout    secondsFlag
	hbTimeout  secondsFlag
	maxOut     sizeFlag
	maxCkpt    sizeFlag
	expected   secondsFlag
	ckptEvery  time.Duration
	wait       bool
	out        string
}

type inputFlag struct {
	list *[]inputSpec
	lazy bool // --input-lazy
}

func (f inputFlag) String() string { return "" }
func (f inputFlag) Set(v string) error {
	g, l, ok := strings.Cut(v, "=")
	if !ok || g == "" || l == "" {
		return fmt.Errorf("%q: want GUESTPATH=LOCALFILE", v)
	}
	if err := submit.ValidRelPath(g); err != nil {
		return fmt.Errorf("guest path %q: %w", g, err)
	}
	in := inputSpec{Guest: g, Local: l}
	if f.lazy {
		in.Lazy = pb.LazyMode_LAZY_ON
	}
	*f.list = append(*f.list, in)
	return nil
}

type sharedInputFlag struct{ list *[]inputSpec }

func (f sharedInputFlag) String() string { return "" }
func (f sharedInputFlag) Set(v string) error {
	loc, g, hasGuest := strings.Cut(v, "=")
	root, rel, ok := strings.Cut(loc, ":")
	if !ok || root == "" || rel == "" {
		return fmt.Errorf("%q: want ROOT:REL[=GUESTPATH]", v)
	}
	if err := shares.ValidName(root); err != nil {
		return fmt.Errorf("%q: %w (ROOT is a logical share name, not a path)", v, err)
	}
	if err := submit.ValidRelPath(rel); err != nil {
		return fmt.Errorf("share path %q: %w", rel, err)
	}
	if !hasGuest {
		g = rel
	}
	if err := submit.ValidRelPath(g); err != nil {
		return fmt.Errorf("guest path %q: %w", g, err)
	}
	*f.list = append(*f.list, inputSpec{Guest: g, Root: root, Rel: rel})
	return nil
}

func parseVerify(s string) (pb.VerifyPolicy, error) {
	switch s {
	case "", "auto":
		return pb.VerifyPolicy_VERIFY_AUTO, nil
	case "full":
		return pb.VerifyPolicy_VERIFY_FULL, nil
	case "stat":
		return pb.VerifyPolicy_VERIFY_STAT, nil
	case "none":
		return pb.VerifyPolicy_VERIFY_NONE, nil
	}
	return 0, fmt.Errorf("--verify %q: want auto, full, stat or none", s)
}

func parseSubmit(args []string, stderr io.Writer) (*submitOpts, int) {
	o := &submitOpts{}
	pre, guestArgs := splitDashDash(args)
	o.guestArgs = guestArgs
	fl := newFlagSet("submit", stderr, submitUsage)
	o.conn.bind(fl)
	fl.Var(inputFlag{list: &o.inputs}, "input", "")
	fl.Var(inputFlag{list: &o.inputs, lazy: true}, "input-lazy", "")
	fl.BoolVar(&o.lazyAll, "lazy", false, "")
	fl.BoolVar(&o.noLazy, "no-lazy", false, "")
	var dirs listFlag
	fl.Var(&dirs, "input-dir", "")
	fl.Var(sharedInputFlag{&o.inputs}, "input-shared", "")
	fl.Var(&o.shareFlags, "share", "")
	fl.StringVar(&o.verify, "verify", "", "")
	fl.BoolVar(&o.fallback, "input-shared-fallback", false, "")
	fl.Var(&o.params, "param", "")
	fl.StringVar(&o.name, "name", "", "")
	fl.Var(&o.labels, "label", "")
	fl.BoolVar(&o.requireGPU, "require-gpu", false, "")
	fl.UintVar(&o.cpuSlots, "cpu-slots", 1, "")
	fl.IntVar(&o.priority, "priority", 0, "")
	fl.StringVar(&o.worker, "worker", "", "")
	fl.Var(&o.timeout, "timeout", "")
	fl.Var(&o.hbTimeout, "heartbeat-timeout", "")
	fl.Var(&o.maxOut, "max-output", "")
	fl.DurationVar(&o.ckptEvery, "checkpoint-every", 0, "")
	fl.Var(&o.maxCkpt, "max-checkpoint", "")
	fl.Var(&o.expected, "expected-duration", "")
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
	case o.lazyAll && o.noLazy:
		err = usagef("submit: --lazy and --no-lazy exclude each other")
	case o.noLazy && o.hasLazyInput():
		err = usagef("submit: --no-lazy contradicts --input-lazy")
	case o.cpuSlots < 1 || o.cpuSlots > 1024:
		err = usagef("submit: --cpu-slots must be between 1 and 1024")
	case o.ckptEvery < 0:
		err = usagef("submit: --checkpoint-every must be positive")
	case o.priority < math.MinInt32 || o.priority > math.MaxInt32:
		err = usagef("submit: --priority must fit in 32 bits")
	case o.out != "" && !o.wait:
		err = usagef("submit: --out needs --wait (or --follow)")
	case o.conn.server == "":
		err = usagef("submit: no server: pass --server HOST:PORT or set GPURUN_SERVER")
	default:
		err = o.checkShared()
	}
	if err != nil {
		fmt.Fprintf(stderr, "gpurun: %v\n", err)
		return nil, 2
	}
	o.pkgPath = pos[0]
	return o, 0
}

// checkShared validates the --share/--verify/--input-shared-fallback combination.
func (o *submitOpts) checkShared() error {
	nShared := 0
	for _, in := range o.inputs {
		if in.shared() {
			nShared++
		}
	}
	if _, err := parseVerify(o.verify); err != nil {
		return usagef("submit: %v", err)
	}
	if nShared == 0 {
		if len(o.shareFlags) > 0 || o.verify != "" || o.fallback {
			return usagef("submit: --share, --verify and --input-shared-fallback need --input-shared")
		}
		return nil
	}
	set, err := o.localShares()
	if err != nil {
		return usagef("submit: %v", err)
	}
	for _, in := range o.inputs {
		if !in.shared() {
			continue
		}
		have := set.Has(in.Root)
		switch {
		case !have && o.fallback:
			return usagef("submit: --input-shared-fallback needs --share %s=/local/path to read the file", in.Root)
		case !have && (o.verify == "full" || o.verify == "auto"):
			return usagef("submit: --verify %s needs the file's digest: pass --share %s=/local/path so submit can read it", o.verify, in.Root)
		}
	}
	for _, f := range o.shareFlags {
		name, _, _ := strings.Cut(f, "=")
		used := false
		for _, in := range o.inputs {
			used = used || in.Root == name
		}
		if !used {
			return usagef("submit: --share %s is not used by any --input-shared", name)
		}
	}
	return nil
}

// localShares is the submitter's own share mounts (--share).
func (o *submitOpts) localShares() (*shares.Set, error) {
	m, err := parseShares(o.shareFlags)
	if err != nil {
		return nil, err
	}
	return shares.New(m)
}

func (o *submitOpts) hasLazyInput() bool {
	for _, in := range o.inputs {
		if in.Lazy == pb.LazyMode_LAZY_ON {
			return true
		}
	}
	return false
}

// expandInputs resolves --input and --input-dir into the final, validated input list.
func expandInputs(o *submitOpts) ([]inputSpec, int, error) {
	var out []inputSpec
	seen := map[string]string{}
	mode := pb.LazyMode_LAZY_AUTO
	switch {
	case o.lazyAll:
		mode = pb.LazyMode_LAZY_ON
	case o.noLazy:
		mode = pb.LazyMode_LAZY_OFF
	}
	add := func(g, l string, lazy pb.LazyMode) error {
		if prev, dup := seen[g]; dup {
			return fmt.Errorf("input path %q given twice (%s and %s)", g, prev, l)
		}
		seen[g] = l
		if mode != pb.LazyMode_LAZY_AUTO {
			lazy = mode
		}
		out = append(out, inputSpec{Guest: g, Local: l, Lazy: lazy})
		return nil
	}
	for _, in := range o.inputs {
		if in.shared() {
			if err := add(in.Guest, in.Root+":"+in.Rel, 0); err != nil {
				return nil, 0, err
			}
			out[len(out)-1] = in
			continue
		}
		st, err := os.Stat(in.Local)
		if err != nil {
			return nil, 0, fmt.Errorf("--input %s: %w", in.Guest, err)
		}
		if !st.Mode().IsRegular() {
			return nil, 0, fmt.Errorf("--input %s: %s is not a regular file", in.Guest, in.Local)
		}
		if err := add(in.Guest, in.Local, in.Lazy); err != nil {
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
			return add(g, p, pb.LazyMode_LAZY_AUTO)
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
		Priority:  int32(o.priority),
		Requirements: &pb.Requirements{
			Gpu:      o.requireGPU || usesGPU(p),
			CpuSlots: uint32(o.cpuSlots),
			Worker:   o.worker,
		},
		Limits: &pb.JobLimits{TimeoutSeconds: o.timeout.secs, HeartbeatTimeoutSeconds: o.hbTimeout.secs, MaxOutputBytes: o.maxOut.n,
			MaxCheckpointBytes: o.maxCkpt.n},
		Checkpoint: &pb.CheckpointSpec{
			Supported:          p.Manifest.Checkpoint.Supported,
			MinIntervalSeconds: uint32(p.Manifest.Checkpoint.MinIntervalSeconds),
			EverySeconds:       uint32((o.ckptEvery + time.Second - 1) / time.Second),
		},
	}
	if o.ckptEvery > 0 && !p.Manifest.Checkpoint.Supported {
		return fail(stderr, errors.New("--checkpoint-every: the package does not declare checkpoint support (manifest checkpoint.supported)"))
	}
	if spec.Name == "" {
		spec.Name = p.Manifest.Name
	}
	if spec.Package, err = cli.UploadFile(ctx, o.pkgPath); err != nil {
		return fail(stderr, rpcErr(err, &o.conn))
	}
	localShares, err := o.localShares()
	if err != nil {
		return fail(stderr, err)
	}
	for _, in := range inputs {
		if in.shared() {
			f, err := sharedInput(ctx, o, cli, localShares, in, stderr)
			if err != nil {
				return fail(stderr, rpcErr(err, &o.conn))
			}
			spec.Inputs = append(spec.Inputs, f)
			continue
		}
		ref, err := cli.UploadFile(ctx, in.Local)
		if err != nil {
			return fail(stderr, rpcErr(err, &o.conn))
		}
		spec.Inputs = append(spec.Inputs, &pb.InputFile{Path: in.Guest, Blob: ref, Lazy: in.Lazy})
	}
	spec.Eta = buildEtaFeatures(p, spec, etaOpts{ExpectedSeconds: float64(o.expected.secs)})
	id, err := cli.Submit(ctx, spec)
	if err != nil {
		return fail(stderr, rpcErr(err, &o.conn))
	}
	fmt.Fprintln(stdout, id)
	if info, gerr := cli.Get(ctx, id); gerr == nil { // best effort: estimates are a courtesy
		for _, l := range etaSubmitLines(info, time.Now()) {
			fmt.Fprintln(stderr, l)
		}
	}
	if !o.wait {
		return 0
	}
	return waitJob(ctx, cli, &o.conn, id, o.out, stdout, stderr)
}

// sharedInput builds the InputFile of an --input-shared. With a local mount of the share the file
// is resolved (containment-checked) and hashed so workers can verify against its digest (and it is
// uploaded too with --input-shared-fallback); without one only the locator is sent.
func sharedInput(ctx context.Context, o *submitOpts, cli *submit.Client, local *shares.Set, in inputSpec, stderr io.Writer) (*pb.InputFile, error) {
	f := &pb.InputFile{Path: in.Guest, Shared: &pb.SharedPath{Root: in.Root, Path: in.Rel}}
	policy, _ := parseVerify(o.verify)
	if !local.Has(in.Root) {
		if o.verify == "" {
			policy = pb.VerifyPolicy_VERIFY_STAT
		}
		f.Verify = policy
		fmt.Fprintf(stderr, "shared %s:%s (no --share %s: no digest, verify=%s)\n", in.Root, in.Rel, in.Root, strings.ToLower(strings.TrimPrefix(policy.String(), "VERIFY_")))
		return f, nil
	}
	r, err := local.Resolve(in.Root, in.Rel)
	if err != nil {
		return nil, fmt.Errorf("--input-shared %s:%s: %w", in.Root, in.Rel, err)
	}
	f.Verify = policy
	if o.fallback {
		if f.Blob, err = cli.UploadFile(ctx, r.Abs); err != nil {
			return nil, err
		}
		fmt.Fprintf(stderr, "shared %s:%s (%s, uploaded as fallback)\n", in.Root, in.Rel, humanSize(f.Blob.Size))
		return f, nil
	}
	fmt.Fprintf(stderr, "hashing shared %s:%s (%s)\n", in.Root, in.Rel, humanSize(uint64(r.Info.Size())))
	if f.Blob, err = shares.HashFile(ctx, r); err != nil {
		return nil, err
	}
	fmt.Fprintf(stderr, "shared %s:%s (%s, not uploaded)\n", in.Root, in.Rel, humanSize(f.Blob.Size))
	return f, nil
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

// usesGPU reports whether the package's guest imports the gpu module: such a job needs a GPU slot
// whether or not --require-gpu was given, since a worker gives the gpu module only to jobs that
// hold one.
func usesGPU(p *pkg.Package) bool {
	if p.Manifest.Checkpoint.Supported {
		// A checkpoint-capable guest imports the gpu module for heartbeat/log/control_poll/
		// checkpoint_commit even when it computes on the CPU: it needs a GPU slot only if it
		// imports something that touches the GPU.
		names, _ := pkg.ImportNames(p.Wasm, "gpu")
		for _, n := range names {
			switch n {
			case "heartbeat", "log", "last_error", "control_poll", "checkpoint_commit":
			default:
				return true
			}
		}
		return false
	}
	ok, _ := pkg.ImportsModule(p.Wasm, "gpu")
	return ok
}
